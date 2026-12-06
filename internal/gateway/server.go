package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type Server struct {
	cfg    Config
	redis  *redisStore
	health *healthRegistry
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
	contentTypeHeader = "Content-Type"
	contentTypeJSON   = "application/json"
)

type inferenceRequest struct {
	tenant    string
	policy    TenantPolicy
	body      map[string]any
	model     string
	meta      requestMeta
	backend   *Backend
	maxTokens int64
	stream    bool
	cacheKey  string
}

func New(c Config, logger *slog.Logger) (*Server, error) {
	if err := ValidateConfig(&c); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{cfg: c, redis: newRedis(c), health: &healthRegistry{states: map[string]healthState{}}, client: &http.Client{Timeout: 0, Transport: &http.Transport{MaxIdleConns: 256, MaxIdleConnsPerHost: 64, IdleConnTimeout: 90 * time.Second, ResponseHeaderTimeout: 2 * time.Minute}}, secret: []byte(c.GatewaySecret), logger: logger}, nil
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
			u, e := url.Parse(b.URL)
			if e != nil {
				s.health.set(b.Name, healthState{reason: "invalid endpoint"})
				return
			}
			u.Path = strings.TrimRight(u.Path, "/") + "/health"
			c, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			req, e := http.NewRequestWithContext(c, http.MethodGet, u.String(), nil)
			if e != nil {
				s.health.set(b.Name, healthState{reason: e.Error()})
				return
			}
			resp, e := s.client.Do(req)
			if e != nil {
				s.health.set(b.Name, healthState{reason: "health check failed"})
				return
			}
			defer func() { _ = resp.Body.Close() }()
			var v struct {
				Identity   string `json:"identity"`
				Generation string `json:"generation"`
			}
			e = json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&v)
			ok := resp.StatusCode == 200 && e == nil && v.Identity == b.Identity && v.Generation == b.Generation
			reason := "healthy"
			if !ok {
				reason = "identity, generation, or health mismatch"
			}
			s.health.set(b.Name, healthState{ok: ok, observed: time.Now(), reason: reason})
		}(b)
	}
}
func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		s.healthz(w, r)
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
	meta := parseRequestMeta(body)
	if meta.MaxWaitMS < 0 || meta.MaxWaitMS > int((5*time.Minute)/time.Millisecond) {
		http.Error(w, "maxWaitMs must be between 0 and 300000", http.StatusBadRequest)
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
	maxTokens := requestTokenLimit(body)
	if maxTokens > policy.TokenQuotaPerHour {
		http.Error(w, "token budget exceeds quota", http.StatusTooManyRequests)
		return inferenceRequest{}, false
	}
	stream, _ := body["stream"].(bool)
	cacheKey := "cache:" + s.cacheKey(id.tenant, meta.Classification, model, body)
	return inferenceRequest{tenant: id.tenant, policy: policy, body: body, model: model, meta: meta, backend: backend, maxTokens: maxTokens, stream: stream, cacheKey: cacheKey}, true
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

func parseRequestMeta(body map[string]any) requestMeta {
	var meta requestMeta
	requirements, ok := body["gateway_requirements"].(map[string]any)
	if !ok {
		return meta
	}
	meta.Classification = int(number(requirements["classification"]))
	meta.LatencyBudgetMS = int(number(requirements["latencyBudgetMs"]))
	meta.MaxWaitMS = int(number(requirements["maxWaitMs"]))
	capabilities, ok := requirements["capabilities"].([]any)
	if !ok {
		return meta
	}
	for _, item := range capabilities {
		if capability, ok := item.(string); ok {
			meta.Capabilities = append(meta.Capabilities, capability)
		}
	}
	return meta
}

func requestTokenLimit(body map[string]any) int64 {
	maxTokens := int64(number(body["max_tokens"]))
	if maxTokens == 0 {
		maxTokens = int64(number(body["max_completion_tokens"]))
	}
	if maxTokens <= 0 {
		return 256
	}
	return maxTokens
}

func (s *Server) handleInference(w http.ResponseWriter, r *http.Request, request inferenceRequest) {
	res, denial, err := s.redis.reserve(r.Context(), request.tenant, request.policy, request.maxTokens, s.cfg.ReservationTTL)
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
	s.finishRequest(request.tenant, res, responseTokenCount(cached), 0, time.Nanosecond, request.backend.HourlyCost)
	return true
}

func (s *Server) forwardInference(w http.ResponseWriter, ctx context.Context, request inferenceRequest, res reservation) {
	payload, target, err := prepareBackendPayload(request)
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
	if request.backend.SupportsPrefixSalt {
		backendRequest.Header.Set("X-Prefix-Cache-Salt", s.prefixSalt(request.tenant, request.meta.Classification))
	}
	started := time.Now()
	response, err := s.client.Do(backendRequest)
	if err != nil {
		http.Error(w, "backend unavailable", http.StatusBadGateway)
		return
	}
	defer func() { _ = response.Body.Close() }()
	if !successfulResponse(response.StatusCode) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.Copy(w, io.LimitReader(response.Body, 1<<20))
		return
	}
	if request.stream {
		s.forwardStream(w, response, request, res, started)
		return
	}
	s.forwardJSON(w, ctx, response, request, res, started)
}

