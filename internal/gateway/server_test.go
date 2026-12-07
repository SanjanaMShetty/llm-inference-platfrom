package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

type backendFixture struct {
	identity           string
	healthIdentity     string
	generation         string
	model              string
	classification     int
	capabilities       []string
	healthStatus       int
	supportsPrefixSalt bool
	inferenceObjective string
	handler            http.HandlerFunc
}

type gatewayFixture struct {
	server       *Server
	endpoint     *httptest.Server
	redis        *miniredis.Miniredis
	backendCalls []*atomic.Int64
}

func newGatewayFixture(t *testing.T, fixtures []backendFixture, policies map[string]TenantPolicy, cacheEntries int, cacheTTL time.Duration) *gatewayFixture {
	t.Helper()
	redis := miniredis.RunT(t)
	backends := make([]Backend, 0, len(fixtures))
	calls := make([]*atomic.Int64, 0, len(fixtures))
	backendServers := make([]*httptest.Server, 0, len(fixtures))
	for index, fixture := range fixtures {
		backend, callsCount, backendServer := makeFixtureBackend(index, fixture)
		backends = append(backends, backend)
		calls = append(calls, callsCount)
		backendServers = append(backendServers, backendServer)
	}
	t.Cleanup(func() {
		for _, backendServer := range backendServers {
			backendServer.Close()
		}
	})
	cfg := Config{
		Listen: "127.0.0.1:0", RedisAddress: redis.Addr(), GatewaySecret: strings.Repeat("g", 32),
		APIKeys: map[string]string{"test-api-key-tenant-a-0123456789": "tenant-a", "test-api-key-tenant-b-0123456789": "tenant-b"},
		Tenants: policies, Backends: backends, HealthFreshness: time.Minute,
		ReservationTTL: time.Minute, CacheTTL: cacheTTL, CacheMaxBytes: 1 << 20, CacheMaxEntries: cacheEntries,
	}
	server, err := New(cfg, nil)
	if err != nil {
		t.Fatalf("New gateway: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })
	server.checkBackends(context.Background())
	awaitBackendHealth(t, server, backends)
	endpoint := httptest.NewServer(server.Handler())
	t.Cleanup(endpoint.Close)
	return &gatewayFixture{server: server, endpoint: endpoint, redis: redis, backendCalls: calls}
}

func makeFixtureBackend(index int, fixture backendFixture) (Backend, *atomic.Int64, *httptest.Server) {
	count := &atomic.Int64{}
	backendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			writeFixtureHealth(w, fixture)
			return
		}
		count.Add(1)
		if fixture.handler != nil {
			fixture.handler(w, r)
			return
		}
		writeFixtureResponse(w)
	}))
	backend := Backend{
		Name: fmt.Sprintf("backend-%d", index), Model: fixture.model, URL: backendServer.URL,
		Identity: fixture.identity, Generation: fixture.generation,
		Classification: fixture.classification, Capabilities: fixture.capabilities,
		LatencyMS: 100, HourlyCost: 0.12, SupportsPrefixSalt: fixture.supportsPrefixSalt, InferenceObjective: fixture.inferenceObjective,
	}
	return backend, count, backendServer
}

func writeFixtureHealth(w http.ResponseWriter, fixture backendFixture) {
	if fixture.healthStatus != 0 && fixture.healthStatus != http.StatusOK {
		http.Error(w, "unhealthy", fixture.healthStatus)
		return
	}
	identity := fixture.identity
	if fixture.healthIdentity != "" {
		identity = fixture.healthIdentity
	}
	w.Header().Set(contentTypeHeader, contentTypeJSON)
	_ = json.NewEncoder(w).Encode(map[string]string{"identity": identity, "generation": fixture.generation})
}

func writeFixtureResponse(w http.ResponseWriter) {
	w.Header().Set(contentTypeHeader, contentTypeJSON)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":      "fixture-response",
		"choices": []any{map[string]any{"message": map[string]string{"content": "fixture-answer"}}},
		"usage":   map[string]int64{"total_tokens": 3, "completion_tokens": 1},
	})
}

func awaitBackendHealth(t *testing.T, server *Server, backends []Backend) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if allBackendsObserved(server, backends) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("backend health probes did not complete")
}

func allBackendsObserved(server *Server, backends []Backend) bool {
	for _, backend := range backends {
		if server.health.get(backend.Name).observed.IsZero() {
			return false
		}
	}
	return true
}

