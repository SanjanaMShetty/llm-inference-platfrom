package modelcache

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testTotal = 1_000_003 // three files: 333335, 333334, 333334 bytes
	testFiles = 3
)

func testOpts(root, owner string) Options {
	return Options{
		Root:        root,
		Slug:        "test-model",
		Verify:      VerifySize,
		Lock:        LockOptions{StaleAfter: 2 * time.Second, PollInterval: 10 * time.Millisecond, Owner: owner},
		BufferSize:  64 << 10,
		MaxAttempts: 3,
		RetryDelay:  5 * time.Millisecond,
	}
}

func modelDir(root string) string   { return filepath.Join(root, "test-model") }
func stateDir(root string) string   { return filepath.Join(root, ".state", "test-model") }
func markerPath(root string) string { return filepath.Join(stateDir(root), "ready.json") }

func ensure(t *testing.T, src Source, o Options) Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := Ensure(ctx, src, o)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	return res
}

func manifestOf(t *testing.T, s Source) *Manifest {
	t.Helper()
	m, err := s.Manifest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func fileSize(t *testing.T, m *Manifest, path string) int64 {
	t.Helper()
	for _, f := range m.Files {
		if f.Path == path {
			return f.Size
		}
	}
	t.Fatalf("%s is not in the manifest", path)
	return 0
}

// stubSource wraps a source so tests can break parts of it.
type stubSource struct {
	Source
	manifest func(ctx context.Context) (*Manifest, error)
	open     func(ctx context.Context, f File) (io.ReadCloser, error)
}

func (s stubSource) Manifest(ctx context.Context) (*Manifest, error) {
	if s.manifest != nil {
		return s.manifest(ctx)
	}
	return s.Source.Manifest(ctx)
}

func (s stubSource) Open(ctx context.Context, f File) (io.ReadCloser, error) {
	if s.open != nil {
		return s.open(ctx, f)
	}
	return s.Source.Open(ctx, f)
}

func TestColdThenWarm(t *testing.T) {
	root := t.TempDir()
	src := mustSynthetic(t, "m", testTotal, testFiles, 0)

	cold := ensure(t, src, testOpts(root, "pod-a"))
	if cold.Outcome != OutcomeDownloaded || cold.BytesDownloaded != testTotal || cold.FilesDownloaded != testFiles || cold.TotalBytes != testTotal {
		t.Fatalf("cold start = %+v", cold)
	}
	if cold.DownloadTime <= 0 {
		t.Error("DownloadTime should be recorded on a cold start")
	}
	if _, err := os.Stat(markerPath(root)); err != nil {
		t.Fatalf("no ready marker after population: %v", err)
	}
	m := manifestOf(t, src)
	for _, f := range m.Files {
		info, err := os.Stat(filepath.Join(modelDir(root), f.Path))
		if err != nil || info.Size() != f.Size {
			t.Errorf("%s: %v (size %v)", f.Path, err, info)
		}
	}
	// No leftovers: temporary files are gone and the lock is released.
	entries, _ := os.ReadDir(modelDir(root))
	for _, e := range entries {
		if strings.Contains(e.Name(), ".part.") {
			t.Errorf("leftover temporary file %s", e.Name())
		}
	}
	if _, err := os.Stat(filepath.Join(stateDir(root), "lock")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("lock file still present: %v", err)
	}

	warm := ensure(t, src, testOpts(root, "pod-b"))
	if warm.Outcome != OutcomeWarm || warm.BytesDownloaded != 0 || warm.FilesDownloaded != 0 {
		t.Fatalf("warm start = %+v", warm)
	}
	if warm.BytesVerified != 0 {
		t.Errorf("size verification must not read file contents, but hashed %d bytes", warm.BytesVerified)
	}
}

func TestWarmStartNeedsNoNetwork(t *testing.T) {
	root := t.TempDir()
	src := mustSynthetic(t, "m", testTotal, testFiles, 0)
	ensure(t, src, testOpts(root, "pod-a"))

	offline := stubSource{
		Source:   src,
		manifest: func(context.Context) (*Manifest, error) { return nil, errors.New("origin is down") },
		open:     func(context.Context, File) (io.ReadCloser, error) { return nil, errors.New("origin is down") },
	}
	res := ensure(t, offline, testOpts(root, "pod-b"))
	if res.Outcome != OutcomeWarm {
		t.Fatalf("outcome = %s, want warm even though the origin is unreachable", res.Outcome)
	}
}

func TestChecksumModeRehashesEverything(t *testing.T) {
	root := t.TempDir()
	src := mustSynthetic(t, "m", testTotal, testFiles, 0)
	ensure(t, src, testOpts(root, "pod-a"))

	o := testOpts(root, "pod-b")
	o.Verify = VerifyChecksum
	res := ensure(t, src, o)
	if res.Outcome != OutcomeWarm || res.BytesVerified != testTotal || res.BytesDownloaded != 0 {
		t.Fatalf("checksum warm start = %+v, want warm with every byte hashed and none downloaded", res)
	}
}

func TestTruncationIsRepairedInSizeMode(t *testing.T) {
	root := t.TempDir()
	src := mustSynthetic(t, "m", testTotal, testFiles, 0)
	ensure(t, src, testOpts(root, "pod-a"))
	m := manifestOf(t, src)

	damaged, err := Corrupt(testOpts(root, "x"), "truncate")
	if err != nil {
		t.Fatal(err)
	}
	res := ensure(t, src, testOpts(root, "pod-b"))
	if res.Outcome != OutcomeRepaired {
		t.Fatalf("outcome = %s, want repaired", res.Outcome)
	}
	if res.FilesDownloaded != 1 || res.BytesDownloaded != fileSize(t, m, damaged) {
		t.Errorf("repair fetched %d files / %d bytes, want only the damaged file (%d bytes)", res.FilesDownloaded, res.BytesDownloaded, fileSize(t, m, damaged))
	}
	if _, err := VerifyMarker(context.Background(), withMode(testOpts(root, "x"), VerifyChecksum)); err != nil {
		t.Errorf("the cache is not intact after repair: %v", err)
	}
}

func withMode(o Options, m VerifyMode) Options { o.Verify = m; return o }

func TestFlippedByteNeedsChecksumMode(t *testing.T) {
	root := t.TempDir()
	src := mustSynthetic(t, "m", testTotal, testFiles, 0)
	ensure(t, src, testOpts(root, "pod-a"))
	m := manifestOf(t, src)

	damaged, err := Corrupt(testOpts(root, "x"), "flip")
	if err != nil {
		t.Fatal(err)
	}

	// Documented limitation: a flipped byte keeps the size, so size mode passes it.
	if res := ensure(t, src, testOpts(root, "pod-b")); res.Outcome != OutcomeWarm {
		t.Fatalf("size mode outcome = %s, want warm (it cannot see flipped bytes)", res.Outcome)
	}

	res := ensure(t, src, withMode(testOpts(root, "pod-c"), VerifyChecksum))
	if res.Outcome != OutcomeRepaired {
		t.Fatalf("checksum mode outcome = %s, want repaired", res.Outcome)
	}
	if res.BytesDownloaded != fileSize(t, m, damaged) || res.FilesDownloaded != 1 {
		t.Errorf("repair fetched %d files / %d bytes, want one file of %d bytes", res.FilesDownloaded, res.BytesDownloaded, fileSize(t, m, damaged))
	}
	if _, err := VerifyMarker(context.Background(), withMode(testOpts(root, "x"), VerifyChecksum)); err != nil {
		t.Errorf("the cache is not intact after repair: %v", err)
	}
}

func TestMissingFileIsRepaired(t *testing.T) {
	root := t.TempDir()
	src := mustSynthetic(t, "m", testTotal, testFiles, 0)
	ensure(t, src, testOpts(root, "pod-a"))
	m := manifestOf(t, src)

	victim := m.Files[1]
	if err := os.Remove(filepath.Join(modelDir(root), victim.Path)); err != nil {
		t.Fatal(err)
	}
	res := ensure(t, src, testOpts(root, "pod-b"))
	if res.Outcome != OutcomeRepaired || res.FilesDownloaded != 1 || res.BytesDownloaded != victim.Size {
		t.Fatalf("repair = %+v", res)
	}
	if res.BytesVerified != testTotal-victim.Size {
		t.Errorf("verified %d bytes, want the %d bytes of the intact files", res.BytesVerified, testTotal-victim.Size)
	}
}

func TestChangedSourceRepopulates(t *testing.T) {
	root := t.TempDir()
	a := mustSynthetic(t, "weights-a", testTotal, testFiles, 0)
	b := mustSynthetic(t, "weights-b", testTotal, testFiles, 0)
	ensure(t, a, testOpts(root, "pod-a"))

	res := ensure(t, b, testOpts(root, "pod-a"))
	if res.Outcome != OutcomeRepaired || res.BytesDownloaded != testTotal {
		t.Fatalf("switching sources = %+v, want every file replaced", res)
	}
	if again := ensure(t, b, testOpts(root, "pod-a")); again.Outcome != OutcomeWarm {
		t.Errorf("outcome after the switch = %s, want warm", again.Outcome)
	}
	if _, err := VerifyMarker(context.Background(), withMode(testOpts(root, "x"), VerifyChecksum)); err != nil {
		t.Errorf("cache does not match the new source: %v", err)
	}
}

func TestConcurrentReplicasDownloadOnce(t *testing.T) {
	root := t.TempDir()
	// 1 MiB at 4 MiB/s keeps the holder busy for about 250 ms, so the others contend.
	src := mustSynthetic(t, "m", 1<<20, 2, 4<<20)

	const replicas = 6
	results := make([]Result, replicas)
	errs := make([]error, replicas)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < replicas; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			results[i], errs[i] = Ensure(ctx, src, testOpts(root, "pod-"+string(rune('a'+i))))
		}(i)
	}
	close(start)
	wg.Wait()

	downloaded, other := 0, 0
	var bytes int64
	for i, res := range results {
		if errs[i] != nil {
			t.Fatalf("replica %d: %v", i, errs[i])
		}
		bytes += res.BytesDownloaded
		switch res.Outcome {
		case OutcomeDownloaded:
			downloaded++
		case OutcomeWaited, OutcomeWarm:
			other++
			if res.BytesDownloaded != 0 {
				t.Errorf("replica %d (%s) downloaded %d bytes", i, res.Outcome, res.BytesDownloaded)
			}
		default:
			t.Errorf("replica %d: unexpected outcome %s", i, res.Outcome)
		}
	}
	if downloaded != 1 || other != replicas-1 {
		t.Fatalf("%d replicas downloaded and %d did not; want exactly one downloader", downloaded, other)
	}
	if bytes != 1<<20 {
		t.Fatalf("%d bytes were downloaded in total, want exactly one copy (%d)", bytes, 1<<20)
	}
}

