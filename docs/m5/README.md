# M5: Multi-Tenant Gateway

## Request flow

Client API key -> server-side tenant lookup -> policy checks -> Redis reservations -> fresh backend selection -> tenant-scoped exact cache -> SSE or JSON relay -> reservation settlement and usage ledger.

## Implemented behavior

- POST /v1/chat/completions requires Authorization: Bearer. GATEWAY_API_KEYS is a comma-separated list of tenant-id=api-key. The verified key resolves the tenant server-side. Caller-provided tenant headers are ignored.
- Tenant policy checks model allowlist, maximum classification, request rate, concurrent requests, and hourly token quota. Requests may specify strict routing requirements in gateway_requirements: integer classification, string-array capabilities, and optional latencyBudgetMs. No backend satisfying every requirement returns 503; the gateway does not silently downgrade.
- Backend candidates are filtered by model, classification, capabilities, latency budget, and fresh health identity/generation, then ordered by hourly cost and estimated latency. A background health probe calls the backend /health endpoint. It must return JSON identity and generation values matching the configured backend.
- Redis admission uses atomic Lua scripts with a sliding one-minute rate window, concurrency leases, and reserved token budgets. Redis errors fail closed with HTTP 503. Rate, concurrency, and quota denials return HTTP 429. Request cancellation and graceful shutdown release reservations through deferred cleanup; leases expire after the configured TTL if the gateway process disappears.
- Exact non-streaming answers use a bounded response-size cache keyed by tenant, classification, model, and the full JSON request including sampling settings. Entries have a TTL. Streaming responses bypass this answer cache.
- SSE responses are relayed as they arrive. The relay captures first-token timing and usage, and treats a stream as complete only after the [DONE] terminal event. Incomplete streams do not settle tokens as completed work.
- Prefix-cache salt is HMAC-SHA256 under GATEWAY_SECRET, derived from tenant and classification. It is sent as X-Prefix-Cache-Salt only to backends configured with supportsPrefixSalt=true.
- Hourly Redis ledger records total tokens, request count, latency, and allocated GPU cost. Cost is allocated by dividing each request's backend hourly rate over its duration by the number of overlapping admitted requests observed for that tenant.
- /healthz reports ready only when Redis is reachable. SIGINT/SIGTERM stops acceptance, drains connections for up to 30 seconds, then closes Redis.

## Local setup

1. Copy config/gateway.example.json to config/gateway.json and set backend URL, model, identity, generation, and Redis address.
2. Export GATEWAY_SECRET with at least 32 random bytes, GATEWAY_API_KEYS as team-a=<long-random-key>, and REDIS_PASSWORD if Redis requires authentication.
3. Start Redis and a backend whose /health response includes the configured identity and generation. Start the gateway with go run ./cmd/gateway -config config/gateway.json.
4. Send OpenAI-compatible requests to http://localhost:8080/v1/chat/completions with the bearer API key. Use gateway_requirements to set classification, capabilities, and latency budget.

## Limits and follow-up

This is the M5 gateway slice, not production tenant provisioning. API keys and policy are static process configuration; key rotation and a control-plane tenant API are follow-up work. The identity and generation health contract must be added to each backend adapter before it can receive traffic. Prefix salting is an adapter contract; enable it only where the model server applies the header to its prefix-cache key. Semantic caching, chaos tests, performance evidence, and deployment chart integration remain follow-up tasks. Redis should use private networking and TLS across trust boundaries.

### Cache bounds and backend health identity

The exact-answer cache has a five-minute default TTL, a one-megabyte per-response limit, and a 10,000-entry default cap across the gateway Redis database. Set cacheMaxEntries to change the cap. The oldest entries are evicted first; tenant, classification, model, and the full request body remain part of the cache key.

The fake backend exposes GET /health with its model identity and the fixed fakebackend-v1 generation. Configure the same values on the gateway backend entry. Other adapters must provide the same identity and generation contract; ordinary liveness endpoints are not sufficient.

Hourly Redis ledger records include token totals, request count, end-to-end latency, first-token latency, and allocated GPU cost. TTFT is recorded only for streaming responses that produce a token.
