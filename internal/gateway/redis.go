package gateway

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

type redisStore struct{ client *redis.Client }

func newRedis(c Config) *redisStore {
	o := &redis.Options{Addr: c.RedisAddress, Password: c.RedisPassword, DialTimeout: 2 * time.Second, ReadTimeout: 3 * time.Second, WriteTimeout: 3 * time.Second}
	if c.RedisTLS {
		o.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	return &redisStore{redis.NewClient(o)}
}

// The active sorted set is the lease clock for both concurrency and held
// tokens. Keep per-request expiry even while new calls refresh the key TTLs.
var reserveScript = redis.NewScript(`
local id, now, expires, hour = ARGV[1], tonumber(ARGV[2]), tonumber(ARGV[3]), ARGV[4]
local maxRate, maxConcurrent = tonumber(ARGV[5]), tonumber(ARGV[6])
local outputTokens, quota = tonumber(ARGV[7]), tonumber(ARGV[8])
local activeKey, rateKey, heldKey, hoursKey, usageKey = unpack(KEYS)

redis.call('ZREMRANGEBYSCORE', activeKey, '-inf', now)
redis.call('ZREMRANGEBYSCORE', rateKey, '-inf', now - 60000)
local reserved = 0
local held = redis.call('HGETALL', heldKey)
for i = 1, #held, 2 do
    local request = held[i]
    if not redis.call('ZSCORE', activeKey, request) then
        redis.call('HDEL', heldKey, request)
        redis.call('HDEL', hoursKey, request)
    else
        local admissionHour = redis.call('HGET', hoursKey, request)
        if not admissionHour or admissionHour == hour then
            reserved = reserved + tonumber(held[i + 1])
        end
    end
end

local active = redis.call('ZCARD', activeKey)
if redis.call('ZSCORE', activeKey, id) then return active end
if active >= maxConcurrent then return -2 end
if redis.call('ZCARD', rateKey) >= maxRate then return -1 end
local used = tonumber(redis.call('GET', usageKey) or '0')
if used + reserved + outputTokens > quota then return -3 end
redis.call('ZADD', activeKey, expires, id)
redis.call('ZADD', rateKey, now, id)
redis.call('HSET', heldKey, id, ARGV[7])
redis.call('HSET', hoursKey, id, hour)
local latest = redis.call('ZRANGE', activeKey, -1, -1, 'WITHSCORES')
local ttl = tonumber(latest[2]) - now
redis.call('PEXPIRE', activeKey, ttl)
redis.call('PEXPIRE', heldKey, ttl)
redis.call('PEXPIRE', hoursKey, ttl)
redis.call('PEXPIRE', rateKey, 120000)
return active + 1
`)

var finishScript = redis.NewScript(`
local id, tokens, now = ARGV[1], tonumber(ARGV[2]), tonumber(ARGV[3])
local activeKey, heldKey, hoursKey, usageKey = unpack(KEYS)
local expires = tonumber(redis.call('ZSCORE', activeKey, id) or '0')
if tokens > 0 and expires > now and redis.call('HEXISTS', heldKey, id) == 1 then
    redis.call('INCRBY', usageKey, ARGV[2])
    redis.call('EXPIRE', usageKey, 7200)
end
redis.call('ZREM', activeKey, id)
redis.call('HDEL', heldKey, id)
redis.call('HDEL', hoursKey, id)
return 1
`)

type reservation struct {
	id, tenant, hour string
	active           int
}

func (r *redisStore) reserve(ctx context.Context, tenant string, p TenantPolicy, maxTokens int64, ttl time.Duration) (reservation, int, error) {
	return r.reserveAt(ctx, tenant, p, maxTokens, ttl, time.Now())
}

func (r *redisStore) reserveAt(ctx context.Context, tenant string, p TenantPolicy, maxTokens int64, ttl time.Duration, now time.Time) (reservation, int, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return reservation{}, 0, err
	}
	res := reservation{
		id:     hex.EncodeToString(b),
		tenant: tenant,
		hour:   now.UTC().Format("2006010215"),
	}
	t := tenantKey(tenant)
	keys := []string{
		"admit:active:" + t,
		"admit:rate:" + t,
		"admit:reserved:" + t,
		"admit:reserved-hours:" + t,
		res.outputUsageKey(t),
	}
	result, err := reserveScript.Run(ctx, r.client, keys, res.id, now.UnixMilli(), now.Add(ttl).UnixMilli(),
		res.hour, p.RequestsPerMinute, p.MaxConcurrent, maxTokens, p.TokenQuotaPerHour).Int()
	if err != nil {
		return reservation{}, 0, err
	}
	if result < 0 {
		return reservation{}, result, nil
	}
	res.active = result
	return res, 0, nil
}

func (res reservation) outputUsageKey(tenantHash string) string {
	return "usage:output-tokens:" + tenantHash + ":" + res.hour
}

func (r *redisStore) finish(ctx context.Context, res reservation, outputTokens int64) error {
	if res.id == "" {
		return nil
	}
	t := tenantKey(res.tenant)
	keys := []string{
		"admit:active:" + t,
		"admit:reserved:" + t,
		"admit:reserved-hours:" + t,
		res.outputUsageKey(t),
	}
	return finishScript.Run(ctx, r.client, keys, res.id, outputTokens, time.Now().UnixMilli()).Err()
}

func (r *redisStore) cached(ctx context.Context, key string) ([]byte, error) {
	v, e := r.client.Get(ctx, key).Bytes()
	if errors.Is(e, redis.Nil) {
		return nil, nil
	}
	return v, e
}
func (r *redisStore) putCache(ctx context.Context, key string, b []byte, ttl time.Duration, maxEntries int) error {
	const script = "redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2]); redis.call('ZADD', KEYS[2], ARGV[4], KEYS[1]); redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', ARGV[4] - ARGV[2]); while redis.call('ZCARD', KEYS[2]) > tonumber(ARGV[3]) do local old = redis.call('ZRANGE', KEYS[2], 0, 0)[1]; if not old then break end; redis.call('DEL', old); redis.call('ZREM', KEYS[2], old) end; redis.call('PEXPIRE', KEYS[2], ARGV[2]); return 1"
	return r.client.Eval(ctx, script, []string{key, "gateway:cache:index"}, b, ttl.Milliseconds(), maxEntries, time.Now().UnixMilli()).Err()
}
func (r *redisStore) ledger(ctx context.Context, tenant string, tokens int64, latency time.Duration, ttftMS, cost float64) error {
	k := "ledger:" + tenantKey(tenant) + ":" + time.Now().UTC().Format("2006010215")
	p := r.client.Pipeline()
	p.HIncrBy(ctx, k, "tokens", tokens)
	p.HIncrBy(ctx, k, "requests", 1)
	p.HIncrByFloat(ctx, k, "latency_ms", float64(latency.Microseconds())/1000)
	p.HIncrByFloat(ctx, k, "ttft_ms", ttftMS)
	p.HIncrByFloat(ctx, k, "cost", cost)
	p.Expire(ctx, k, 48*time.Hour)
	_, e := p.Exec(ctx)
	return e
}
func (r *redisStore) close() error                   { return r.client.Close() }
func (r *redisStore) ping(ctx context.Context) error { return r.client.Ping(ctx).Err() }
