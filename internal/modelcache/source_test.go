package modelcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func mustSynthetic(t *testing.T, seed string, total int64, files int, rate int64) *Synthetic {
	t.Helper()
	s, err := NewSynthetic(SyntheticOptions{Seed: seed, TotalBytes: total, Files: files, RateBytesPerSec: rate})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func readAll(t *testing.T, rc io.ReadCloser) []byte {
	t.Helper()
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestNewSyntheticValidation(t *testing.T) {
	bad := []SyntheticOptions{
		{Seed: "", TotalBytes: 10, Files: 1},
		{Seed: "s", TotalBytes: 0, Files: 1},
		{Seed: "s", TotalBytes: 10, Files: 0},
		{Seed: "s", TotalBytes: 2, Files: 3},
		{Seed: "s", TotalBytes: 10, Files: 1, RateBytesPerSec: -1},
	}
	for i, o := range bad {
		if _, err := NewSynthetic(o); err == nil {
			t.Errorf("case %d: expected an error", i)
		}
	}
}

func TestSyntheticManifestMatchesItsData(t *testing.T) {
	s := mustSynthetic(t, "seed", 1_000_003, 3, 0)
	m, err := s.Manifest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(m.Files) != 3 || m.TotalBytes() != 1_000_003 {
		t.Fatalf("manifest = %+v", m)
	}
	// Sizes are split as evenly as possible, the remainder going to the first files.
	if m.Files[0].Size != 333_335 || m.Files[1].Size != 333_334 || m.Files[2].Size != 333_334 {
		t.Errorf("sizes = %d %d %d", m.Files[0].Size, m.Files[1].Size, m.Files[2].Size)
	}
	for _, f := range m.Files {
		rc, err := s.Open(context.Background(), f)
		if err != nil {
			t.Fatal(err)
		}
		data := readAll(t, rc)
		sum := sha256.Sum256(data)
		if int64(len(data)) != f.Size || hex.EncodeToString(sum[:]) != f.SHA256 {
			t.Errorf("%s: streamed data does not match the manifest", f.Path)
		}
	}
	if again, _ := s.Manifest(context.Background()); again != m {
		t.Error("the manifest should be computed once and cached")
	}
}

func TestSyntheticContentDoesNotDependOnReadSize(t *testing.T) {
	hashWithChunk := func(chunk int) string {
		g := newGenReader("seed", 0, 100_001)
		h := sha256.New()
		buf := make([]byte, chunk)
		for {
			n, err := g.Read(buf)
			_, _ = h.Write(buf[:n])
			if err == io.EOF {
				break
			}
		}
		return hex.EncodeToString(h.Sum(nil))
	}
	want := hashWithChunk(4096)
	for _, chunk := range []int{1, 3, 7, 8, 9, 1000, 65536} {
		if got := hashWithChunk(chunk); got != want {
			t.Errorf("content differs when read in %d-byte chunks", chunk)
		}
	}
}

func TestSyntheticSeedsDiffer(t *testing.T) {
	a, _ := mustSynthetic(t, "a", 1000, 1, 0).Manifest(context.Background())
	b, _ := mustSynthetic(t, "b", 1000, 1, 0).Manifest(context.Background())
	if a.Files[0].SHA256 == b.Files[0].SHA256 {
		t.Error("different seeds must give different content")
	}
}

func TestSyntheticFingerprintIgnoresRate(t *testing.T) {
	slow := mustSynthetic(t, "s", 1000, 2, 10)
	fast := mustSynthetic(t, "s", 1000, 2, 0)
	if slow.Fingerprint() != fast.Fingerprint() {
		t.Error("throttling does not change content, so it must not change the fingerprint")
	}
	if slow.Fingerprint() == mustSynthetic(t, "s", 1001, 2, 0).Fingerprint() {
		t.Error("a different size must change the fingerprint")
	}
}

func TestSyntheticThrottlesDownloads(t *testing.T) {
	// 256 KiB at 1 MiB/s should take about 250 ms.
	s := mustSynthetic(t, "s", 256*1024, 1, 1<<20)
	m, err := s.Manifest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rc, err := s.Open(context.Background(), m.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	data := readAll(t, rc)
	elapsed := time.Since(start)
	if len(data) != 256*1024 {
		t.Fatalf("read %d bytes", len(data))
	}
	if elapsed < 200*time.Millisecond {
		t.Errorf("download took %s, want at least ~250ms for a throttled source", elapsed)
	}
}

func TestSyntheticThrottleStopsOnCancel(t *testing.T) {
	s := mustSynthetic(t, "s", 10<<20, 1, 1<<20) // would take 10s
	m, _ := s.Manifest(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	rc, err := s.Open(ctx, m.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	start := time.Now()
	_, err = io.Copy(io.Discard, rc)
	if err == nil {
		t.Fatal("expected the read to fail once the context ended")
	}
	if time.Since(start) > 2*time.Second {
		t.Error("cancellation was not honoured promptly")
	}
}

func TestSyntheticOpenUnknownFile(t *testing.T) {
	s := mustSynthetic(t, "s", 100, 1, 0)
	if _, err := s.Open(context.Background(), File{Path: "nope"}); err == nil {
		t.Error("expected an error for an unknown file")
	}
}

// ---- HTTP -------------------------------------------------------------------

func newManifestServer(t *testing.T, files map[string][]byte, mutate func(*Manifest)) *httptest.Server {
	t.Helper()
	m := &Manifest{}
	for name, data := range files {
		sum := sha256.Sum256(data)
		m.Files = append(m.Files, File{Path: name, Size: int64(len(data)), SHA256: strings.ToUpper(hex.EncodeToString(sum[:])), URL: "files/" + name})
	}
	if mutate != nil {
		mutate(m)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/manifest.json", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(m)
	})
	mux.HandleFunc("/files/", func(w http.ResponseWriter, r *http.Request) {
		data, ok := files[strings.TrimPrefix(r.URL.Path, "/files/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestHTTPSourceResolvesRelativeURLsAndNormalizesDigests(t *testing.T) {
	srv := newManifestServer(t, map[string][]byte{"config.json": []byte(`{"a":1}`), "w/weights.bin": []byte("0123456789")}, nil)
	src := &HTTP{ManifestURL: srv.URL + "/manifest.json"}
	m, err := src.Manifest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Files) != 2 {
		t.Fatalf("files = %+v", m.Files)
	}
	for _, f := range m.Files {
		if !strings.HasPrefix(f.URL, srv.URL+"/files/") {
			t.Errorf("url %q was not resolved against the manifest URL", f.URL)
		}
		if f.SHA256 != strings.ToLower(f.SHA256) {
			t.Errorf("digest %q was not lowercased", f.SHA256)
		}
		rc, err := src.Open(context.Background(), f)
		if err != nil {
			t.Fatal(err)
		}
		if got := readAll(t, rc); int64(len(got)) != f.Size {
			t.Errorf("%s: downloaded %d bytes, want %d", f.Path, len(got), f.Size)
		}
	}
	if src.Fingerprint() != "http:"+srv.URL+"/manifest.json" {
		t.Errorf("fingerprint = %q", src.Fingerprint())
	}
}

func TestHTTPSourceErrors(t *testing.T) {
	srv := newManifestServer(t, map[string][]byte{"a.bin": []byte("x")}, nil)

	if _, err := (&HTTP{ManifestURL: srv.URL + "/missing.json"}).Manifest(context.Background()); err == nil {
		t.Error("expected an error for a 404 manifest")
	}
	if _, err := (&HTTP{ManifestURL: "http://127.0.0.1:1/manifest.json"}).Manifest(context.Background()); err == nil {
		t.Error("expected an error when the origin is unreachable")
	}
	src := &HTTP{ManifestURL: srv.URL + "/manifest.json"}
	if _, err := src.Open(context.Background(), File{Path: "x", URL: srv.URL + "/files/nope"}); err == nil {
		t.Error("expected an error for a 404 file")
	}

	bad := newManifestServer(t, map[string][]byte{"a.bin": []byte("x")}, func(m *Manifest) { m.Files[0].Path = "../escape" })
	if _, err := (&HTTP{ManifestURL: bad.URL + "/manifest.json"}).Manifest(context.Background()); err == nil || !strings.Contains(err.Error(), "invalid manifest") {
		t.Errorf("a manifest with an escaping path must be rejected, got %v", err)
	}

	noURL := newManifestServer(t, map[string][]byte{"a.bin": []byte("x")}, func(m *Manifest) { m.Files[0].URL = "" })
	if _, err := (&HTTP{ManifestURL: noURL.URL + "/manifest.json"}).Manifest(context.Background()); err == nil || !strings.Contains(err.Error(), "no url") {
		t.Errorf("a file without a url must be rejected, got %v", err)
	}
}
