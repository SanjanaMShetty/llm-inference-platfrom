package gateway

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	classificationPublic = iota + 1
	classificationInternal
	classificationRestricted
)

type TenantPolicy struct {
	AllowedModels     []string `json:"allowedModels"`
	MaxClassification int      `json:"maxClassification"`
	RequestsPerMinute int      `json:"requestsPerMinute"`
	MaxConcurrent     int      `json:"maxConcurrent"`
	// TokenQuotaPerHour bounds generated completion tokens per UTC admission hour.
	TokenQuotaPerHour int64 `json:"tokenQuotaPerHour"`
	// InferenceObjective is selected from trusted tenant policy, never from a
	// caller-supplied header. Empty lets the configured backend objective apply.
	InferenceObjective string `json:"inferenceObjective,omitempty"`
}
type Backend struct {
	Name               string   `json:"name"`
	Model              string   `json:"model"`
	URL                string   `json:"url"`
	Identity           string   `json:"identity"`
	Generation         string   `json:"generation"`
	Classification     int      `json:"classification"`
	Capabilities       []string `json:"capabilities"`
	LatencyMS          int      `json:"latencyMs"`
	HourlyCost         float64  `json:"hourlyCost"`
	SupportsPrefixSalt bool     `json:"supportsPrefixSalt"`
	// HealthMode defaults to the backend's JSON identity endpoint.
	HealthMode      string `json:"healthMode,omitempty"`
	HealthURL       string `json:"healthURL,omitempty"`
	HealthNamespace string `json:"healthNamespace,omitempty"`
	HealthService   string `json:"healthService,omitempty"`
	// InferenceObjective is the llm-d objective stamped on routed requests. Empty
	// means use the EPP's default priority band.
	InferenceObjective string `json:"inferenceObjective,omitempty"`
}
type Config struct {
	Listen          string                  `json:"listen"`
	RedisAddress    string                  `json:"redisAddress"`
	RedisPassword   string                  `json:"redisPassword"`
	RedisTLS        bool                    `json:"redisTLS"`
	GatewaySecret   string                  `json:"gatewaySecret"`
	Tenants         map[string]TenantPolicy `json:"tenants"`
	APIKeys         map[string]string       `json:"-"`
	Backends        []Backend               `json:"backends"`
	ReservationTTL  time.Duration           `json:"-"`
	CacheTTL        time.Duration           `json:"-"`
	CacheMaxBytes   int                     `json:"-"`
	CacheMaxEntries int                     `json:"cacheMaxEntries"`
	HealthFreshness time.Duration           `json:"-"`
}
type identity struct{ tenant string }
type healthState struct {
	ok       bool
	observed time.Time
	reason   string
}
type healthRegistry struct {
	mu     sync.RWMutex
	states map[string]healthState
}

func (h *healthRegistry) set(name string, s healthState) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.states[name] = s
}
func (h *healthRegistry) get(name string) healthState {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.states[name]
}

func ValidateConfig(c *Config) error {
	setConfigDefaults(c)
	if err := validateCacheSettings(c); err != nil {
		return err
	}
	if err := validateCredentials(c); err != nil {
		return err
	}
	if err := validateTenantPolicies(c); err != nil {
		return err
	}
	return validateBackends(c)
}

func setConfigDefaults(c *Config) {
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	if c.RedisAddress == "" {
		c.RedisAddress = "localhost:6379"
	}
	if c.ReservationTTL == 0 {
		c.ReservationTTL = 6 * time.Minute
	}
	if c.CacheTTL == 0 {
		c.CacheTTL = 5 * time.Minute
	}
	if c.CacheMaxBytes == 0 {
		c.CacheMaxBytes = 1 << 20
	}
	if c.CacheMaxEntries == 0 {
		c.CacheMaxEntries = 10000
	}
	if c.HealthFreshness == 0 {
		c.HealthFreshness = 15 * time.Second
	}
}

func validateCacheSettings(c *Config) error {
	if c.CacheMaxEntries < 1 {
		return errors.New("cache max entries must be positive")
	}
	return nil
}

