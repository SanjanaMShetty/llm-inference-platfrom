package gateway

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Server struct {
	cfg    Config
	redis  *redisStore
	health *healthRegistry
	kube   client.Reader
	client *http.Client
	secret []byte
	logger *slog.Logger
}
type requestMeta struct {
	Classification  int      `json:"classification"`
	Capabilities    []string `json:"capabilities"`
	LatencyBudgetMS int      `json:"latencyBudgetMs"`
	MaxWaitMS       int      `json:"maxWaitMs"`
}

const (
	contentTypeHeader    = "Content-Type"
	contentTypeJSON      = "application/json"
	maxJSONResponseBytes = 16 << 20
)

type inferenceRequest struct {
	tenant       string
	policy       TenantPolicy
	body         map[string]any
	model        string
	meta         requestMeta
	backend      *Backend
	maxTokens    int64
	outputBudget int64
	stream       bool
	cacheKey     string
}

func New(c Config, logger *slog.Logger) (*Server, error) {
	if err := ValidateConfig(&c); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	kube, err := kubernetesReader(c.Backends)
	if err != nil {
		return nil, err
	}
	return &Server{
		cfg: c, redis: newRedis(c), health: &healthRegistry{states: map[string]healthState{}}, kube: kube,
		client: &http.Client{
			Transport:     &http.Transport{MaxIdleConns: 256, MaxIdleConnsPerHost: 64, IdleConnTimeout: 90 * time.Second, ResponseHeaderTimeout: 2 * time.Minute},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		secret: []byte(c.GatewaySecret), logger: logger,
	}, nil
}
func (s *Server) Close() error          { return s.redis.close() }
func (s *Server) Handler() http.Handler { return http.HandlerFunc(s.serve) }
func (s *Server) Probe(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	s.checkBackends(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.checkBackends(ctx)
		}
	}
}
func (s *Server) checkBackends(ctx context.Context) {
	for _, b := range s.cfg.Backends {
		go func(b Backend) {
			c, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			err := s.checkBackend(c, b)
			reason := "healthy"
			if err != nil {
				reason = err.Error()
			}
			s.health.set(b.Name, healthState{ok: err == nil, observed: time.Now(), reason: reason})
		}(b)
	}
}
func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/livez":
		w.WriteHeader(http.StatusOK)
		return
	case "/healthz":
		s.healthz(w, r)
		return
	case "/readyz":
		s.readyz(w, r)
		return
	}
	if r.URL.Path != "/v1/chat/completions" || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	request, ok := s.parseInferenceRequest(w, r)
	if !ok {
		return
	}
	s.handleInference(w, r, request)
}

func (s *Server) parseInferenceRequest(w http.ResponseWriter, r *http.Request) (inferenceRequest, bool) {
	id, ok := authenticate(&s.cfg, bearerToken(r.Header.Get("Authorization")))
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return inferenceRequest{}, false
	}
	body, ok := readInferenceBody(w, r)
	if !ok {
		return inferenceRequest{}, false
	}
	policy := s.cfg.Tenants[id.tenant]
	model, _ := body["model"].(string)
	if !contains(policy.AllowedModels, model) {
		http.Error(w, "model not allowed", http.StatusForbidden)
		return inferenceRequest{}, false
	}
	meta, err := parseRequestMeta(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return inferenceRequest{}, false
	}
	if meta.Classification > policy.MaxClassification {
		http.Error(w, "classification exceeds tenant policy", http.StatusForbidden)
		return inferenceRequest{}, false
	}
	backend := s.route(model, meta)
	if backend == nil {
		http.Error(w, "no healthy backend satisfies policy", http.StatusServiceUnavailable)
		return inferenceRequest{}, false
	}
	maxTokens, choices, valid := requestOutputLimits(body)
	if !valid {
		http.Error(w, "token and choice limits must be positive integers", http.StatusBadRequest)
		return inferenceRequest{}, false
	}
	if maxTokens > policy.TokenQuotaPerHour/choices {
		http.Error(w, "token budget exceeds quota", http.StatusTooManyRequests)
		return inferenceRequest{}, false
	}
	stream, _ := body["stream"].(bool)
	delete(body, "cache_salt")
	cacheKey := "cache:" + cacheKeyFor(id.tenant, meta.Classification, *backend, body)
	return inferenceRequest{tenant: id.tenant, policy: policy, body: body, model: model, meta: meta, backend: backend, maxTokens: maxTokens, outputBudget: maxTokens * choices, stream: stream, cacheKey: cacheKey}, true
}