func TestStaleLockFromACrashedReplicaIsTakenOver(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(stateDir(root), 0o755); err != nil {
		t.Fatal(err)
	}
	crashed, _ := json.Marshal(lockFile{Token: "deadbeef", Owner: "crashed-pod", Seq: 9})
	if err := os.WriteFile(filepath.Join(stateDir(root), "lock"), crashed, 0o644); err != nil {
		t.Fatal(err)
	}

	o := testOpts(root, "pod-a")
	o.Lock.StaleAfter = 300 * time.Millisecond
	start := time.Now()
	res := ensure(t, mustSynthetic(t, "m", 4096, 1, 0), o)
	if res.Outcome != OutcomeDownloaded {
		t.Fatalf("outcome = %s", res.Outcome)
	}
	if time.Since(start) < 250*time.Millisecond {
		t.Error("the stale lock was taken over before it could be called stale")
	}
	if res.LockWait < 250*time.Millisecond {
		t.Errorf("LockWait = %s, should reflect the wait for the stale lock", res.LockWait)
	}
}

func TestBadChecksumFromTheOriginIsRejected(t *testing.T) {
	root := t.TempDir()
	good := mustSynthetic(t, "m", testTotal, testFiles, 0)
	lying := stubSource{Source: good, manifest: func(ctx context.Context) (*Manifest, error) {
		m, err := good.Manifest(ctx)
		if err != nil {
			return nil, err
		}
		bad := &Manifest{Files: append([]File(nil), m.Files...)}
		bad.Files[0].SHA256 = strings.Repeat("0", 64)
		return bad, nil
	}}

	o := testOpts(root, "pod-a")
	o.MaxAttempts = 2
	_, err := Ensure(context.Background(), lying, o)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("got %v, want a checksum mismatch error", err)
	}
	if _, statErr := os.Stat(markerPath(root)); !errors.Is(statErr, os.ErrNotExist) {
		t.Error("a ready marker must never be written after a failed download")
	}
	entries, _ := os.ReadDir(modelDir(root))
	if len(entries) != 0 {
		t.Errorf("the model directory should hold nothing, but has %d entries", len(entries))
	}
	if _, statErr := os.Stat(filepath.Join(stateDir(root), "lock")); !errors.Is(statErr, os.ErrNotExist) {
		t.Error("the lock must be released after a failure")
	}
}

