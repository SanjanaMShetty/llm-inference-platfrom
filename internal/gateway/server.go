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
			defer resp.Body.Close()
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
	id, ok := authenticate(&s.cfg, bearerToken(r.Header.Get("Authorization")))
	if !ok {
		http.Error(w, "unauthorized", 401)
		return
	}
	policy := s.cfg.Tenants[id.tenant]
	raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	if e != nil {
		http.Error(w, "request too large", 413)
		return
	}
	var body map[string]any
	if json.Unmarshal(raw, &body) != nil {
		http.Error(w, "invalid JSON", 400)
		return
	}
	model, _ := body["model"].(string)
	if !contains(policy.AllowedModels, model) {
		http.Error(w, "model not allowed", 403)
		return
	}
	meta := requestMeta{}
	if m, ok := body["gateway_requirements"].(map[string]any); ok {
		meta.Classification = int(number(m["classification"]))
		meta.LatencyBudgetMS = int(number(m["latencyBudgetMs"]))
		if xs, ok := m["capabilities"].([]any); ok {
			for _, x := range xs {
				if v, ok := x.(string); ok {
					meta.Capabilities = append(meta.Capabilities, v)
				}
			}
		}
	}
	if meta.Classification > policy.MaxClassification {
		http.Error(w, "classification exceeds tenant policy", 403)
		return
	}
	backend := s.route(model, meta)
	if backend == nil {
		http.Error(w, "no healthy backend satisfies policy", 503)
		return
	}
	maxTokens := int64(number(body["max_tokens"]))
	if maxTokens == 0 {
		maxTokens = int64(number(body["max_completion_tokens"]))
	}
	if maxTokens <= 0 {
		maxTokens = 256
	}
	if maxTokens > policy.TokenQuotaPerHour {
		http.Error(w, "token budget exceeds quota", 429)
		return
	}
	ctx := r.Context()
	res, denial, e := s.redis.reserve(ctx, id.tenant, policy, maxTokens, s.cfg.ReservationTTL)
	if e != nil {
		s.logger.Error("Redis admission unavailable", "error", e)
		http.Error(w, "admission service unavailable", 503)
		return
	}
	if denial != 0 {
		http.Error(w, "tenant quota exceeded", 429)
		return
	}
	defer s.release(res)
	stream, _ := body["stream"].(bool)
	cacheKey := "cache:" + s.cacheKey(id.tenant, meta.Classification, model, body)
	if !stream {
		if cached, e := s.redis.cached(ctx, cacheKey); e == nil && len(cached) > 0 {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Gateway-Cache", "hit")
			_, _ = w.Write(cached)
			var v struct {
				Usage struct {
					Total int64 `json:"total_tokens"`
				} `json:"usage"`
			}
			_ = json.Unmarshal(cached, &v)
			s.finishRequest(id.tenant, res, v.Usage.Total, 0, time.Nanosecond, backend.HourlyCost)
			return
		}
	}
	delete(body, "gateway_requirements")
	if stream {
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	payload, _ := json.Marshal(body)
	target, e := url.Parse(strings.TrimRight(backend.URL, "/") + "/v1/chat/completions")
	if e != nil {
		http.Error(w, "backend URL invalid", 502)
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	req, e := http.NewRequestWithContext(reqCtx, http.MethodPost, target.String(), bytes.NewReader(payload))
	if e != nil {
		http.Error(w, "backend request invalid", 502)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if backend.SupportsPrefixSalt {
		req.Header.Set("X-Prefix-Cache-Salt", s.prefixSalt(id.tenant, meta.Classification))
	}
	started := time.Now()
	resp, e := s.client.Do(req)
	if e != nil {
		http.Error(w, "backend unavailable", 502)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		w.WriteHeader(502)
		_, _ = io.Copy(w, io.LimitReader(resp.Body, 1<<20))
		return
	}
	if stream {
		tokens, ttft, complete := s.relaySSE(w, resp)
		if complete {
			s.finishRequest(id.tenant, res, tokens, float64(ttft.Microseconds())/1000, time.Since(started), backend.HourlyCost)
		}
		return
	}
	data, e := io.ReadAll(io.LimitReader(resp.Body, int64(s.cfg.CacheMaxBytes)+1))
	if e != nil {
		http.Error(w, "backend response failed", 502)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Gateway-Cache", "miss")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
	var v struct {
		Usage struct {
			Total int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(data, &v) == nil && v.Usage.Total > 0 {
		if len(data) <= s.cfg.CacheMaxBytes {
			_ = s.redis.putCache(ctx, cacheKey, data, s.cfg.CacheTTL, s.cfg.CacheMaxEntries)
		}
		s.finishRequest(id.tenant, res, v.Usage.Total, 0, time.Since(started), backend.HourlyCost)
	}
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
func (s *Server) relaySSE(w http.ResponseWriter, resp *http.Response) (int64, time.Duration, bool) {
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
	start := time.Now()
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
						first = time.Since(start)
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
		http.Error(w, "redis unavailable", 503)
		return
	}
	w.WriteHeader(200)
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
