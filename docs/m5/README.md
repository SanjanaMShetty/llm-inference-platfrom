# M5: Multi-Tenant Gateway

## Request flow

Client API key -> server-side tenant lookup -> policy checks -> fresh backend selection -> Redis reservations -> tenant-scoped exact cache -> SSE or JSON relay -> reservation settlement and usage ledger.

## Implemented behavior

- POST /v1/chat/completions requires Authorization: Bearer. GATEWAY_API_KEYS is a comma-separated list of tenant-id=api-key. The verified key resolves the tenant server-side. Caller-provided tenant headers are ignored.
- Tenant policy checks model allowlist, maximum classification, request rate, concurrent requests, and hourly generated-token quota. Requests may specify strict routing requirements in gateway_requirements: classification (1 Public, 2 Internal, or 3 Restricted), non-empty capability names, latencyBudgetMs, and maxWaitMs. Omit classification or use 0 when no classification requirement applies. Zero latency or wait budgets leave that constraint unset. Invalid or unknown requirements return 400. A well-formed request with no backend meeting its constraints receives 503.
- Backend candidates are filtered by model, classification, capabilities, latency budget, and fresh health identity/generation, then ordered by hourly cost and estimated latency. The default health probe requires matching JSON identity and generation from the backend /health endpoint. For stock vLLM in Kubernetes, set healthMode to vllm-kubernetes and point healthURL at the model Service. The gateway verifies the named InferenceService, its configured classification ceiling and expected and observed generation, the current rollout of its owned Deployment, the model ID advertised by vLLM, and TCP connectivity to a separate route URL. The gateway checks this using its own Kubernetes service account. Use the authenticated M8 smoke check to verify requests actually reach vLLM through llm-d.
- Redis admission uses atomic Lua scripts with a sliding one-minute rate window, concurrency leases, and reserved token budgets. Redis errors fail closed with HTTP 503. Rate, concurrency, and quota denials return HTTP 429. Request cancellation and graceful shutdown release reservations through deferred cleanup; leases expire after the configured TTL if the gateway process disappears, including when other requests continue refreshing the tenant's Redis keys.
- Admission reserves the enforced output limit multiplied by the number of choices. Completed requests settle against completion_tokens in their UTC admission hour. When a successful backend response omits completion usage, settlement uses the reserved output budget. Answer-cache hits release their hold without charging generated tokens. The output-only counters use a new Redis key, so quotas start empty once when upgrading from the previous total-token accounting.
- Exact non-streaming answers use a bounded response-size cache keyed by tenant, classification, backend identity and generation, model, and the full JSON request including sampling settings. Entries have a TTL. Valid JSON responses above the cache entry limit still reach the client, up to a separate 16 MiB response limit. Invalid or oversized JSON returns 502. Streaming responses bypass this answer cache.
- SSE responses are relayed as they arrive. The relay captures first-token timing and usage, and treats a stream as complete only after a valid SSE frame carrying [DONE]. Malformed or interrupted streams close without a terminal event and release their reservations.
- Prefix-cache salt is HMAC-SHA256 under GATEWAY_SECRET, derived from tenant and classification. It is sent in the cache_salt JSON field only to backends configured with supportsPrefixSalt=true. The gateway drops any caller-supplied value before selecting its own.
- Hourly Redis ledger records total tokens, request count, latency, and allocated GPU cost. The gateway estimates request cost from the backend's hourly rate, the request duration, and that tenant's admitted concurrency at the start. Treat this as an estimate because overlapping requests from other tenants and other backends can distort the allocation. Use the M8 infrastructure cost calculation for cloud-run results.
- /livez checks the gateway process. /healthz checks Redis, and /readyz requires Redis and at least one recently verified backend. Kubernetes uses /livez for liveness and /readyz for readiness. SIGINT/SIGTERM stops acceptance, drains connections for up to 30 seconds, then closes Redis.

## Local setup

1. Copy config/gateway.example.json to config/gateway.json and set backend URL, model, identity, generation, and Redis address.
2. Export GATEWAY_SECRET with at least 32 random bytes, GATEWAY_API_KEYS as team-a=<long-random-key>, and REDIS_PASSWORD if Redis requires authentication.
3. Start Redis and a backend whose /health response includes the configured identity and generation. Start the gateway with go run ./cmd/gateway -config config/gateway.json.
4. Send OpenAI-compatible requests to http://localhost:8080/v1/chat/completions with the bearer API key. Use gateway_requirements to set classification, capabilities, and latency budget.

## Limits and follow-up

This is the M5 gateway slice, not production tenant provisioning. API keys and policy are static process configuration; key rotation and a control-plane tenant API are follow-up work. Other backend types need an adapter that implements the identity and generation health contract. Enable prefix salting only where the model server uses cache_salt in its prefix-cache key. For the Kubernetes vLLM deployment and its scoped read permissions, see the [M8 setup](../M8.md). Semantic caching, chaos tests, performance evidence, and deployment chart integration remain follow-up tasks. Redis should use private networking and TLS across trust boundaries.

### Cache bounds and backend health identity

The exact-answer cache has a five-minute default TTL, a one-megabyte per-response limit, and a 10,000-entry default cap across the gateway Redis database. Set cacheMaxEntries to change the cap. M8 uses 64 entries, keeping cached response bodies within 64 MiB before Redis overhead. The oldest entries are evicted first.

The fake backend exposes GET /health with its model identity and the fixed fakebackend-v1 generation. Configure the same values on the gateway backend entry. Other adapters must provide the same identity and generation contract; ordinary liveness endpoints are not sufficient.

Hourly Redis ledger records include token totals, request count, end-to-end latency, first-token latency, and allocated GPU cost. TTFT is recorded only for streaming responses that produce a token.
