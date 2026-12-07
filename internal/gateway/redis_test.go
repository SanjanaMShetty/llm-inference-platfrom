package gateway

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

func TestExpiredReservationReleasesHeldQuotaDuringTraffic(t *testing.T) {
	ctx := context.Background()
	store := newRedis(Config{RedisAddress: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = store.close() })
	policy := TenantPolicy{RequestsPerMinute: 10, MaxConcurrent: 2, TokenQuotaPerHour: 100}
	tenant := "busy-tenant"
	now := time.Now().UTC().Truncate(time.Hour)
	lost, denial, err := store.reserveAt(ctx, tenant, policy, 30, 3*time.Second, now)
	if err != nil || denial != 0 {
		t.Fatalf("admit lost request: denial=%d err=%v", denial, err)
	}
	live, denial, err := store.reserveAt(ctx, tenant, policy, 60, time.Minute, now.Add(time.Second))
	if err != nil || denial != 0 {
		t.Fatalf("admit live request: denial=%d err=%v", denial, err)
	}

	// This request restarts traffic after the lost lease expired. The other
	// request keeps the shared Redis keys alive throughout.
	replacement, denial, err := store.reserveAt(ctx, tenant, policy, 40, time.Minute, now.Add(4*time.Second))
	if err != nil || denial != 0 {
		t.Fatalf("expired lease still consuming quota: denial=%d err=%v", denial, err)
	}
	assertReservationHashes(t, store, tenant, lost, live, replacement)
}

func assertReservationHashes(t *testing.T, store *redisStore, tenant string, lost reservation, active ...reservation) {
	t.Helper()
	ctx := context.Background()
	hash := tenantKey(tenant)
	for _, key := range []string{"admit:reserved:" + hash, "admit:reserved-hours:" + hash} {
		assertReservationPresent(t, store, ctx, key, lost.id, false)
		for _, res := range active {
			assertReservationPresent(t, store, ctx, key, res.id, true)
		}
	}
}

func assertReservationPresent(t *testing.T, store *redisStore, ctx context.Context, key, id string, want bool) {
	t.Helper()
	got, err := store.client.HExists(ctx, key, id).Result()
	if err != nil || got != want {
		t.Fatalf("reservation in %s: exists=%t, want %t (err=%v)", key, got, want, err)
	}
}

func TestReservationSettlesOnceInAdmissionHour(t *testing.T) {
	ctx := context.Background()
	store := newRedis(Config{RedisAddress: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = store.close() })
	policy := TenantPolicy{RequestsPerMinute: 10, MaxConcurrent: 2, TokenQuotaPerHour: 100}
	tenant := "crosses-hour"
	newHour := time.Now().UTC().Truncate(time.Hour)
	old, denial, err := store.reserveAt(ctx, tenant, policy, 100, 2*time.Hour, newHour.Add(-time.Second))
	if err != nil || denial != 0 {
		t.Fatalf("admit old-hour request: denial=%d err=%v", denial, err)
	}
	current, denial, err := store.reserveAt(ctx, tenant, policy, 100, 2*time.Hour, newHour)
	if err != nil || denial != 0 {
		t.Fatalf("old lease consumed new-hour token quota: denial=%d err=%v", denial, err)
	}
	for _, tokens := range []int64{60, 60, 0} {
		if err := store.finish(ctx, old, tokens); err != nil {
			t.Fatalf("settle old-hour reservation: %v", err)
		}
	}

	hash := tenantKey(tenant)
	recorded, err := store.client.Get(ctx, old.outputUsageKey(hash)).Int64()
	if err != nil || recorded != 60 {
		t.Fatalf("old-hour usage = %d, want 60 exactly once (err=%v)", recorded, err)
	}
	if count, err := store.client.Exists(ctx, current.outputUsageKey(hash)).Result(); err != nil || count != 0 {
		t.Fatalf("new-hour usage exists = %d, want 0 (err=%v)", count, err)
	}
	if err := store.finish(ctx, current, 60); err != nil {
		t.Fatalf("settle new-hour reservation: %v", err)
	}
	_, denial, err = store.reserveAt(ctx, tenant, policy, 41, time.Minute, newHour.Add(time.Second))
	if err != nil || denial != -3 {
		t.Fatalf("new-hour output quota: denial=%d, want -3 (err=%v)", denial, err)
	}
}