func standardPolicies() map[string]TenantPolicy {
	return map[string]TenantPolicy{
		"tenant-a": {AllowedModels: []string{"test-model"}, MaxClassification: 3, RequestsPerMinute: 10, MaxConcurrent: 4, TokenQuotaPerHour: 100000},
		"tenant-b": {AllowedModels: []string{"test-model"}, MaxClassification: 3, RequestsPerMinute: 10, MaxConcurrent: 4, TokenQuotaPerHour: 100000},
	}
}

func standardBackend() backendFixture {
	return backendFixture{identity: "backend-id", generation: "generation-1", model: "test-model", classification: 3, capabilities: []string{"chat", "streaming"}, supportsPrefixSalt: true}
}

func requestBody(t *testing.T, fields map[string]any) []byte {
	t.Helper()
	if _, ok := fields["model"]; !ok {
		fields["model"] = "test-model"
	}
	if _, ok := fields["messages"]; !ok {
		fields["messages"] = []any{map[string]string{"role": "user", "content": "same prompt"}}
	}
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func sendGatewayRequest(t *testing.T, endpoint, apiKey string, fields map[string]any, extraHeaders map[string]string) (*http.Response, []byte) {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, endpoint+"/v1/chat/completions", bytes.NewReader(requestBody(t, fields)))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+apiKey)
	request.Header.Set("Content-Type", "application/json")
	for name, value := range extraHeaders {
		request.Header.Set(name, value)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response, body
}

func TestTenantCacheIsolationAndPrefixSalt(t *testing.T) {
	var salts atomic.Value
	fixture := standardBackend()
	fixture.handler = func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		salt, _ := payload["cache_salt"].(string)
		if old, ok := salts.Load().([]string); ok {
			salts.Store(append(old, salt))
		} else {
			salts.Store([]string{salt})
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{\"choices\":[{\"message\":{\"content\":\"answer\"}}],\"usage\":{\"total_tokens\":3}}")
	}
	f := newGatewayFixture(t, []backendFixture{fixture}, standardPolicies(), 20, time.Minute)
	body := map[string]any{"model": "test-model", "messages": []any{map[string]string{"role": "user", "content": "identical"}}}
	body["cache_salt"] = "caller-controlled"
	if res, _ := sendGatewayRequest(t, f.endpoint.URL, "test-api-key-tenant-a-0123456789", body, map[string]string{"X-Tenant-ID": "tenant-b", "X-Prefix-Cache-Salt": "caller-controlled"}); res.StatusCode != http.StatusOK {
		t.Fatalf("tenant A request status = %d", res.StatusCode)
	}
	if res, _ := sendGatewayRequest(t, f.endpoint.URL, "test-api-key-tenant-b-0123456789", body, nil); res.StatusCode != http.StatusOK {
		t.Fatalf("tenant B request status = %d", res.StatusCode)
	}
	if res, _ := sendGatewayRequest(t, f.endpoint.URL, "test-api-key-tenant-a-0123456789", body, nil); res.StatusCode != http.StatusOK {
		t.Fatalf("repeat tenant A request status = %d", res.StatusCode)
	}
	if got := f.backendCalls[0].Load(); got != 2 {
		t.Fatalf("backend calls = %d, want 2 (A miss, B miss, A hit)", got)
	}
	gotSalts, _ := salts.Load().([]string)
	if len(gotSalts) != 2 || gotSalts[0] != f.server.prefixSalt("tenant-a", 0) || gotSalts[1] != f.server.prefixSalt("tenant-b", 0) || gotSalts[0] == gotSalts[1] {
		t.Fatalf("prefix salts = %v, want distinct non-empty tenant salts", gotSalts)
	}
}

func TestUnsupportedBackendDoesNotReceiveCallerCacheSalt(t *testing.T) {
	fixture := standardBackend()
	fixture.supportsPrefixSalt = false
	fixture.handler = func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if _, present := body["cache_salt"]; present {
			http.Error(w, "unexpected cache_salt", http.StatusBadRequest)
			return
		}
		writeFixtureResponse(w)
	}
	f := newGatewayFixture(t, []backendFixture{fixture}, standardPolicies(), 20, time.Minute)
	res, _ := sendGatewayRequest(t, f.endpoint.URL, "test-api-key-tenant-a-0123456789", map[string]any{"cache_salt": "caller-controlled"}, nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
}

