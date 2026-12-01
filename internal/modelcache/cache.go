package modelcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Layout under Root (the cache volume's mount point):
//
//	<Root>/<Slug>/...                 the model files, exactly what a server loads
//	<Root>/.state/<Slug>/ready.json   written last, once every file is verified
//	<Root>/.state/<Slug>/lock         the cross-replica lock
//
// The state lives outside the model directory so the server sees a clean tree.
const (
	stateDirName  = ".state"
	markerName    = "ready.json"
	lockName      = "lock"
	markerVersion = 1
)

// VerifyMode is how thoroughly an existing cache is checked on every start.
type VerifyMode string

const (
	// VerifySize checks that every file exists with the expected size. It is fast
	// and catches truncation and missing files, but not flipped bytes.
	VerifySize VerifyMode = "size"
	// VerifyChecksum re-hashes every file. It catches any corruption but reads the
	// whole model on every start.
	VerifyChecksum VerifyMode = "checksum"
)

// ParseVerifyMode parses "size" or "checksum" (any case).
func ParseVerifyMode(s string) (VerifyMode, error) {
	switch VerifyMode(strings.ToLower(s)) {
	case VerifySize:
		return VerifySize, nil
	case VerifyChecksum:
		return VerifyChecksum, nil
	}
	return "", fmt.Errorf("unknown verify mode %q (want size or checksum)", s)
}

// Outcome says what Ensure had to do.
type Outcome string

const (
	// OutcomeWarm: the cache was already complete; nothing was downloaded.
	OutcomeWarm Outcome = "warm"
	// OutcomeDownloaded: the cache was empty and this process filled it.
	OutcomeDownloaded Outcome = "downloaded"
	// OutcomeRepaired: the cache had data but part of it was bad or stale, and this
	// process fixed it.
	OutcomeRepaired Outcome = "repaired"
	// OutcomeWaited: another process filled or repaired the cache while this one waited.
	OutcomeWaited Outcome = "waited"
)

// Options configure Ensure, VerifyMarker and Corrupt.
type Options struct {
	// Root is the cache volume mount point, for example /models.
	Root string
	// Slug names the model directory under Root.
	Slug string
	// Verify is the check applied to an existing cache. Default VerifySize.
	Verify VerifyMode
	// Lock tunes the cross-replica lock.
	Lock LockOptions
	// Logger receives progress messages. Nil discards them.
	Logger *slog.Logger
	// BufferSize is the copy buffer size. Default 1 MiB.
	BufferSize int
	// MaxAttempts is how many times one file's download is tried. Default 3.
	MaxAttempts int
	// RetryDelay is the base delay between attempts. Default 1s.
	RetryDelay time.Duration
}

func (o Options) withDefaults() Options {
	if o.Verify == "" {
		o.Verify = VerifySize
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if o.BufferSize <= 0 {
		o.BufferSize = 1 << 20
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = 3
	}
	if o.RetryDelay <= 0 {
		o.RetryDelay = time.Second
	}
	o.Lock = o.Lock.withDefaults()
	return o
}

// Result reports what happened. Durations are in milliseconds in JSON so a log
// line is directly usable in a measurement script.
type Result struct {
	Outcome         Outcome       `json:"outcome"`
	FilesDownloaded int           `json:"filesDownloaded"`
	BytesDownloaded int64         `json:"bytesDownloaded"`
	BytesVerified   int64         `json:"bytesVerified"`
	TotalBytes      int64         `json:"totalBytes"`
	Duration        time.Duration `json:"-"`
	LockWait        time.Duration `json:"-"`
	ManifestTime    time.Duration `json:"-"`
	DownloadTime    time.Duration `json:"-"`
}

type layout struct {
	modelDir, stateDir, marker, lock string
}

var slugPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,199}$`)

func (o Options) layout() (layout, error) {
	if o.Root == "" {
		return layout{}, errors.New("cache root is required")
	}
	if !slugPattern.MatchString(o.Slug) {
		return layout{}, fmt.Errorf("invalid model slug %q", o.Slug)
	}
	state := filepath.Join(o.Root, stateDirName, o.Slug)
	return layout{
		modelDir: filepath.Join(o.Root, o.Slug),
		stateDir: state,
		marker:   filepath.Join(state, markerName),
		lock:     filepath.Join(state, lockName),
	}, nil
}

type markerFile struct {
	Version        int       `json:"version"`
	Fingerprint    string    `json:"fingerprint"`
	ManifestDigest string    `json:"manifestDigest"`
	Nonce          string    `json:"nonce"`
	CompletedAt    time.Time `json:"completedAt"`
	Owner          string    `json:"owner"`
	TotalBytes     int64     `json:"totalBytes"`
	Files          []File    `json:"files"`
}

func readMarker(path string) (markerFile, bool) {
	var m markerFile
	data, err := os.ReadFile(path)
	if err != nil {
		return m, false
	}
	if err := json.Unmarshal(data, &m); err != nil || m.Version != markerVersion || m.Nonce == "" {
		return markerFile{}, false
	}
	return m, true
}

// Ensure makes the cache complete and verified, downloading only what is needed.
//
// A warm cache is recognized from the ready marker alone, with no manifest fetch
// and no network, so a replica can start while the origin is down. Otherwise one
// process at a time populates the cache under the lock; the others wait and then
// find it ready.
func Ensure(ctx context.Context, src Source, o Options) (Result, error) {
	o = o.withDefaults()
	l, err := o.layout()
	if err != nil {
		return Result{}, err
	}
	if err := os.MkdirAll(l.modelDir, 0o755); err != nil {
		return Result{}, fmt.Errorf("create model dir: %w", err)
	}
	if err := os.MkdirAll(l.stateDir, 0o755); err != nil {
		return Result{}, fmt.Errorf("create state dir: %w", err)
	}

	start := time.Now()
	fp := src.Fingerprint()
	var staleNonce string
	waited := false
	var lockWait time.Duration

	for {
		if m, ok := readMarker(l.marker); ok && m.Fingerprint == fp {
			verified, verr := verifyFiles(ctx, l.modelDir, m.Files, o.Verify, o.BufferSize)
			if verr == nil {
				outcome := OutcomeWarm
				if waited {
					outcome = OutcomeWaited
				}
				return Result{
					Outcome: outcome, BytesVerified: verified, TotalBytes: m.TotalBytes,
					Duration: time.Since(start), LockWait: lockWait,
				}, nil
			}
			if ctx.Err() != nil {
				return Result{}, ctx.Err()
			}
			o.Logger.Warn("cache failed verification", "error", verr.Error(), "mode", string(o.Verify))
			staleNonce = m.Nonce
		}

		waitStart := time.Now()
		lock, err := Acquire(ctx, l.lock, o.Lock, func() bool {
			cur, ok := readMarker(l.marker)
			return ok && cur.Fingerprint == fp && cur.Nonce != staleNonce
		})
		lockWait += time.Since(waitStart)
		if errors.Is(err, ErrAborted) {
			waited = true
			continue
		}
		if err != nil {
			return Result{}, fmt.Errorf("acquire cache lock: %w", err)
		}

		res, err := populate(ctx, src, o, l, lock, fp, staleNonce)
		res.LockWait = lockWait
		res.Duration = time.Since(start)
		if err != nil {
			return res, err
		}
		if waited && res.Outcome == OutcomeWarm {
			res.Outcome = OutcomeWaited
		}
		return res, nil
	}
}

// populate runs while holding the lock. It always releases it.
func populate(ctx context.Context, src Source, o Options, l layout, lock *Lock, fp, staleNonce string) (Result, error) {
	defer lock.Release()

	// Double-checked locking: another process may have finished while we waited.
	if m, ok := readMarker(l.marker); ok && m.Fingerprint == fp && m.Nonce != staleNonce {
		if verified, err := verifyFiles(ctx, l.modelDir, m.Files, o.Verify, o.BufferSize); err == nil {
			return Result{Outcome: OutcomeWaited, BytesVerified: verified, TotalBytes: m.TotalBytes}, nil
		}
	}

	manifestStart := time.Now()
	manifest, err := src.Manifest(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("load manifest from %s: %w", src.Describe(), err)
	}
	res := Result{TotalBytes: manifest.TotalBytes(), ManifestTime: time.Since(manifestStart)}

	_, hadMarker := readMarker(l.marker)
	hadData := hadMarker
	// No marker until every file is verified again: a crash mid-way must never
	// leave a cache that looks complete.
	if err := os.Remove(l.marker); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return res, fmt.Errorf("remove ready marker: %w", err)
	}
	removePartFiles(l.modelDir)

	buf := make([]byte, o.BufferSize)
	for _, f := range manifest.Files {
		dst := filepath.Join(l.modelDir, filepath.FromSlash(f.Path))
		if info, err := os.Stat(dst); err == nil && info.Mode().IsRegular() {
			hadData = true
			if info.Size() == f.Size {
				ok, err := fileMatches(ctx, dst, f.SHA256, buf)
				if ctx.Err() != nil {
					return res, ctx.Err()
				}
				if err == nil && ok {
					res.BytesVerified += f.Size
					continue
				}
			}
			o.Logger.Warn("replacing a bad cached file", "path", f.Path)
		}

		dlStart := time.Now()
		n, err := downloadFile(ctx, src, f, dst, o)
		res.DownloadTime += time.Since(dlStart)
		res.BytesDownloaded += n
		if err != nil {
			return res, err
		}
		res.FilesDownloaded++
		o.Logger.Info("file cached", "path", f.Path, "bytes", f.Size)
	}

	files := make([]File, len(manifest.Files))
	for i, f := range manifest.Files {
		f.URL = ""
		files[i] = f
	}
	data, err := json.Marshal(markerFile{
		Version:        markerVersion,
		Fingerprint:    fp,
		ManifestDigest: manifest.Digest(),
		Nonce:          newToken(),
		CompletedAt:    time.Now().UTC(),
		Owner:          o.Lock.Owner,
		TotalBytes:     res.TotalBytes,
		Files:          files,
	})
	if err != nil {
		return res, err
	}
	if err := writeFileAtomic(l.marker, data, 0o644); err != nil {
		return res, fmt.Errorf("write ready marker: %w", err)
	}

	res.Outcome = OutcomeDownloaded
	if hadData {
		res.Outcome = OutcomeRepaired
	}
	return res, nil
}

// downloadFile fetches one file with retries and returns the bytes read from the
// origin across all attempts.
func downloadFile(ctx context.Context, src Source, f File, dst string, o Options) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return 0, err
	}
	var total int64
	var lastErr error
	for attempt := 1; attempt <= o.MaxAttempts; attempt++ {
		n, err := downloadOnce(ctx, src, f, dst, o.BufferSize)
		total += n
		if err == nil {
			return total, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		o.Logger.Warn("download attempt failed", "path", f.Path, "attempt", attempt, "error", err.Error())
		if attempt < o.MaxAttempts {
			if err := sleepCtx(ctx, time.Duration(attempt)*o.RetryDelay); err != nil {
				return total, err
			}
		}
	}
	return total, fmt.Errorf("download %s: %w", f.Path, lastErr)
}

// downloadOnce writes to a unique temporary file, checks size and checksum, syncs,
// and only then renames into place, so the final path never holds partial data.
func downloadOnce(ctx context.Context, src Source, f File, dst string, bufSize int) (int64, error) {
	rc, err := src.Open(ctx, f)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rc.Close() }()

	part := dst + ".part." + newToken()
	out, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return 0, err
	}
	fail := func(n int64, err error) (int64, error) {
		_ = out.Close()
		_ = os.Remove(part)
		return n, err
	}

	h := sha256.New()
	n, err := copyBuffer(ctx, io.MultiWriter(out, h), rc, make([]byte, bufSize))
	if err != nil {
		return fail(n, err)
	}
	if n != f.Size {
		return fail(n, fmt.Errorf("size mismatch: received %d bytes, the manifest says %d", n, f.Size))
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != f.SHA256 {
		return fail(n, fmt.Errorf("checksum mismatch: got %s, want %s", got, f.SHA256))
	}
	if err := out.Sync(); err != nil {
		return fail(n, err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(part)
		return n, err
	}
	if err := os.Rename(part, dst); err != nil {
		_ = os.Remove(part)
		return n, err
	}
	return n, nil
}

// verifyFiles checks files against sizes and, in checksum mode, digests. It returns
// the number of bytes it hashed.
func verifyFiles(ctx context.Context, dir string, files []File, mode VerifyMode, bufSize int) (int64, error) {
	buf := make([]byte, bufSize)
	var hashed int64
	for _, f := range files {
		p := filepath.Join(dir, filepath.FromSlash(f.Path))
		info, err := os.Stat(p)
		if err != nil {
			return hashed, fmt.Errorf("%s: %w", f.Path, err)
		}
		if !info.Mode().IsRegular() {
			return hashed, fmt.Errorf("%s: not a regular file", f.Path)
		}
		if info.Size() != f.Size {
			return hashed, fmt.Errorf("%s: size is %d, expected %d", f.Path, info.Size(), f.Size)
		}
		if mode != VerifyChecksum {
			continue
		}
		ok, err := fileMatches(ctx, p, f.SHA256, buf)
		if err != nil {
			return hashed, fmt.Errorf("%s: %w", f.Path, err)
		}
		hashed += f.Size
		if !ok {
			return hashed, fmt.Errorf("%s: checksum mismatch", f.Path)
		}
	}
	return hashed, nil
}

func fileMatches(ctx context.Context, path, wantSHA string, buf []byte) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := copyBuffer(ctx, h, f, buf); err != nil {
		return false, err
	}
	return hex.EncodeToString(h.Sum(nil)) == wantSHA, nil
}

// VerifyMarker checks an existing cache against its ready marker, without a source.
func VerifyMarker(ctx context.Context, o Options) (Result, error) {
	o = o.withDefaults()
	l, err := o.layout()
	if err != nil {
		return Result{}, err
	}
	start := time.Now()
	m, ok := readMarker(l.marker)
	if !ok {
		return Result{}, errors.New("no valid ready marker: the cache has not been populated")
	}
	verified, err := verifyFiles(ctx, l.modelDir, m.Files, o.Verify, o.BufferSize)
	res := Result{Outcome: OutcomeWarm, BytesVerified: verified, TotalBytes: m.TotalBytes, Duration: time.Since(start)}
	return res, err
}

// Corrupt damages the largest cached file, for testing repair. how is "flip"
// (invert one byte in the middle, keeping the size) or "truncate" (drop the last
// byte). It returns the path it damaged relative to the model directory.
func Corrupt(o Options, how string) (string, error) {
	o = o.withDefaults()
	l, err := o.layout()
	if err != nil {
		return "", err
	}
	m, ok := readMarker(l.marker)
	if !ok {
		return "", errors.New("no valid ready marker: nothing to corrupt")
	}
	files := append([]File(nil), m.Files...)
	sort.Slice(files, func(i, j int) bool {
		if files[i].Size != files[j].Size {
			return files[i].Size > files[j].Size
		}
		return files[i].Path < files[j].Path
	})
	target := files[0]
	if target.Size < 1 {
		return "", errors.New("every cached file is empty")
	}
	p := filepath.Join(l.modelDir, filepath.FromSlash(target.Path))

	switch how {
	case "truncate":
		if err := os.Truncate(p, target.Size-1); err != nil {
			return "", err
		}
	case "flip":
		f, err := os.OpenFile(p, os.O_RDWR, 0)
		if err != nil {
			return "", err
		}
		defer func() { _ = f.Close() }()
		off := target.Size / 2
		b := make([]byte, 1)
		if _, err := f.ReadAt(b, off); err != nil {
			return "", err
		}
		b[0] ^= 0xFF
		if _, err := f.WriteAt(b, off); err != nil {
			return "", err
		}
		if err := f.Sync(); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("unknown corruption %q (want flip or truncate)", how)
	}
	return target.Path, nil
}

// removePartFiles deletes leftovers of interrupted downloads.
func removePartFiles(dir string) {
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.Contains(d.Name(), ".part.") {
			_ = os.Remove(p)
		}
		return nil
	})
}

// writeFileAtomic writes data to a temporary file in the same directory, syncs it,
// and renames it over path, so readers never see a partial file.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp." + newToken()
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		_ = d.Sync() // best effort: persist the rename
		_ = d.Close()
	}
	return nil
}

// copyBuffer copies src to dst, stopping early if ctx ends.
func copyBuffer(ctx context.Context, dst io.Writer, src io.Reader, buf []byte) (int64, error) {
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		nr, rerr := src.Read(buf)
		if nr > 0 {
			nw, werr := dst.Write(buf[:nr])
			total += int64(nw)
			if werr != nil {
				return total, werr
			}
			if nw != nr {
				return total, io.ErrShortWrite
			}
		}
		if rerr == io.EOF {
			return total, nil
		}
		if rerr != nil {
			return total, rerr
		}
	}
}
