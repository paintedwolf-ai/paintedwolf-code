package gitcmd

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestWildmatchMatchesUTF8AndSpecialCharsLikeGit(t *testing.T) {
	cases := []struct {
		pattern, name string
		want          bool
	}{
		{"café.txt", "café.txt", true},
		{"caf?.txt", "café.txt", false},
		{"caf??.txt", "café.txt", true},
		{"*.txt", "dir/café.txt", true},
		{"a*b", "a\nb", true},
		{"a?b", "a\nb", true},
		{"[a-c].txt", "b.txt", true},
		{"[!a-c].txt", "d.txt", true},
		{"[!a-c].txt", "b.txt", false},
		{"[]a].txt", "].txt", true},
	}
	for _, tc := range cases {
		if got := wildmatch(tc.pattern, tc.name); got != tc.want {
			t.Errorf("wildmatch(%q, %q) = %v, want %v", tc.pattern, tc.name, got, tc.want)
		}
	}

	// Verify differential parity against bundled Git for --exclude café.txt.
	h := newApplyHarness(t)
	testutil.FailErr(t, "write café.txt", os.WriteFile(filepath.Join(h.root, "café.txt"), []byte("old\n"), 0o644))
	patch := "diff --git a/caf\xc3\xa9.txt b/caf\xc3\xa9.txt\n--- a/caf\xc3\xa9.txt\n+++ b/caf\xc3\xa9.txt\n@@ -1 +1 @@\n-old\n+new\n"
	h.stdin = patch
	r := h.exec("git", "apply", "--exclude", "café.txt")
	h.stdin = ""
	if r.err != nil || r.result.Status != 0 {
		t.Fatalf("git apply --exclude café.txt failed: status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
	}
	if got := h.read("café.txt"); got != "old\n" {
		t.Fatalf("excluded café.txt was modified: got %q, want %q", got, "old\n")
	}

	// Compare with bundled Git directly on the same exclude pattern.
	gitDir := t.TempDir()
	_, code, err := gitexec.Run(t.Context(), gitDir, []string{"init"}, gitexec.Opts{})
	testutil.FailErr(t, "git init", err)
	if code != 0 {
		t.Fatalf("git init code=%d", code)
	}
	testutil.FailErr(t, "write git café.txt", os.WriteFile(filepath.Join(gitDir, "café.txt"), []byte("old\n"), 0o644))
	out, code, err := gitexec.Run(t.Context(), gitDir, []string{"apply", "--exclude=café.txt"}, gitexec.Opts{Input: []byte(patch)})
	testutil.FailErr(t, "bundled git apply", err)
	if code != 0 {
		t.Fatalf("bundled git apply code=%d out=%s", code, out)
	}
	raw, err := os.ReadFile(filepath.Join(gitDir, "café.txt"))
	testutil.FailErr(t, "read git café.txt", err)
	if string(raw) != "old\n" {
		t.Fatalf("bundled git modified excluded file: %q", string(raw))
	}
}

func TestApplyWhitespaceFixFixesSpaceBeforeTabInIndent(t *testing.T) {
	h := newApplyHarness(t)
	testutil.FailErr(t, "seed ws.txt", os.WriteFile(filepath.Join(h.root, "ws.txt"), []byte("top\n"), 0o644))
	patch := "diff --git a/ws.txt b/ws.txt\n--- a/ws.txt\n+++ b/ws.txt\n@@ -1 +1,4 @@\n top\n+   \tindented\n+        \ttwo-tabs\n+\t  \t   mixed\n"
	h.stdin = patch
	r := h.exec("git", "apply", "--whitespace=fix")
	h.stdin = ""
	if r.err != nil || r.result.Status != 0 {
		t.Fatalf("git apply --whitespace=fix failed: status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
	}
	want := "top\n\tindented\n\t\ttwo-tabs\n\t\t   mixed\n"
	if got := h.read("ws.txt"); got != want {
		t.Fatalf("ws.txt = %q, want %q", got, want)
	}
}

func TestApplyIndexRefusesClobberingConcurrentlyStagedEntry(t *testing.T) {
	h := newApplyHarness(t)
	testutil.FailErr(t, "seed c.txt", os.WriteFile(filepath.Join(h.root, "c.txt"), []byte("base\n"), 0o644))
	cmd := exec.CommandContext(t.Context(), "git", "add", "c.txt")
	cmd.Dir = h.root
	testutil.FailErr(t, "git add c.txt", cmd.Run())

	patch := "diff --git a/c.txt b/c.txt\n--- a/c.txt\n+++ b/c.txt\n@@ -1 +1 @@\n-base\n+patched\n"
	raced := false
	h.tc.Files.FileChangeReview = func(ctx context.Context, _ []tools.FileChange) error {
		if !raced {
			raced = true
			// Concurrently stage a new blob for c.txt in the index between capture and stage.
			out, code, err := gitexec.Run(ctx, h.root, []string{"hash-object", "-w", "--stdin"}, gitexec.Opts{Input: []byte("concurrently staged\n")})
			if err != nil || code != 0 {
				return err
			}
			oid := strings.TrimSpace(string(out))
			_, code, err = gitexec.Run(ctx, h.root, []string{"update-index", "--cacheinfo", "100644," + oid + ",c.txt"}, gitexec.Opts{})
			if err != nil || code != 0 {
				return err
			}
		}
		return nil
	}
	h.stdin = patch
	r := h.exec("git", "apply", "--index")
	h.stdin = ""
	if r.err == nil && r.result.Status == 0 {
		t.Fatalf("git apply --index silently overwrote concurrently staged index entry")
	}
	// Verify the concurrently staged index entry was NOT lost.
	out, code, err := gitexec.Run(t.Context(), h.root, []string{"show", ":c.txt"}, gitexec.Opts{})
	testutil.FailErr(t, "git show :c.txt", err)
	if code != 0 || string(out) != "concurrently staged\n" {
		t.Fatalf("concurrently staged index entry lost: code=%d content=%q", code, string(out))
	}
}
