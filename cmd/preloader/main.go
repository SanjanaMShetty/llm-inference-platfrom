// Command preloader fills a model cache volume before a model server starts. It is
// meant to run as an init container: it exits 0 only when the cache is complete
// and verified.
//
//	preloader fetch   ...   make the cache complete (the init container)
//	preloader verify  ...   check an existing cache against its ready marker
//	preloader corrupt ...   damage a cached file, to test repair (testing aid)
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"llm-platform/internal/modelcache"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func usage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "usage: preloader <fetch|verify|corrupt> [flags]")
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	switch args[0] {
	case "fetch":
		return cmdFetch(args[1:], stdout, stderr)
	case "verify":
		return cmdVerify(args[1:], stdout, stderr)
	case "corrupt":
		return cmdCorrupt(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		usage(stdout)
		return 0
	}
	_, _ = fmt.Fprintf(stderr, "unknown command %q\n", args[0])
	usage(stderr)
	return 2
}

func defaultOwner() string {
	if v := os.Getenv("POD_NAME"); v != "" {
		return v
	}
	if h, err := os.Hostname(); err == nil {
		return h
	}
	return "unknown"
}

func cmdFetch(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("fetch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", "/models", "cache volume mount point")
	slug := fs.String("model-slug", "", "model directory name under the root")
	verify := fs.String("verify", "size", "how to check an existing cache: size or checksum")
	timeout := fs.Duration("timeout", 30*time.Minute, "give up after this long, including waiting for the lock")
	lockStale := fs.Duration("lock-stale", 60*time.Second, "treat a lock that has not changed for this long as abandoned")
	lockPoll := fs.Duration("lock-poll", time.Second, "how often to look at a held lock")
	owner := fs.String("owner", defaultOwner(), "name recorded in the lock (default: $POD_NAME or the hostname)")
	manifestURL := fs.String("manifest-url", "", "HTTP(S) URL of a JSON manifest")
	synSize := fs.Int64("synthetic-size-bytes", 0, "use a synthetic source of this total size")
	synRate := fs.Int64("synthetic-rate-bytes-per-sec", 0, "throttle the synthetic source (0 = unthrottled)")
	synFiles := fs.Int("synthetic-files", 4, "number of files in the synthetic source")
	synSeed := fs.String("synthetic-seed", "", "seed for the synthetic content")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	if (*manifestURL != "") == (*synSize > 0) {
		_, _ = fmt.Fprintln(stderr, "set exactly one of --manifest-url and --synthetic-size-bytes")
		return 2
	}
	mode, err := modelcache.ParseVerifyMode(*verify)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}

	logger := slog.New(slog.NewJSONHandler(stdout, nil))

	var src modelcache.Source
	if *manifestURL != "" {
		src = &modelcache.HTTP{ManifestURL: *manifestURL}
	} else {
		syn, err := modelcache.NewSynthetic(modelcache.SyntheticOptions{
			Seed: *synSeed, TotalBytes: *synSize, Files: *synFiles, RateBytesPerSec: *synRate,
		})
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 2
		}
		src = syn
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	opts := modelcache.Options{
		Root:   *root,
		Slug:   *slug,
		Verify: mode,
		Lock:   modelcache.LockOptions{StaleAfter: *lockStale, PollInterval: *lockPoll, Owner: *owner},
		Logger: logger,
	}
	logger.Info("preload starting", "source", src.Describe(), "slug", *slug, "verify", string(mode), "owner", *owner)

	res, err := modelcache.Ensure(ctx, src, opts)
	if err != nil {
		logger.Error("preload failed", "error", err.Error(), "bytesDownloaded", res.BytesDownloaded)
		writeTerminationMessage(err)
		return 1
	}
	logger.Info("preload complete",
		"outcome", string(res.Outcome),
		"filesDownloaded", res.FilesDownloaded,
		"bytesDownloaded", res.BytesDownloaded,
		"bytesVerified", res.BytesVerified,
		"totalBytes", res.TotalBytes,
		"durationMs", res.Duration.Milliseconds(),
		"lockWaitMs", res.LockWait.Milliseconds(),
		"manifestMs", res.ManifestTime.Milliseconds(),
		"downloadMs", res.DownloadTime.Milliseconds(),
		"verify", string(mode))
	return 0
}

func cmdVerify(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", "/models", "cache volume mount point")
	slug := fs.String("model-slug", "", "model directory name under the root")
	verify := fs.String("verify", "checksum", "size or checksum")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	mode, err := modelcache.ParseVerifyMode(*verify)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	logger := slog.New(slog.NewJSONHandler(stdout, nil))
	res, err := modelcache.VerifyMarker(context.Background(), modelcache.Options{Root: *root, Slug: *slug, Verify: mode})
	if err != nil {
		logger.Error("verify failed", "error", err.Error())
		return 1
	}
	logger.Info("verify ok", "bytesVerified", res.BytesVerified, "totalBytes", res.TotalBytes, "verify", string(mode))
	return 0
}

func cmdCorrupt(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("corrupt", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", "/models", "cache volume mount point")
	slug := fs.String("model-slug", "", "model directory name under the root")
	mode := fs.String("mode", "flip", "flip (invert one byte) or truncate (drop the last byte)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	logger := slog.New(slog.NewJSONHandler(stdout, nil))
	path, err := modelcache.Corrupt(modelcache.Options{Root: *root, Slug: *slug}, *mode)
	if err != nil {
		logger.Error("corrupt failed", "error", err.Error())
		return 1
	}
	logger.Info("corrupted", "file", path, "mode", *mode)
	return 0
}

// writeTerminationMessage puts the failure reason where Kubernetes surfaces it in
// the pod status. Errors are ignored: outside a pod there is no such file.
func writeTerminationMessage(err error) {
	msg := err.Error()
	if errors.Is(err, context.DeadlineExceeded) {
		msg = "timed out: " + msg
	}
	if len(msg) > 2048 {
		msg = msg[:2048]
	}
	_ = os.WriteFile("/dev/termination-log", []byte(msg), 0o644)
}