func validateCredentials(c *Config) error {
	if len(c.Tenants) == 0 || len(c.APIKeys) == 0 {
		return errors.New("at least one tenant and API key are required")
	}
	if len(c.GatewaySecret) < 32 {
		return errors.New("gateway secret must contain at least 32 bytes")
	}
	for key, tenant := range c.APIKeys {
		if len(key) < 24 {
			return fmt.Errorf("API key for tenant %s is too short", tenant)
		}
		if _, ok := c.Tenants[tenant]; !ok {
			return fmt.Errorf("API key references unknown tenant %s", tenant)
		}
	}
	return nil
}

func validateTenantPolicies(c *Config) error {
	for id, policy := range c.Tenants {
		if id == "" || policy.MaxConcurrent < 1 || policy.RequestsPerMinute < 1 || policy.TokenQuotaPerHour < 1 {
			return fmt.Errorf("tenant %s has invalid limits", id)
		}
		if policy.MaxClassification < 0 || policy.MaxClassification > classificationRestricted {
			return fmt.Errorf("tenant %s has invalid maxClassification", id)
		}
		if policy.InferenceObjective != "" && len(validation.IsDNS1123Subdomain(policy.InferenceObjective)) > 0 {
			return fmt.Errorf("tenant %s has invalid inferenceObjective", id)
		}
	}
	return nil
}

func validateBackends(c *Config) error {
	if len(c.Backends) == 0 {
		return errors.New("at least one backend is required")
	}
	names := make(map[string]struct{}, len(c.Backends))
	for _, backend := range c.Backends {
		if !validBackendURL(backend.URL) {
			return fmt.Errorf("backend %s has invalid URL", backend.Name)
		}
		if backend.Name == "" || backend.Model == "" || backend.Identity == "" || backend.Generation == "" {
			return errors.New("backend requires name, model, identity, and generation")
		}
		if _, exists := names[backend.Name]; exists {
			return fmt.Errorf("backend name %q is duplicated", backend.Name)
		}
		names[backend.Name] = struct{}{}
		if backend.Classification < 0 || backend.Classification > classificationRestricted {
			return fmt.Errorf("backend %s has invalid classification", backend.Name)
		}
		if err := validateHealthMode(backend); err != nil {
			return err
		}
		if backend.InferenceObjective != "" && len(validation.IsDNS1123Subdomain(backend.InferenceObjective)) > 0 {
			return fmt.Errorf("backend %s has invalid inferenceObjective", backend.Name)
		}
	}
	return nil
}

func validBackendURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" &&
		u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

func validateHealthMode(b Backend) error {
	switch b.HealthMode {
	case "":
		if b.HealthURL == "" && b.HealthNamespace == "" && b.HealthService == "" {
			return nil
		}
	case kubernetesVLLMHealth:
		gen, err := strconv.ParseInt(b.Generation, 10, 64)
		if err == nil && gen > 0 && b.Identity == b.Model && validBackendURL(b.HealthURL) &&
			len(validation.IsDNS1123Label(b.HealthNamespace)) == 0 &&
			len(validation.IsDNS1035Label(b.HealthService)) == 0 {
			return nil
		}
	}
	return fmt.Errorf("backend %s has invalid health configuration for mode %q", b.Name, b.HealthMode)
}

func authenticate(c *Config, bearer string) (identity, bool) {
	if bearer == "" {
		return identity{}, false
	}
	got := sha256.Sum256([]byte(bearer))
	for key, tenant := range c.APIKeys {
		want := sha256.Sum256([]byte(key))
		if subtle.ConstantTimeCompare(got[:], want[:]) == 1 {
			return identity{tenant}, true
		}
	}
	return identity{}, false
}
func tenantKey(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}
func sortedBackends(xs []Backend) {
	sort.SliceStable(xs, func(i, j int) bool {
		if xs[i].HourlyCost == xs[j].HourlyCost {
			return xs[i].LatencyMS < xs[j].LatencyMS
		}
		return xs[i].HourlyCost < xs[j].HourlyCost
	})
}
func bearerToken(header string) string {
	p := strings.SplitN(header, " ", 2)
	if len(p) != 2 || !strings.EqualFold(p[0], "Bearer") {
		return ""
	}
	return strings.TrimSpace(p[1])
}
