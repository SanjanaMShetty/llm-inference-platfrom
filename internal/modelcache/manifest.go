// Package modelcache downloads model weights into a cache directory once, verifies
// them, and lets many replicas share the result safely.
package modelcache

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
)

// File describes one file of a model.
type File struct {
	// Path is relative to the model directory, slash separated.
	Path string `json:"path"`
	// Size is the exact size in bytes.
	Size int64 `json:"size"`
	// SHA256 is the lowercase hex digest of the file content.
	SHA256 string `json:"sha256"`
	// URL is where an HTTP source fetches the file from. Unused otherwise.
	URL string `json:"url,omitempty"`
}

// Manifest lists every file of a model with its expected size and checksum.
type Manifest struct {
	Files []File `json:"files"`
}

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Validate rejects manifests that are empty, contain unsafe paths, duplicates,
// negative sizes or malformed digests.
func (m *Manifest) Validate() error {
	if m == nil || len(m.Files) == 0 {
		return errors.New("manifest has no files")
	}
	seen := make(map[string]bool, len(m.Files))
	for i, f := range m.Files {
		if err := validateRelPath(f.Path); err != nil {
			return fmt.Errorf("file %d: %w", i, err)
		}
		if seen[f.Path] {
			return fmt.Errorf("duplicate path %q", f.Path)
		}
		seen[f.Path] = true
		if f.Size < 0 {
			return fmt.Errorf("file %q has a negative size", f.Path)
		}
		if !sha256Pattern.MatchString(f.SHA256) {
			return fmt.Errorf("file %q has a malformed sha256 %q", f.Path, f.SHA256)
		}
	}
	return nil
}

// validateRelPath makes sure a manifest path cannot escape the model directory.
func validateRelPath(p string) error {
	switch {
	case p == "":
		return errors.New("empty path")
	case strings.ContainsRune(p, '\\'):
		return fmt.Errorf("path %q contains a backslash", p)
	case strings.HasPrefix(p, "/"):
		return fmt.Errorf("path %q is absolute", p)
	case strings.ContainsRune(p, 0):
		return fmt.Errorf("path %q contains a NUL byte", p)
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return fmt.Errorf("path %q escapes the model directory", p)
		}
	}
	if path.Clean(p) != p {
		return fmt.Errorf("path %q is not clean (no '.', duplicate slashes or trailing slash)", p)
	}
	return nil
}

// TotalBytes is the sum of all file sizes.
func (m *Manifest) TotalBytes() int64 {
	var n int64
	for _, f := range m.Files {
		n += f.Size
	}
	return n
}

// Digest identifies the manifest's content independent of file order and URLs.
func (m *Manifest) Digest() string {
	files := append([]File(nil), m.Files...)
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	h := sha256.New()
	for _, f := range files {
		_, _ = fmt.Fprintf(h, "%s\x00%d\x00%s\n", f.Path, f.Size, f.SHA256)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}
