package modelcache

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// The lock exists so that replicas starting together do not all download the same
// weights. It is an efficiency measure, not a correctness requirement: downloads
// are written to unique temporary files, verified, and renamed into place, so even
// two holders (possible after a stale-lock takeover race) cannot corrupt the cache.
//
// It is a file created with O_EXCL, which is atomic on local file systems and on
// NFSv3 and later. A holder refreshes the file's content every StaleAfter/4.
// Waiters never compare timestamps (clocks differ between nodes): they remember
// what they last saw and their own local time, and call the lock stale when the
// content has not changed for StaleAfter.

// LockOptions tune lock behaviour.
type LockOptions struct {
	// StaleAfter is how long a lock whose content has not changed is respected.
	StaleAfter time.Duration
	// PollInterval is how often a waiter looks at the lock.
	PollInterval time.Duration
	// Owner is recorded in the lock file for debugging, normally the pod name.
	Owner string
}

func (o LockOptions) withDefaults() LockOptions {
	if o.StaleAfter <= 0 {
		o.StaleAfter = 60 * time.Second
	}
	if o.PollInterval <= 0 {
		o.PollInterval = time.Second
	}
	if o.Owner == "" {
		o.Owner = "unknown"
	}
	return o
}

// ErrAborted is returned by Acquire when the abort callback reports the lock is no
// longer needed.
var ErrAborted = errors.New("waiting for the lock is no longer needed")

type lockFile struct {
	Token string `json:"token"`
	Owner string `json:"owner"`
	Seq   int64  `json:"seq"`
}

// Lock is a held cache lock.
type Lock struct {
	path  string
	token string
	owner string

	stop    chan struct{}
	wg      sync.WaitGroup
	lost    atomic.Bool
	release sync.Once
}

// Acquire waits for the lock at path. abort, if non-nil, is called each time the
// lock is found held; when it returns true Acquire gives up with ErrAborted. The
// directory containing path must exist.
func Acquire(ctx context.Context, path string, o LockOptions, abort func() bool) (*Lock, error) {
	o = o.withDefaults()
	token := newToken()

	var lastSeen lockFile
	var seenAt time.Time
	haveSeen := false

	for {
		created, err := tryCreateLock(path, lockFile{Token: token, Owner: o.Owner})
		if err != nil {
			return nil, err
		}
		if created {
			l := &Lock{path: path, token: token, owner: o.Owner, stop: make(chan struct{})}
			l.startHeartbeat(o)
			return l, nil
		}

		if abort != nil && abort() {
			return nil, ErrAborted
		}

		cur, err := readLock(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue // released between our attempt and our read: try again now
		case err != nil:
			// Unreadable or half-written: treat as unknown and keep waiting.
		default:
			if !haveSeen || cur != lastSeen {
				lastSeen, seenAt, haveSeen = cur, time.Now(), true
			} else if time.Since(seenAt) >= o.StaleAfter {
				if takeover(path, cur) == nil {
					haveSeen = false
					continue
				}
			}
		}

		if err := sleepCtx(ctx, o.PollInterval); err != nil {
			return nil, err
		}
	}
}

func tryCreateLock(path string, lf lockFile) (bool, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, fmt.Errorf("create lock: %w", err)
	}
	data, _ := json.Marshal(lf)
	_, werr := f.Write(data)
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		_ = os.Remove(path)
		return false, fmt.Errorf("write lock: %w", err)
	}
	return true, nil
}

func readLock(path string) (lockFile, error) {
	var lf lockFile
	data, err := os.ReadFile(path)
	if err != nil {
		return lf, err
	}
	if err := json.Unmarshal(data, &lf); err != nil {
		return lf, err
	}
	if lf.Token == "" {
		return lf, errors.New("lock file has no token")
	}
	return lf, nil
}

// takeover removes a stale lock by renaming it away, which only one contender can
// win. A losing contender sees ENOENT and simply retries.
func takeover(path string, cur lockFile) error {
	dst := path + ".stale." + cur.Token
	if err := os.Rename(path, dst); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	_ = os.Remove(dst)
	return nil
}

func (l *Lock) startHeartbeat(o LockOptions) {
	interval := o.StaleAfter / 4
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		t := time.NewTicker(interval)
		defer t.Stop()
		var seq int64
		for {
			select {
			case <-l.stop:
				return
			case <-t.C:
				cur, err := readLock(l.path)
				if errors.Is(err, fs.ErrNotExist) || (err == nil && cur.Token != l.token) {
					l.lost.Store(true) // someone took the lock from us; stop touching it
					return
				}
				if err != nil {
					continue
				}
				seq++
				data, _ := json.Marshal(lockFile{Token: l.token, Owner: l.owner, Seq: seq})
				_ = writeFileAtomic(l.path, data, 0o644)
			}
		}
	}()
}

// Lost reports whether another process took the lock while it was held.
func (l *Lock) Lost() bool { return l.lost.Load() }

// Release stops the heartbeat and removes the lock if it is still ours.
func (l *Lock) Release() {
	l.release.Do(func() {
		close(l.stop)
		l.wg.Wait()
		if cur, err := readLock(l.path); err == nil && cur.Token == l.token {
			_ = os.Remove(l.path)
		}
	})
}

func newToken() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("t%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