func TestTransientFailuresAreRetried(t *testing.T) {
	root := t.TempDir()
	good := mustSynthetic(t, "m", testTotal, testFiles, 0)
	var mu sync.Mutex
	opens := 0
	flaky := stubSource{Source: good, open: func(ctx context.Context, f File) (io.ReadCloser, error) {
		mu.Lock()
		opens++
		n := opens
		mu.Unlock()
		if n <= 2 {
			return nil, errors.New("connection reset")
		}
		return good.Open(ctx, f)
	}}
	res := ensure(t, flaky, testOpts(root, "pod-a"))
	if res.Outcome != OutcomeDownloaded || res.BytesDownloaded != testTotal {
		t.Fatalf("result = %+v", res)
	}
	if opens != testFiles+2 {
		t.Errorf("Open was called %d times, want %d (two failures plus one success per file)", opens, testFiles+2)
	}
}

func TestPermanentFailureReportsTheError(t *testing.T) {
	root := t.TempDir()
	good := mustSynthetic(t, "m", testTotal, testFiles, 0)
	down := stubSource{Source: good, open: func(context.Context, File) (io.ReadCloser, error) { return nil, errors.New("connection refused") }}
	o := testOpts(root, "pod-a")
	o.MaxAttempts = 2
	_, err := Ensure(context.Background(), down, o)
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("got %v", err)
	}
}

