package modelcache

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func lockPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "lock")
}

func TestAcquireAndRelease(t *testing.T) {
	p := lockPath(t)
	l, err := Acquire(context.Background(), p, LockOptions{StaleAfter: time.Second, PollInterval: 10 * time.Millisecond, Owner: "a"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("lock file missing while held: %v", err)
	}
	l.Release()
	l.Release() // releasing twice is harmless
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock file still present after release: %v", err)
	}
}

func TestSecondAcquirerWaitsForRelease(t *testing.T) {
	p := lockPath(t)
	opts := LockOptions{StaleAfter: 5 * time.Second, PollInterval: 10 * time.Millisecond}
	first, err := Acquire(context.Background(), p, opts, nil)
	if err != nil {
		t.Fatal(err)
	}

	got := make(chan time.Time, 1)
	go func() {
		l, err := Acquire(context.Background(), p, opts, nil)
		if err != nil {
			got <- time.Time{}
			return
		}
		got <- time.Now()
		l.Release()
	}()

	select {
	case <-got:
		t.Fatal("the second acquirer got the lock while the first still held it")
	case <-time.After(150 * time.Millisecond):
	}
	released := time.Now()
	first.Release()
	select {
	case at := <-got:
		if at.IsZero() || at.Before(released) {
			t.Errorf("second acquirer got the lock at %v, before the release at %v", at, released)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the second acquirer never got the lock after release")
	}
}

func TestHeartbeatKeepsALongHeldLockFromBeingTaken(t *testing.T) {
	p := lockPath(t)
	opts := LockOptions{StaleAfter: 400 * time.Millisecond, PollInterval: 20 * time.Millisecond}
	holder, err := Acquire(context.Background(), p, opts, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()

	// Hold well past StaleAfter. A waiter must keep waiting because the holder's
	// heartbeat keeps changing the lock content.
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if _, err := Acquire(ctx, p, opts, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiter should have timed out waiting, got %v", err)
	}
	if holder.Lost() {
		t.Error("the holder must not have lost its lock")
	}
}

func TestStaleLockIsTakenOver(t *testing.T) {
	p := lockPath(t)
	// A holder that crashed: a lock file nobody updates.
	data, _ := json.Marshal(lockFile{Token: "deadbeef", Owner: "crashed", Seq: 3})
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	l, err := Acquire(context.Background(), p, LockOptions{StaleAfter: 300 * time.Millisecond, PollInterval: 20 * time.Millisecond}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond {
		t.Errorf("took over after %s, before the lock could be called stale", elapsed)
	}
}

func TestIncompletePublishedLockIsRecovered(t *testing.T) {
	for name, contents := range map[string]string{"empty": "", "partial": `{"token":`} {
		t.Run(name, func(t *testing.T) {
			p := lockPath(t)
			if err := os.WriteFile(p, []byte(contents), 0o644); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			l, err := Acquire(ctx, p, LockOptions{StaleAfter: 50 * time.Millisecond, PollInterval: 10 * time.Millisecond}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Release()
			got, err := readLock(p)
			if err != nil || got.Token != l.token {
				t.Fatalf("expected a complete lock for the new owner, got %+v: %v", got, err)
			}
		})
	}
}

func TestAcquireHonoursCancellation(t *testing.T) {
	p := lockPath(t)
	holder, err := Acquire(context.Background(), p, LockOptions{StaleAfter: 5 * time.Second, PollInterval: 10 * time.Millisecond}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := Acquire(ctx, p, LockOptions{StaleAfter: 5 * time.Second, PollInterval: 10 * time.Millisecond}, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want a deadline error", err)
	}
}

func TestAbortStopsWaiting(t *testing.T) {
	p := lockPath(t)
	holder, err := Acquire(context.Background(), p, LockOptions{StaleAfter: 5 * time.Second, PollInterval: 10 * time.Millisecond}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	calls := 0
	_, err = Acquire(context.Background(), p, LockOptions{StaleAfter: 5 * time.Second, PollInterval: 10 * time.Millisecond}, func() bool {
		calls++
		return calls >= 3
	})
	if !errors.Is(err, ErrAborted) {
		t.Fatalf("got %v, want ErrAborted", err)
	}
	if calls != 3 {
		t.Errorf("abort was consulted %d times, want 3", calls)
	}
}

func TestAbortIsNotConsultedWhenTheLockIsFree(t *testing.T) {
	p := lockPath(t)
	l, err := Acquire(context.Background(), p, LockOptions{}, func() bool { t.Error("abort must not run when the lock is free"); return true })
	if err != nil {
		t.Fatal(err)
	}
	l.Release()
}