func prepareBackendPayload(request inferenceRequest) ([]byte, *url.URL, error) {
	delete(request.body, "gateway_requirements")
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
	tokens, ttft, complete := s.relaySSE(w, response, started)
	if complete {
		s.finishRequest(request.tenant, res, tokens, float64(ttft.Microseconds())/1000, time.Since(started), request.backend.HourlyCost)
	}
}

func (s *Server) forwardJSON(w http.ResponseWriter, ctx context.Context, response *http.Response, request inferenceRequest, res reservation, started time.Time) {
	data, err := io.ReadAll(io.LimitReader(response.Body, int64(s.cfg.CacheMaxBytes)+1))
	if err != nil {
		http.Error(w, "backend response failed", http.StatusBadGateway)
		return
	}
	w.Header().Set(contentTypeHeader, contentTypeJSON)
	w.Header().Set("X-Gateway-Cache", "miss")
	w.WriteHeader(response.StatusCode)
	_, _ = w.Write(data)
	tokens := responseTokenCount(data)
	if tokens <= 0 {
		return
	}
	if len(data) <= s.cfg.CacheMaxBytes {
		_ = s.redis.putCache(ctx, request.cacheKey, data, s.cfg.CacheTTL, s.cfg.CacheMaxEntries)
	}
	s.finishRequest(request.tenant, res, tokens, 0, time.Since(started), request.backend.HourlyCost)
}

func responseTokenCount(data []byte) int64 {
	var response map[string]any
	if json.Unmarshal(data, &response) != nil {
		return 0
	}
	usage, _ := response["usage"].(map[string]any)
	return int64(number(usage["total_tokens"]))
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
		h := s.health.get(b.Name)
		if !h.ok || time.Since(h.observed) > s.cfg.HealthFreshness {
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
func (s *Server) relaySSE(w http.ResponseWriter, resp *http.Response, started time.Time) (int64, time.Duration, bool) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(resp.StatusCode)
	f, ok := w.(http.Flusher)
	if !ok {
		return 0, 0, false
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 4096), 1<<20)
	var first time.Duration
	var tokens int64
	done := false
	for sc.Scan() {
		line := sc.Bytes()
		if bytes.HasPrefix(line, []byte("data:")) {
			d := strings.TrimSpace(string(bytes.TrimPrefix(line, []byte("data:"))))
			if d == "[DONE]" {
				done = true
			}
			var ev struct {
				Choices []struct {
					Delta map[string]any `json:"delta"`
				} `json:"choices"`
				Usage struct {
					Total int64 `json:"total_tokens"`
				} `json:"usage"`
			}
			if json.Unmarshal([]byte(d), &ev) == nil {
				if ev.Usage.Total > 0 {
					tokens = ev.Usage.Total
				}
				for _, c := range ev.Choices {
					if c.Delta["content"] != nil && first == 0 {
						first = time.Since(started)
					}
				}
			}
		}
		_, _ = w.Write(append(append([]byte{}, line...), 10))
		f.Flush()
	}
	return tokens, first, done && sc.Err() == nil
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
func (s *Server) finishRequest(tenant string, res reservation, tokens int64, ttftMS float64, d time.Duration, hourlyCost float64) {
	c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.redis.finish(c, res, tokens)
	active := res.active
	if active < 1 {
		active = 1
	}
	cost := hourlyCost * d.Seconds() / 3600 / float64(active)
	if e := s.redis.ledger(c, tenant, tokens, d, ttftMS, cost); e != nil {
		s.logger.Error("usage ledger update failed", "tenant", tenant, "error", e)
	}
}
func (s *Server) cacheKey(tenant string, classification int, model string, body map[string]any) string {
	data, _ := json.Marshal(body)
	h := sha256.Sum256(append([]byte(fmt.Sprintf("%s|%d|%s|", tenant, classification, model)), data...))
	return hex.EncodeToString(h[:])
}
func (s *Server) prefixSalt(tenant string, classification int) string {
	m := hmac.New(sha256.New, s.secret)
	_, _ = io.WriteString(m, tenant+"|"+strconv.Itoa(classification))
	return hex.EncodeToString(m.Sum(nil))
}
func number(v any) float64 { n, _ := v.(float64); return n }
