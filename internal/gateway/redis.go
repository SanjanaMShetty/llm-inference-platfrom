package gateway

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"github.com/redis/go-redis/v9"
	"time"
)

type redisStore struct{ client *redis.Client }

func newRedis(c Config) *redisStore {
	o := &redis.Options{Addr: c.RedisAddress, Password: c.RedisPassword, DialTimeout: 2 * time.Second, ReadTimeout: 3 * time.Second, WriteTimeout: 3 * time.Second}
	if c.RedisTLS {
		o.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	return &redisStore{redis.NewClient(o)}
}

var reserveScript = redis.NewScript(`
local now=tonumber(ARGV[2]);local req=ARGV[1]
redis.call('ZREMRANGEBYSCORE',KEYS[1],'-inf',now);redis.call('ZREMRANGEBYSCORE',KEYS[2],'-inf',now-60000)
if redis.call('ZCARD',KEYS[1])>=tonumber(ARGV[5]) then return -2 end
if redis.call('ZCARD',KEYS[2])>=tonumber(ARGV[4]) then return -1 end
local used=tonumber(redis.call('GET',KEYS[4]) or '0');local reserved=0
for _,v in ipairs(redis.call('HVALS',KEYS[3])) do reserved=reserved+tonumber(v) end
if used+reserved+tonumber(ARGV[6])>tonumber(ARGV[7]) then return -3 end
redis.call('ZADD',KEYS[1],ARGV[3],req);redis.call('ZADD',KEYS[2],now,req);redis.call('HSET',KEYS[3],req,ARGV[6])
redis.call('PEXPIRE',KEYS[1],ARGV[8]);redis.call('PEXPIRE',KEYS[2],120000);redis.call('PEXPIRE',KEYS[3],ARGV[8]);return redis.call('ZCARD',KEYS[1])`)
var finishScript = redis.NewScript(`redis.call('ZREM',KEYS[1],ARGV[1]);redis.call('HDEL',KEYS[2],ARGV[1]);if tonumber(ARGV[2])>0 then redis.call('INCRBY',KEYS[3],ARGV[2]);redis.call('EXPIRE',KEYS[3],ARGV[3]) end;return 1`)

type reservation struct {
	id, tenant string
	active     int
}

func (r *redisStore) reserve(ctx context.Context, tenant string, p TenantPolicy, maxTokens int64, ttl time.Duration) (reservation, int, error) {
	b := make([]byte, 16)
	if _, e := rand.Read(b); e != nil {
		return reservation{}, 0, e
	}
	id := hex.EncodeToString(b)
	t := tenantKey(tenant)
	now := time.Now()
	hour := now.UTC().Format("2006010215")
	keys := []string{"admit:active:" + t, "admit:rate:" + t, "admit:reserved:" + t, "usage:tokens:" + t + ":" + hour}
	result, e := reserveScript.Run(ctx, r.client, keys, id, now.UnixMilli(), now.Add(ttl).UnixMilli(), p.RequestsPerMinute, p.MaxConcurrent, maxTokens, p.TokenQuotaPerHour, ttl.Milliseconds()).Int()
	if e != nil {
		return reservation{}, 0, e
	}
	if result < 0 {
		return reservation{}, result, nil
	}
	return reservation{id, tenant, result}, 0, nil
}
func (r *redisStore) finish(ctx context.Context, res reservation, tokens int64) error {
	if res.id == "" {
		return nil
	}
	t := tenantKey(res.tenant)
	hour := time.Now().UTC().Format("2006010215")
	return finishScript.Run(ctx, r.client, []string{"admit:active:" + t, "admit:reserved:" + t, "usage:tokens:" + t + ":" + hour}, res.id, tokens, 7200).Err()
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
func (r *redisStore) ledger(ctx context.Context, tenant string, tokens int64, latency time.Duration, ttftMS float64, cost float64) error {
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