func readInferenceBody(w http.ResponseWriter, r *http.Request) (map[string]any, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	if err != nil {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return nil, false
	}
	var body map[string]any
	if json.Unmarshal(raw, &body) != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return nil, false
	}
	return body, true
}

func parseRequestMeta(body map[string]any) (requestMeta, error) {
	var meta requestMeta
	raw, present := body["gateway_requirements"]
	if !present {
		return meta, nil
	}
	requirements, ok := raw.(map[string]any)
	if !ok {
		return meta, fmt.Errorf("gateway_requirements must be an object")
	}
	for key := range requirements {
		switch key {
		case "classification", "capabilities", "latencyBudgetMs", "maxWaitMs":
		default:
			return meta, fmt.Errorf("unknown gateway requirement %q", key)
		}
	}
	for _, field := range []struct {
		key string
		max int
		dst *int
	}{
		{"classification", classificationRestricted, &meta.Classification},
		{"latencyBudgetMs", math.MaxInt32, &meta.LatencyBudgetMS},
		{"maxWaitMs", int((5 * time.Minute) / time.Millisecond), &meta.MaxWaitMS},
	} {
		value, present := requirements[field.key]
		if !present {
			continue
		}
		n, ok := value.(float64)
		if !ok || n < 0 || n > float64(field.max) || math.Trunc(n) != n {
			return meta, fmt.Errorf("%s must be an integer between 0 and %d", field.key, field.max)
		}
		*field.dst = int(n)
	}
	if raw, present := requirements["capabilities"]; present {
		capabilities, err := parseCapabilities(raw)
		if err != nil {
			return meta, err
		}
		meta.Capabilities = capabilities
	}
	return meta, nil
}

func parseCapabilities(raw any) ([]string, error) {
	items, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("capabilities must be an array of non-empty strings")
	}
	capabilities := make([]string, 0, len(items))
	for _, item := range items {
		capability, ok := item.(string)
		if !ok || strings.TrimSpace(capability) == "" {
			return nil, fmt.Errorf("capabilities must be an array of non-empty strings")
		}
		capabilities = append(capabilities, capability)
	}
	return capabilities, nil
}

func requestOutputLimits(body map[string]any) (maxTokens, choices int64, valid bool) {
	maxTokens = 256
	for _, field := range []string{"max_tokens", "max_completion_tokens"} {
		if body[field] == nil {
			continue
		}
		limit, ok := positiveInteger(body[field])
		if !ok {
			return 0, 0, false
		}
		maxTokens = limit
	}
	choices = 1
	if body["n"] != nil {
		var ok bool
		choices, ok = positiveInteger(body["n"])
		if !ok {
			return 0, 0, false
		}
	}
	return maxTokens, choices, true
}

func positiveInteger(value any) (int64, bool) {
	n, ok := value.(float64)
	if !ok || n < 1 || n > math.MaxInt32 || math.Trunc(n) != n {
		return 0, false
	}
	return int64(n), true
}

func (s *Server) handleInference(w http.ResponseWriter, r *http.Request, request inferenceRequest) {
	res, denial, err := s.redis.reserve(r.Context(), request.tenant, request.policy, request.outputBudget, s.cfg.ReservationTTL)
	if err != nil {
		s.logger.Error("Redis admission unavailable", "error", err)
		http.Error(w, "admission service unavailable", http.StatusServiceUnavailable)
		return
	}
	if denial != 0 {
		http.Error(w, "tenant quota exceeded", http.StatusTooManyRequests)
		return
	}
	defer s.release(res)
	if s.writeCachedResponse(w, r.Context(), request, res) {
		return
	}
	s.forwardInference(w, r.Context(), request, res)
}

