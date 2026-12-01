package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func lines(t *testing.T, out string) []map[string]any {
	t.Helper()
	var res []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if l == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("log line is not JSON: %q (%v)", l, err)
		}
		res = append(res, m)
	}
	return res
}

func lastWithMsg(t *testing.T, out, msg string) map[string]any {
	t.Helper()
	all := lines(t, out)
	for i := len(all) - 1; i >= 0; i-- {
		if all[i]["msg"] == msg {
			return all[i]
		}
	}
	t.Fatalf("no log line with msg %q in:\n%s", msg, out)
	return nil
}

func runCmd(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestFetchVerifyCorruptRepairCycle(t *testing.T) {
	root := t.TempDir()
	fetch := func(verify string) (int, map[string]any) {
		code, out, errOut := runCmd(t, "fetch",
			"--root="+root, "--model-slug=demo", "--verify="+verify,
			"--synthetic-size-bytes=300000", "--synthetic-files=3", "--synthetic-seed=demo",
			"--lock-poll=10ms", "--timeout=30s", "--owner=test")
		if code != 0 {
			t.Logf("stderr: %s", errOut)
			return code, nil
		}
		return code, lastWithMsg(t, out, "preload complete")
	}

	code, done := fetch("size")
	if code != 0 || done["outcome"] != "downloaded" || done["bytesDownloaded"] != float64(300000) {
		t.Fatalf("cold fetch: code=%d log=%v", code, done)
	}

	code, done = fetch("size")
	if code != 0 || done["outcome"] != "warm" || done["bytesDownloaded"] != float64(0) {
		t.Fatalf("warm fetch: code=%d log=%v", code, done)
	}

	if code, _, _ := runCmd(t, "verify", "--root="+root, "--model-slug=demo"); code != 0 {
		t.Fatalf("verify of a good cache exited %d", code)
	}

	if code, _, _ := runCmd(t, "corrupt", "--root="+root, "--model-slug=demo", "--mode=flip"); code != 0 {
		t.Fatalf("corrupt exited %d", code)
	}
	if code, _, _ := runCmd(t, "verify", "--root="+root, "--model-slug=demo", "--verify=checksum"); code != 1 {
		t.Fatalf("verify of a corrupted cache exited %d, want 1", code)
	}
	if code, _, _ := runCmd(t, "verify", "--root="+root, "--model-slug=demo", "--verify=size"); code != 0 {
		t.Fatalf("a flipped byte keeps the size, so size verification must pass; exited %d", code)
	}

	code, done = fetch("checksum")
	if code != 0 || done["outcome"] != "repaired" {
		t.Fatalf("checksum fetch after corruption: code=%d log=%v", code, done)
	}
	if b, _ := done["bytesDownloaded"].(float64); b != 100000 {
		t.Errorf("repair downloaded %v bytes, want only the one damaged file (100000)", done["bytesDownloaded"])
	}
	if code, _, _ := runCmd(t, "verify", "--root="+root, "--model-slug=demo", "--verify=checksum"); code != 0 {
		t.Fatalf("verify after repair exited %d", code)
	}
}

func TestUsageErrors(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want int
	}{
		{"no command", nil, 2},
		{"unknown command", []string{"explode"}, 2},
		{"fetch without a source", []string{"fetch", "--model-slug=x"}, 2},
		{"fetch with two sources", []string{"fetch", "--model-slug=x", "--manifest-url=http://x/y", "--synthetic-size-bytes=10"}, 2},
		{"fetch with a bad verify mode", []string{"fetch", "--model-slug=x", "--synthetic-size-bytes=10", "--verify=maybe"}, 2},
		{"fetch with more files than bytes", []string{"fetch", "--model-slug=x", "--synthetic-size-bytes=2", "--synthetic-files=4", "--synthetic-seed=s"}, 2},
		{"help", []string{"help"}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if code, _, _ := runCmd(t, tc.args...); code != tc.want {
				t.Errorf("exit code = %d, want %d", code, tc.want)
			}
		})
	}
}

func TestFetchFailsOnBadSlug(t *testing.T) {
	code, out, _ := runCmd(t, "fetch", "--root="+t.TempDir(), "--model-slug=../escape",
		"--synthetic-size-bytes=100", "--synthetic-files=1", "--synthetic-seed=s", "--timeout=5s")
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if got := lastWithMsg(t, out, "preload failed"); !strings.Contains(got["error"].(string), "invalid model slug") {
		t.Errorf("error = %v", got["error"])
	}
}