func TestLeftoverPartFilesAreCleanedUp(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(modelDir(root), "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	leftovers := []string{
		filepath.Join(modelDir(root), "model-00001-of-00003.safetensors.part.abc123"),
		filepath.Join(modelDir(root), "sub", "x.part.def456"),
	}
	for _, p := range leftovers {
		if err := os.WriteFile(p, []byte("half a file"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ensure(t, mustSynthetic(t, "m", testTotal, testFiles, 0), testOpts(root, "pod-a"))
	for _, p := range leftovers {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was not cleaned up", p)
		}
	}
}

func TestCancellationLeavesNoMarkerAndReleasesTheLock(t *testing.T) {
	root := t.TempDir()
	slow := mustSynthetic(t, "m", 4<<20, 1, 1<<20) // would take 4 s
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := Ensure(ctx, slow, testOpts(root, "pod-a"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want a deadline error", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Error("cancellation was not honoured promptly")
	}
	if _, err := os.Stat(markerPath(root)); !errors.Is(err, os.ErrNotExist) {
		t.Error("no ready marker may exist after an interrupted download")
	}
	if _, err := os.Stat(filepath.Join(stateDir(root), "lock")); !errors.Is(err, os.ErrNotExist) {
		t.Error("the lock must be released when the context ends")
	}
	entries, _ := os.ReadDir(modelDir(root))
	for _, e := range entries {
		if strings.Contains(e.Name(), ".part.") {
			t.Errorf("leftover temporary file %s", e.Name())
		}
	}
}

func TestVerifyMarkerAndCorruptHelpers(t *testing.T) {
	root := t.TempDir()
	if _, err := VerifyMarker(context.Background(), testOpts(root, "x")); err == nil {
		t.Error("verifying an empty cache must fail")
	}
	if _, err := Corrupt(testOpts(root, "x"), "flip"); err == nil {
		t.Error("corrupting an empty cache must fail")
	}

	ensure(t, mustSynthetic(t, "m", testTotal, testFiles, 0), testOpts(root, "pod-a"))
	if _, err := VerifyMarker(context.Background(), withMode(testOpts(root, "x"), VerifyChecksum)); err != nil {
		t.Fatalf("a fresh cache must verify: %v", err)
	}

	if _, err := Corrupt(testOpts(root, "x"), "flip"); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyMarker(context.Background(), testOpts(root, "x")); err != nil {
		t.Errorf("size verification must still pass after a flip: %v", err)
	}
	if _, err := VerifyMarker(context.Background(), withMode(testOpts(root, "x"), VerifyChecksum)); err == nil {
		t.Error("checksum verification must fail after a flip")
	}

	if _, err := Corrupt(testOpts(root, "x"), "truncate"); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyMarker(context.Background(), testOpts(root, "x")); err == nil {
		t.Error("size verification must fail after truncation")
	}
	if _, err := Corrupt(testOpts(root, "x"), "melt"); err == nil {
		t.Error("an unknown corruption mode must be rejected")
	}
}

func TestInvalidSlugAndRoot(t *testing.T) {
	src := mustSynthetic(t, "m", 100, 1, 0)
	for _, slug := range []string{"", "../escape", ".state", "a/b", "-leading-dash", strings.Repeat("a", 201)} {
		o := testOpts(t.TempDir(), "x")
		o.Slug = slug
		if _, err := Ensure(context.Background(), src, o); err == nil || !strings.Contains(err.Error(), "invalid model slug") {
			t.Errorf("slug %q: got %v, want an invalid slug error", slug, err)
		}
	}
	o := testOpts("", "x")
	if _, err := Ensure(context.Background(), src, o); err == nil {
		t.Error("an empty root must be rejected")
	}
}

func TestParseVerifyMode(t *testing.T) {
	for in, want := range map[string]VerifyMode{"size": VerifySize, "SIZE": VerifySize, "Checksum": VerifyChecksum, "checksum": VerifyChecksum} {
		got, err := ParseVerifyMode(in)
		if err != nil || got != want {
			t.Errorf("ParseVerifyMode(%q) = %v, %v", in, got, err)
		}
	}
	if _, err := ParseVerifyMode("md5"); err == nil {
		t.Error("expected an error for an unknown mode")
	}
}