func (s *Server) writeCachedResponse(w http.ResponseWriter, ctx context.Context, request inferenceRequest, res reservation) bool {
	if request.stream {
		return false
	}
	cached, err := s.redis.cached(ctx, request.cacheKey)
	if err != nil || len(cached) == 0 {
		return false
	}
	w.Header().Set(contentTypeHeader, contentTypeJSON)
	w.Header().Set("X-Gateway-Cache", "hit")
	_, _ = w.Write(cached)
	s.finishRequest(request.tenant, res, tokenUsage{}, 0, 0, 0)
	return true
}

func (s *Server) forwardInference(w http.ResponseWriter, ctx context.Context, request inferenceRequest, res reservation) {
	salt := ""
	if request.backend.SupportsPrefixSalt {
		salt = s.prefixSalt(request.tenant, request.meta.Classification)
	}
	payload, target, err := prepareBackendPayload(request, salt)
	if err != nil {
		http.Error(w, "backend request could not be prepared", http.StatusBadGateway)
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	backendRequest, err := http.NewRequestWithContext(reqCtx, http.MethodPost, target.String(), bytes.NewReader(payload))
	if err != nil {
		http.Error(w, "backend request invalid", http.StatusBadGateway)
		return
	}
	backendRequest.Header.Set(contentTypeHeader, contentTypeJSON)
	objective := request.policy.InferenceObjective
	if objective == "" {
		objective = request.backend.InferenceObjective
	}
	if objective != "" {
		backendRequest.Header.Set("x-llm-d-inference-objective", objective)
	}
	if request.meta.MaxWaitMS > 0 {
		backendRequest.Header.Set("x-llm-d-inference-ttl", (time.Duration(request.meta.MaxWaitMS) * time.Millisecond).String())
	}
	// The tenant comes from the API key lookup in parseInferenceRequest. Never
	// forward a caller-provided fairness identity to the endpoint picker.
	backendRequest.Header.Set("x-llm-d-inference-fairness-id", request.tenant)
	started := time.Now()
	response, err := s.client.Do(backendRequest)
	if err != nil {
		http.Error(w, "backend unavailable", http.StatusBadGateway)
		return
	}
	defer func() { _ = response.Body.Close() }()
	if !successfulResponse(response.StatusCode) {
		status := http.StatusBadGateway
		if response.StatusCode == http.StatusTooManyRequests || response.StatusCode == http.StatusGatewayTimeout {
			status = response.StatusCode
			if retryAfter := response.Header.Get("Retry-After"); retryAfter != "" {
				w.Header().Set("Retry-After", retryAfter)
			}
		}
		w.WriteHeader(status)
		_, _ = io.Copy(w, io.LimitReader(response.Body, 1<<20))
		return
	}
	if request.stream {
		s.forwardStream(w, response, request, res, started)
		return
	}
	s.forwardJSON(w, ctx, response, request, res, started)
}

func prepareBackendPayload(request inferenceRequest, salt string) ([]byte, *url.URL, error) {
	delete(request.body, "gateway_requirements")
	// Normalize the output limit to the same value used for admission.
	delete(request.body, "max_tokens")
	delete(request.body, "max_completion_tokens")
	if request.backend.HealthMode == kubernetesVLLMHealth {
		request.body["max_completion_tokens"] = request.maxTokens
	} else {
		request.body["max_tokens"] = request.maxTokens
	}
	if salt != "" {
		request.body["cache_salt"] = salt
	}
	if request.stream {
		request.body["stream_options"] = map[string]any{"include_usage": true}
	}
	payload, err := json.Marshal(request.body)
	if err != nil {
		return nil, nil, err
	}
	target, err := url.Parse(strings.TrimRight(request.backend.URL, "/") + "/v1/chat/completions")
	if err != nil {
		return nil, nil, err
	}
	return payload, target, nil
}

func successfulResponse(status int) bool {
	return status >= http.StatusOK && status < http.StatusMultipleChoices
}

func (s *Server) forwardStream(w http.ResponseWriter, response *http.Response, request inferenceRequest, res reservation, started time.Time) {
	usage, ttft, complete := relaySSE(w, response, started)
	if complete {
		s.finishRequest(request.tenant, res, usage.withReservationFallback(request.outputBudget), float64(ttft.Microseconds())/1000, time.Since(started), request.backend.HourlyCost)
	}
}

func (s *Server) forwardJSON(w http.ResponseWriter, ctx context.Context, response *http.Response, request inferenceRequest, res reservation, started time.Time) {
	data, err := io.ReadAll(io.LimitReader(response.Body, maxJSONResponseBytes+1))
	if err != nil || len(data) > maxJSONResponseBytes || !validJSONObject(data) {
		http.Error(w, "backend response failed", http.StatusBadGateway)
		return
	}
	w.Header().Set(contentTypeHeader, contentTypeJSON)
	w.Header().Set("X-Gateway-Cache", "miss")
	w.WriteHeader(response.StatusCode)
	if _, err := w.Write(data); err != nil {
		return
	}
	usage := responseUsage(data)
	if len(data) <= s.cfg.CacheMaxBytes && usage.Total > 0 {
		_ = s.redis.putCache(ctx, request.cacheKey, data, s.cfg.CacheTTL, s.cfg.CacheMaxEntries)
	}
	s.finishRequest(request.tenant, res, usage.withReservationFallback(request.outputBudget), 0, time.Since(started), request.backend.HourlyCost)
}

type tokenUsage struct {
	Total      int64  `json:"total_tokens"`
	Completion *int64 `json:"completion_tokens"`
}

func (u tokenUsage) withReservationFallback(budget int64) tokenUsage {
	if u.Completion == nil || *u.Completion < 0 {
		u.Completion = &budget
	}
	return u
}

func validJSONObject(data []byte) bool {
	data = bytes.TrimSpace(data)
	return len(data) > 0 && data[0] == '{' && json.Valid(data)
}

func responseUsage(data []byte) tokenUsage {
	var response struct {
		Usage tokenUsage `json:"usage"`
	}
	if json.Unmarshal(data, &response) != nil {
		return tokenUsage{}
	}
	return response.Usage
}

func (s *Server) release(res reservation) {
	c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if e := s.redis.finish(c, res, 0); e != nil {
		s.logger.Error("reservation release failed", "tenant", res.tenant, "error", e)
	}
}
func (s *Server) route(model string, m requestMeta) *Backend {
	xs := make([]Backend, 0)
	for _, b := range s.cfg.Backends {
		if b.Model != model || b.Classification < m.Classification {
			continue
		}
		if m.LatencyBudgetMS > 0 && b.LatencyMS > m.LatencyBudgetMS {
			continue
		}
		ok := true
		for _, cap := range m.Capabilities {
			if !contains(b.Capabilities, cap) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		if !s.backendHealthy(b) {
			continue
		}
		xs = append(xs, b)
	}
	if len(xs) == 0 {
		return nil
	}
	sortedBackends(xs)
	return &xs[0]
}
func (s *Server) backendHealthy(b Backend) bool {
	h := s.health.get(b.Name)
	return h.ok && time.Since(h.observed) <= s.cfg.HealthFreshness
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	for _, b := range s.cfg.Backends {
		if s.backendHealthy(b) {
			s.healthz(w, r)
			return
		}
	}
	http.Error(w, "no recently verified backend", http.StatusServiceUnavailable)
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	if e := s.redis.ping(ctx); e != nil {
		http.Error(w, "redis unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "ok")
}
func (s *Server) finishRequest(tenant string, res reservation, usage tokenUsage, ttftMS float64, d time.Duration, hourlyCost float64) {
	c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var generated int64
	if usage.Completion != nil {
		generated = *usage.Completion
	}
	if err := s.redis.finish(c, res, generated); err != nil {
		s.logger.Error("reservation settlement failed", "tenant", tenant, "error", err)
	}
	active := res.active
	if active < 1 {
		active = 1
	}
	cost := hourlyCost * d.Seconds() / 3600 / float64(active)
	if e := s.redis.ledger(c, tenant, usage.Total, d, ttftMS, cost); e != nil {
		s.logger.Error("usage ledger update failed", "tenant", tenant, "error", e)
	}
}
func cacheKeyFor(tenant string, classification int, backend Backend, body map[string]any) string {
	data, _ := json.Marshal([]any{
		tenant, classification, backend.Model, backend.Name, backend.Identity, backend.Generation, body,
	})
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

func (s *Server) prefixSalt(tenant string, classification int) string {
	m := hmac.New(sha256.New, s.secret)
	_, _ = io.WriteString(m, tenant+"|"+strconv.Itoa(classification))
	return hex.EncodeToString(m.Sum(nil))
}
