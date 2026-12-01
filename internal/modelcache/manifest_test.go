package modelcache

import (
	"strings"
	"testing"
)

const goodSHA = "0000000000000000000000000000000000000000000000000000000000000000"

func TestManifestValidate(t *testing.T) {
	file := func(p string) File { return File{Path: p, Size: 1, SHA256: goodSHA} }
	cases := []struct {
		name    string
		m       *Manifest
		wantErr string
	}{
		{"valid", &Manifest{Files: []File{file("a.bin"), file("sub/b.bin")}}, ""},
		{"nil", nil, "no files"},
		{"empty", &Manifest{}, "no files"},
		{"empty path", &Manifest{Files: []File{file("")}}, "empty path"},
		{"absolute path", &Manifest{Files: []File{file("/etc/passwd")}}, "absolute"},
		{"parent escape", &Manifest{Files: []File{file("../x")}}, "escapes"},
		{"nested parent escape", &Manifest{Files: []File{file("a/../../x")}}, "escapes"},
		{"dot segment", &Manifest{Files: []File{file("./a")}}, "not clean"},
		{"double slash", &Manifest{Files: []File{file("a//b")}}, "not clean"},
		{"trailing slash", &Manifest{Files: []File{file("a/")}}, "not clean"},
		{"backslash", &Manifest{Files: []File{file(`a\b`)}}, "backslash"},
		{"duplicate", &Manifest{Files: []File{file("a"), file("a")}}, "duplicate"},
		{"negative size", &Manifest{Files: []File{{Path: "a", Size: -1, SHA256: goodSHA}}}, "negative"},
		{"short digest", &Manifest{Files: []File{{Path: "a", Size: 1, SHA256: "abc"}}}, "malformed"},
		{"uppercase digest", &Manifest{Files: []File{{Path: "a", Size: 1, SHA256: strings.ToUpper("a" + goodSHA[1:])}}}, "malformed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.m.Validate()
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.wantErr != "" && err == nil:
				t.Fatalf("expected an error containing %q", tc.wantErr)
			case tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr):
				t.Fatalf("error %q does not contain %q", err, tc.wantErr)
			}
		})
	}
}

func TestManifestDigestIgnoresOrderAndURLs(t *testing.T) {
	a := &Manifest{Files: []File{
		{Path: "a", Size: 1, SHA256: goodSHA, URL: "http://one/a"},
		{Path: "b", Size: 2, SHA256: goodSHA, URL: "http://one/b"},
	}}
	b := &Manifest{Files: []File{
		{Path: "b", Size: 2, SHA256: goodSHA, URL: "http://two/b"},
		{Path: "a", Size: 1, SHA256: goodSHA},
	}}
	if a.Digest() != b.Digest() {
		t.Error("digest must not depend on file order or URLs")
	}
	c := &Manifest{Files: []File{{Path: "a", Size: 1, SHA256: goodSHA}, {Path: "b", Size: 3, SHA256: goodSHA}}}
	if a.Digest() == c.Digest() {
		t.Error("digest must change when a size changes")
	}
}

func TestManifestTotalBytes(t *testing.T) {
	m := &Manifest{Files: []File{{Size: 10}, {Size: 32}}}
	if got := m.TotalBytes(); got != 42 {
		t.Errorf("TotalBytes = %d, want 42", got)
	}
}