func TestOutputQuotaUsesForwardedLimitAndCompletionUsage(t *testing.T) {
	fixture := standardBackend()
	fixture.handler = func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Limit int `json:"max_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Limit != 3 {
			http.Error(w, "incorrect output limit", http.StatusBadRequest)
			return
		}
		w.Header().Set(contentTypeHeader, contentTypeJSON)
		_, _ = io.WriteString(w, `{"usage":{"total_tokens":100,"completion_tokens":2}}`)
	}
	policies := standardPolicies()
	tenant := policies["tenant-a"]
	tenant.TokenQuotaPerHour = 5
	policies["tenant-a"] = tenant
	f := newGatewayFixture(t, []backendFixture{fixture}, policies, 20, time.Minute)
	const key = "test-api-key-tenant-a-0123456789"
	for _, tc := range []struct {
		prompt string
		fields map[string]any
		status int
	}{
		{"multiple choices exceed quota", map[string]any{"max_tokens": 3, "n": 2}, 429},
		{"bad limit", map[string]any{"max_tokens": 1.5}, 400},
		{"first", map[string]any{"max_tokens": 3}, 200},
		{"second", map[string]any{"max_completion_tokens": 3}, 200},
		{"third", map[string]any{"max_tokens": 3}, 429},
	} {
		tc.fields["messages"] = []any{map[string]string{"role": "user", "content": tc.prompt}}
		res, body := sendGatewayRequest(t, f.endpoint.URL, key, tc.fields, nil)
		if res.StatusCode != tc.status {
			t.Fatalf("%s: status = %d, want %d: %s", tc.prompt, res.StatusCode, tc.status, body)
		}
	}
}

func TestGatewayPreservesRouterRejection(t *testing.T) {
	fixture := standardBackend()
	fixture.handler = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "2")
		http.Error(w, "queue full", http.StatusTooManyRequests)
	}
	f := newGatewayFixture(t, []backendFixture{fixture}, standardPolicies(), 20, time.Minute)
	res, _ := sendGatewayRequest(t, f.endpoint.URL, "test-api-key-tenant-a-0123456789", map[string]any{"stream": true}, nil)
	if res.StatusCode != http.StatusTooManyRequests || res.Header.Get("Retry-After") != "2" {
		t.Fatalf("got status %d and Retry-After %q", res.StatusCode, res.Header.Get("Retry-After"))
	}
}

func TestFlowControlHeadersUseAuthenticatedTenant(t *testing.T) {
	var objective, fairness, ttl string
	fixture := standardBackend()
	fixture.inferenceObjective = "backend-default"
	fixture.handler = func(w http.ResponseWriter, r *http.Request) {
		objective = r.Header.Get("x-llm-d-inference-objective")
		fairness = r.Header.Get("x-llm-d-inference-fairness-id")
		ttl = r.Header.Get("x-llm-d-inference-ttl")
		writeFixtureResponse(w)
	}
	policies := standardPolicies()
	policy := policies["tenant-a"]
	policy.InferenceObjective = "interactive"
	policies["tenant-a"] = policy
	f := newGatewayFixture(t, []backendFixture{fixture}, policies, 20, time.Minute)
	res, _ := sendGatewayRequest(t, f.endpoint.URL, "test-api-key-tenant-a-0123456789", map[string]any{
		"gateway_requirements": map[string]any{"maxWaitMs": 1500},
	}, map[string]string{
		"x-llm-d-inference-objective":   "caller-priority",
		"x-llm-d-inference-fairness-id": "tenant-b",
		"x-llm-d-inference-ttl":         "1h",
	})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("gateway status = %d, want 200", res.StatusCode)
	}
	if objective != "interactive" {
		t.Fatalf("objective header = %q, want trusted tenant objective", objective)
	}
	if fairness != "tenant-a" {
		t.Fatalf("fairness header = %q, want authenticated tenant", fairness)
	}
	if ttl != "1.5s" {
		t.Fatalf("TTL header = %q, want 1.5s from validated body field", ttl)
	}
}

func TestGatewayRejectsWaitBudgetAboveFiveMinutes(t *testing.T) {
	f := newGatewayFixture(t, []backendFixture{standardBackend()}, standardPolicies(), 20, time.Minute)
	res, _ := sendGatewayRequest(t, f.endpoint.URL, "test-api-key-tenant-a-0123456789", map[string]any{
		"gateway_requirements": map[string]any{"maxWaitMs": 300001},
	}, nil)
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for an excessive wait budget", res.StatusCode)
	}
	if got := f.backendCalls[0].Load(); got != 0 {
		t.Fatalf("backend calls = %d, want 0", got)
	}
}

func TestQuotaAndRateLimitAreTenantScoped(t *testing.T) {
	policies := standardPolicies()
	policy := policies["tenant-a"]
	policy.RequestsPerMinute = 1
	policies["tenant-a"] = policy
	f := newGatewayFixture(t, []backendFixture{standardBackend()}, policies, 20, time.Minute)
	if res, _ := sendGatewayRequest(t, f.endpoint.URL, "test-api-key-tenant-a-0123456789", map[string]any{}, nil); res.StatusCode != http.StatusOK {
		t.Fatalf("first tenant A request = %d", res.StatusCode)
	}
	if res, _ := sendGatewayRequest(t, f.endpoint.URL, "test-api-key-tenant-a-0123456789", map[string]any{"messages": []any{map[string]string{"role": "user", "content": "different"}}}, nil); res.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second tenant A request = %d, want 429", res.StatusCode)
	}
	if res, _ := sendGatewayRequest(t, f.endpoint.URL, "test-api-key-tenant-b-0123456789", map[string]any{}, nil); res.StatusCode != http.StatusOK {
		t.Fatalf("tenant B request affected by A quota: status %d", res.StatusCode)
	}
	if got := f.backendCalls[0].Load(); got != 2 {
		t.Fatalf("backend calls = %d, want 2", got)
	}
}

func TestRestrictedRequestDoesNotFallback(t *testing.T) {
	high := standardBackend()
	high.identity = "approved"
	high.healthStatus = http.StatusServiceUnavailable
	low := standardBackend()
	low.identity = "unapproved"
	low.classification = 1
	f := newGatewayFixture(t, []backendFixture{high, low}, standardPolicies(), 20, time.Minute)
	res, _ := sendGatewayRequest(t, f.endpoint.URL, "test-api-key-tenant-a-0123456789", map[string]any{"gateway_requirements": map[string]any{"classification": 2}}, nil)
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("restricted request status = %d, want 503", res.StatusCode)
	}
	if got := f.backendCalls[0].Load() + f.backendCalls[1].Load(); got != 0 {
		t.Fatalf("backend calls = %d, want no fallback", got)
	}
}

func TestGatewayFailsClosedWhenRedisIsUnavailable(t *testing.T) {
	f := newGatewayFixture(t, []backendFixture{standardBackend()}, standardPolicies(), 20, time.Minute)
	f.redis.Close()
	res, _ := sendGatewayRequest(t, f.endpoint.URL, "test-api-key-tenant-a-0123456789", map[string]any{}, nil)
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 when Redis is down", res.StatusCode)
	}
	if got := f.backendCalls[0].Load(); got != 0 {
		t.Fatalf("backend calls = %d, want 0", got)
	}
}

func TestBackendIdentityMismatchIsNotRouted(t *testing.T) {
	fixture := standardBackend()
	fixture.healthIdentity = "unexpected"
	f := newGatewayFixture(t, []backendFixture{fixture}, standardPolicies(), 20, time.Minute)
	res, _ := sendGatewayRequest(t, f.endpoint.URL, "test-api-key-tenant-a-0123456789", map[string]any{}, nil)
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 for identity mismatch", res.StatusCode)
	}
	if got := f.backendCalls[0].Load(); got != 0 {
		t.Fatalf("backend calls = %d, want 0", got)
	}
}

func TestStaleBackendHealthIsNotRouted(t *testing.T) {
	f := newGatewayFixture(t, []backendFixture{standardBackend()}, standardPolicies(), 20, time.Minute)
	f.server.health.set("backend-0", healthState{ok: true, observed: time.Now().Add(-2 * time.Minute)})
	res, _ := sendGatewayRequest(t, f.endpoint.URL, "test-api-key-tenant-a-0123456789", map[string]any{}, nil)
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 for stale backend health", res.StatusCode)
	}
	if got := f.backendCalls[0].Load(); got != 0 {
		t.Fatalf("backend calls = %d, want 0 for stale health", got)
	}
}

func TestCacheEntryBoundAndTTL(t *testing.T) {
	f := newGatewayFixture(t, []backendFixture{standardBackend()}, standardPolicies(), 1, time.Second)
	request := func(prompt string) {
		t.Helper()
		res, _ := sendGatewayRequest(t, f.endpoint.URL, "test-api-key-tenant-a-0123456789", map[string]any{"messages": []any{map[string]string{"role": "user", "content": prompt}}}, nil)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("request %q status = %d", prompt, res.StatusCode)
		}
	}
	request("first")
	request("second")
	request("first")
	if got := f.backendCalls[0].Load(); got != 3 {
		t.Fatalf("calls after eviction = %d, want 3", got)
	}
	f.redis.FastForward(2 * time.Second)
	request("first")
	if got := f.backendCalls[0].Load(); got != 4 {
		t.Fatalf("calls after TTL = %d, want 4", got)
	}
}

func TestStreamingRecordsTTFTAndRequiresDone(t *testing.T) {
	fixture := standardBackend()
	fixture.handler = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			return
		}
		time.Sleep(20 * time.Millisecond)
		event, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]string{"content": "hello"}}}})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
		flusher.Flush()
		usage, _ := json.Marshal(map[string]any{"choices": []any{}, "usage": map[string]int64{"total_tokens": 4, "completion_tokens": 2}})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", usage)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}
	f := newGatewayFixture(t, []backendFixture{fixture}, standardPolicies(), 20, time.Minute)
	res, body := sendGatewayRequest(t, f.endpoint.URL, "test-api-key-tenant-a-0123456789", map[string]any{"stream": true}, nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d: %s", res.StatusCode, body)
	}
	if !bytes.Contains(body, []byte("[DONE]")) {
		t.Fatalf("terminal event missing: %s", body)
	}
	hour := time.Now().UTC().Format("2006010215")
	ledger := "ledger:" + tenantKey("tenant-a") + ":" + hour
	value, err := f.server.redis.client.HGet(context.Background(), ledger, "ttft_ms").Float64()
	if err != nil {
		t.Fatalf("read TTFT ledger: %v", err)
	}
	if value <= 0 {
		t.Fatalf("TTFT = %v ms, want positive", value)
	}
}

func TestStreamingWithoutDoneIsNotAccepted(t *testing.T) {
	fixture := standardBackend()
	fixture.handler = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
	}
	f := newGatewayFixture(t, []backendFixture{fixture}, standardPolicies(), 20, time.Minute)
	_, body := sendGatewayRequest(t, f.endpoint.URL, "test-api-key-tenant-a-0123456789", map[string]any{"stream": true}, nil)
	if bytes.Contains(body, []byte("[DONE]")) {
		t.Fatal("gateway relayed a terminal [DONE] event for an incomplete backend stream")
	}
}

func TestDisconnectedRequestReleasesReservation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var startedOnce atomic.Bool
	fixture := standardBackend()
	fixture.handler = func(w http.ResponseWriter, r *http.Request) {
		if startedOnce.CompareAndSwap(false, true) {
			close(started)
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}
	f := newGatewayFixture(t, []backendFixture{fixture}, standardPolicies(), 20, time.Minute)
	t.Cleanup(func() { close(release) })
	ctx, cancel := context.WithCancel(context.Background())
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, f.endpoint.URL+"/v1/chat/completions", bytes.NewReader(requestBody(t, map[string]any{})))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer test-api-key-tenant-a-0123456789")
	request.Header.Set("Content-Type", "application/json")
	done := make(chan struct{})
	go func() { defer close(done); _, _ = http.DefaultClient.Do(request) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("backend was not called")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("client request did not cancel")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		active, err := f.server.redis.client.ZCard(context.Background(), "admit:active:"+tenantKey("tenant-a")).Result()
		if err == nil && active == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("reservation remained in Redis after client disconnect")
}

func TestInvalidRoutingRequirementsAreRejectedBeforeBackendCall(t *testing.T) {
	f := newGatewayFixture(t, []backendFixture{standardBackend()}, standardPolicies(), 20, time.Minute)
	for _, requirement := range []struct {
		name string
		body any
	}{
		{"non-object", "Restricted"},
		{"unknown field", map[string]any{"classifcation": 3}},
		{"negative classification", map[string]any{"classification": -1}},
		{"out-of-range classification", map[string]any{"classification": 4}},
		{"fractional classification", map[string]any{"classification": 2.5}},
		{"wrong classification type", map[string]any{"classification": "3"}},
		{"invalid capability", map[string]any{"capabilities": []any{"chat", 42}}},
		{"wrong capabilities type", map[string]any{"capabilities": "chat"}},
		{"negative latency budget", map[string]any{"latencyBudgetMs": -1}},
		{"wrong latency budget type", map[string]any{"latencyBudgetMs": "100"}},
		{"wrong wait budget type", map[string]any{"maxWaitMs": true}},
	} {
		t.Run(requirement.name, func(t *testing.T) {
			res, body := sendGatewayRequest(t, f.endpoint.URL, "test-api-key-tenant-a-0123456789",
				map[string]any{"gateway_requirements": requirement.body}, nil)
			if res.StatusCode != http.StatusBadRequest {
				t.Fatalf("invalid routing metadata returned %d: %s", res.StatusCode, body)
			}
		})
	}
	if got := f.backendCalls[0].Load(); got != 0 {
		t.Fatalf("invalid routing metadata reached backend: %d calls", got)
	}
}

func TestJSONResponseLargerThanCacheLimitStillDelivered(t *testing.T) {
	answer := []byte(fmt.Sprintf(`{"choices":[{"message":{"content":%q}}],"usage":{"total_tokens":3,"completion_tokens":1}}`,
		strings.Repeat("a", 1<<20)))
	fixture := standardBackend()
	fixture.handler = func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(answer) }
	f := newGatewayFixture(t, []backendFixture{fixture}, standardPolicies(), 20, time.Minute)
	for range 2 {
		res, body := sendGatewayRequest(t, f.endpoint.URL, "test-api-key-tenant-a-0123456789", map[string]any{}, nil)
		if res.StatusCode != http.StatusOK || !bytes.Equal(body, answer) {
			t.Fatalf("response status=%d bytes=%d, want 200 and %d bytes", res.StatusCode, len(body), len(answer))
		}
	}
	if got := f.backendCalls[0].Load(); got != 2 {
		t.Fatalf("oversized cache entry was used: %d backend calls, want 2", got)
	}
}

func TestNonStreamInvalidOrOversizedBackendResponse(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"truncated JSON", `{"choices":[`},
		{"response exceeds hard limit", `{"text":"` + strings.Repeat("a", maxJSONResponseBytes) + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := standardBackend()
			fixture.handler = func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, tc.body) }
			f := newGatewayFixture(t, []backendFixture{fixture}, standardPolicies(), 20, time.Minute)
			res, body := sendGatewayRequest(t, f.endpoint.URL, "test-api-key-tenant-a-0123456789", map[string]any{}, nil)
			if res.StatusCode != http.StatusBadGateway || len(body) > 100 {
				t.Fatalf("invalid backend JSON status=%d response bytes=%d, want short 502", res.StatusCode, len(body))
			}
		})
	}
}

