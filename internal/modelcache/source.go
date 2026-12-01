package modelcache

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Source is where weights come from.
type Source interface {
	// Fingerprint identifies the source's configuration cheaply, with no network
	// access. A cache populated from one fingerprint is warm only for that fingerprint,
	// which is what lets a warm start work while the origin is unreachable.
	Fingerprint() string
	// Manifest returns the expected files. It may be expensive or need the network.
	Manifest(ctx context.Context) (*Manifest, error)
	// Open streams one file's content.
	Open(ctx context.Context, f File) (io.ReadCloser, error)
	// Describe is a human-readable description for logs.
	Describe() string
}

// ---- synthetic source -------------------------------------------------------

// SyntheticOptions configure a deterministic, optionally throttled fake origin.
type SyntheticOptions struct {
	// Seed makes the content deterministic. Different seeds give different bytes.
	Seed string
	// TotalBytes is the combined size of all files.
	TotalBytes int64
	// Files is how many files the bytes are split across.
	Files int
	// RateBytesPerSec throttles each download. 0 means unthrottled.
	RateBytesPerSec int64
}

// Synthetic generates model-like data without a network, so cache behaviour
// (population, verification, corruption repair, locking) can be tested and
// measured anywhere. Its manifest checksums come from running the generator once.
type Synthetic struct {
	opts  SyntheticOptions
	sizes []int64

	once     sync.Once
	manifest *Manifest
	err      error
}

// NewSynthetic validates the options and returns a Synthetic source.
func NewSynthetic(o SyntheticOptions) (*Synthetic, error) {
	switch {
	case o.Seed == "":
		return nil, errors.New("synthetic source needs a seed")
	case o.TotalBytes <= 0:
		return nil, errors.New("synthetic source needs a positive total size")
	case o.Files <= 0:
		return nil, errors.New("synthetic source needs at least one file")
	case int64(o.Files) > o.TotalBytes:
		return nil, errors.New("synthetic source cannot have more files than bytes")
	case o.RateBytesPerSec < 0:
		return nil, errors.New("synthetic rate must not be negative")
	}
	sizes := make([]int64, o.Files)
	base, extra := o.TotalBytes/int64(o.Files), o.TotalBytes%int64(o.Files)
	for i := range sizes {
		sizes[i] = base
		if int64(i) < extra {
			sizes[i]++
		}
	}
	return &Synthetic{opts: o, sizes: sizes}, nil
}

func syntheticName(i, n int) string {
	return fmt.Sprintf("model-%05d-of-%05d.safetensors", i+1, n)
}

// Fingerprint excludes the rate: throttling does not change the content.
func (s *Synthetic) Fingerprint() string {
	return fmt.Sprintf("synthetic:seed=%s;bytes=%d;files=%d", s.opts.Seed, s.opts.TotalBytes, s.opts.Files)
}

// Describe summarizes the source for logs.
func (s *Synthetic) Describe() string {
	return fmt.Sprintf("synthetic source (%d bytes in %d files, rate %d B/s)", s.opts.TotalBytes, s.opts.Files, s.opts.RateBytesPerSec)
}

// Manifest computes checksums by running the generator once; the result is cached.
func (s *Synthetic) Manifest(ctx context.Context) (*Manifest, error) {
	s.once.Do(func() {
		m := &Manifest{}
		buf := make([]byte, 1<<20)
		for i, size := range s.sizes {
			h := sha256.New()
			if _, err := copyBuffer(ctx, h, newGenReader(s.opts.Seed, i, size), buf); err != nil {
				s.err = err
				return
			}
			m.Files = append(m.Files, File{
				Path:   syntheticName(i, len(s.sizes)),
				Size:   size,
				SHA256: hex.EncodeToString(h.Sum(nil)),
			})
		}
		s.manifest = m
	})
	if s.err != nil {
		return nil, s.err
	}
	return s.manifest, nil
}

// Open streams a file's deterministic content, throttled if a rate is set.
func (s *Synthetic) Open(ctx context.Context, f File) (io.ReadCloser, error) {
	for i, size := range s.sizes {
		if syntheticName(i, len(s.sizes)) == f.Path {
			var r io.Reader = newGenReader(s.opts.Seed, i, size)
			if s.opts.RateBytesPerSec > 0 {
				r = &rateReader{ctx: ctx, r: r, rate: s.opts.RateBytesPerSec, start: time.Now()}
			}
			return io.NopCloser(r), nil
		}
	}
	return nil, fmt.Errorf("synthetic source has no file %q", f.Path)
}

// genReader yields a deterministic byte stream that does not depend on how the
// caller chunks its reads.
type genReader struct {
	r    *rand.Rand
	left int64
	buf  [8]byte
	off  int // bytes of buf already consumed; 8 means empty
}

func newGenReader(seed string, index int, size int64) *genReader {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s/%d", seed, index)))
	return &genReader{
		r:    rand.New(rand.NewPCG(binary.LittleEndian.Uint64(sum[0:8]), binary.LittleEndian.Uint64(sum[8:16]))),
		left: size,
		off:  8,
	}
}

func (g *genReader) Read(p []byte) (int, error) {
	if g.left <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > g.left {
		p = p[:g.left]
	}
	n := 0
	for n < len(p) {
		if g.off == 8 {
			for len(p)-n >= 8 {
				binary.LittleEndian.PutUint64(p[n:], g.r.Uint64())
				n += 8
			}
			if n == len(p) {
				break
			}
			binary.LittleEndian.PutUint64(g.buf[:], g.r.Uint64())
			g.off = 0
		}
		c := copy(p[n:], g.buf[g.off:])
		g.off += c
		n += c
	}
	g.left -= int64(n)
	return n, nil
}

// rateReader paces reads so the average throughput stays at rate bytes/second.
type rateReader struct {
	ctx   context.Context
	r     io.Reader
	rate  int64
	start time.Time
	n     int64
}

func (r *rateReader) Read(p []byte) (int, error) {
	if len(p) > 256*1024 {
		p = p[:256*1024] // small chunks keep the pacing smooth
	}
	n, err := r.r.Read(p)
	if n > 0 {
		r.n += int64(n)
		due := r.start.Add(time.Duration(float64(r.n) / float64(r.rate) * float64(time.Second)))
		if d := time.Until(due); d > 0 {
			t := time.NewTimer(d)
			select {
			case <-t.C:
			case <-r.ctx.Done():
				t.Stop()
				return n, r.ctx.Err()
			}
		}
	}
	return n, err
}

// ---- HTTP source ------------------------------------------------------------

// HTTP downloads files listed in a JSON manifest served over HTTP(S).
//
// The manifest is {"files":[{"path","size","sha256","url"}]}. Relative URLs are
// resolved against the manifest URL.
type HTTP struct {
	ManifestURL string
	Client      *http.Client
}

func (h *HTTP) client() *http.Client {
	if h.Client != nil {
		return h.Client
	}
	// No client-wide Timeout: it would abort large downloads. The context carries
	// the deadline instead.
	return &http.Client{}
}

// Fingerprint is the manifest URL: version your URLs to publish new weights.
func (h *HTTP) Fingerprint() string { return "http:" + h.ManifestURL }

// Describe summarizes the source for logs.
func (h *HTTP) Describe() string { return "manifest at " + h.ManifestURL }

// Manifest fetches and validates the manifest.
func (h *HTTP) Manifest(ctx context.Context) (*Manifest, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.ManifestURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := h.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch manifest: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch manifest: unexpected status %s", resp.Status)
	}
	var m Manifest
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&m); err != nil {
		return nil, fmt.Errorf("decode manifest: %w", err)
	}
	base, err := url.Parse(h.ManifestURL)
	if err != nil {
		return nil, err
	}
	for i := range m.Files {
		m.Files[i].SHA256 = strings.ToLower(m.Files[i].SHA256)
		if m.Files[i].URL == "" {
			return nil, fmt.Errorf("manifest file %q has no url", m.Files[i].Path)
		}
		u, err := url.Parse(m.Files[i].URL)
		if err != nil {
			return nil, fmt.Errorf("manifest file %q has a bad url: %w", m.Files[i].Path, err)
		}
		m.Files[i].URL = base.ResolveReference(u).String()
	}
	if err := m.Validate(); err != nil {
		return nil, fmt.Errorf("invalid manifest: %w", err)
	}
	return &m, nil
}

// Open starts the download of one file.
func (h *HTTP) Open(ctx context.Context, f File) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.URL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := h.client().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("download %s: unexpected status %s", f.Path, resp.Status)
	}
	return resp.Body, nil
}