func TestCacheKeyChangesWithBackendGeneration(t *testing.T) {
	backend := Backend{Name: "model-a", Model: "demo", Identity: "test-model", Generation: "1"}
	body := map[string]any{"max_tokens": 3}
	original := cacheKeyFor("tenant-a", 2, backend, body)
	backend.Generation = "2"
	updated := cacheKeyFor("tenant-a", 2, backend, body)
	backend.Identity = "different-model"
	if original == updated || updated == cacheKeyFor("tenant-a", 2, backend, body) {
		t.Fatal("model identity and generation must each change the answer cache key")
	}
}

func TestStreamingValidatesEventFraming(t *testing.T) {
	for _, tc := range []struct {
		name, mediaType, payload string
		status                   int
		done                     bool
	}{
		{"wrong content type", "application/json", "data: [DONE]\n\n", http.StatusBadGateway, false},
		{"malformed event then terminal", "text/event-stream", "data: {bad}\n\ndata: [DONE]\n\n", http.StatusOK, false},
		{"incomplete terminal frame", "text/event-stream", "data: {}\n\ndata: [DONE]\n", http.StatusOK, false},
		{"multiline event and extra data after terminal", "text/event-stream; charset=utf-8", "data: {\ndata: \"choices\": []}\n\ndata: [DONE]\n\ndata: tail\n\n", http.StatusOK, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := standardBackend()
			fixture.handler = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(contentTypeHeader, tc.mediaType)
				_, _ = io.WriteString(w, tc.payload)
			}
			f := newGatewayFixture(t, []backendFixture{fixture}, standardPolicies(), 20, time.Minute)
			res, body := sendGatewayRequest(t, f.endpoint.URL, "test-api-key-tenant-a-0123456789", map[string]any{"stream": true}, nil)
			if res.StatusCode != tc.status || bytes.Contains(body, []byte("[DONE]")) != tc.done || bytes.Contains(body, []byte("tail")) {
				t.Fatalf("status=%d, body=%q; want status=%d and terminal=%t", res.StatusCode, body, tc.status, tc.done)
			}
		})
	}
}
