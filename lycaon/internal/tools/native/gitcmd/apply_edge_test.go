package gitcmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWildmatchMatchesUTF8AndSpecialCharsLikeGit(t *testing.T) {
	cases := []struct {
		name, pattern, path string
	}{
		{"utf8_exact", "café.txt", "café.txt"},
		{"utf8_single_q", "caf?.txt", "café.txt"},
		{"utf8_double_q", "caf??.txt", "café.txt"},
		{"star_slash", "*.txt", "dir/café.txt"},
		{"newline_star", "a*b", "a\nb"},
		{"newline_q", "a?b", "a\nb"},
		{"range_hit", "[a-c].txt", "b.txt"},
		{"bang_neg_hit", "[!a-c].txt", "d.txt"},
		{"bang_neg_miss", "[!a-c].txt", "b.txt"},
		{"caret_neg_hit", "[^a].txt", "b.txt"},
		{"caret_neg_miss", "[^a].txt", "a.txt"},
		{"leading_rbracket", "[]a].txt", "].txt"},
		{"range_to_rbracket_escaped", `[Z-\]].txt`, "].txt"},
		{"range_to_rbracket_unclosed", "[Z-]].txt", "].txt"},
		{"escaped_star_lit", `\*a.txt`, "*a.txt"},
		{"escaped_star_miss", `\*a.txt`, "ba.txt"},
		{"unclosed_bracket_lit", "[a.txt", "[a.txt"},
		{"unclosed_bracket_miss", "[a.txt", "a.txt"},
		{"posix_alpha_hit", "[[:alpha:]].txt", "m.txt"},
		{"posix_alpha_miss", "[[:alpha:]].txt", "5.txt"},
		{"posix_digit_hit", "[[:digit:]].txt", "7.txt"},
		{"posix_unknown_class", "[[:foo:]].txt", "f.txt"},
		{"posix_bracket_before_colon_a", "[[:a]x:]", "ax:]"},
		{"posix_bracket_before_colon_colon", "[[:a]x:]", ":x:]"},
	}

	// Run every single row through bundled git apply --exclude and compare with wildmatch.
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gitDir := t.TempDir()
			_, code, err := gitexec.Run(t.Context(), gitDir, []string{"init"}, gitexec.Opts{})
			testutil.FailErr(t, "git init", err)
			if code != 0 {
				t.Fatalf("git init code=%d", code)
			}
			full := filepath.Join(gitDir, filepath.FromSlash(tc.path))
			testutil.FailErr(t, "mkdir parent", os.MkdirAll(filepath.Dir(full), 0o755))
			testutil.FailErr(t, "seed file", os.WriteFile(full, []byte("old\n"), 0o644))

			quoted := quoteName(tc.path)
			aPath, bPath := "a/"+tc.path, "b/"+tc.path
			if strings.HasPrefix(quoted, `"`) {
				aPath = `"a/` + quoted[1:]
				bPath = `"b/` + quoted[1:]
			}
			patch := fmt.Sprintf("diff --git %s %s\n--- %s\n+++ %s\n@@ -1 +1 @@\n-old\n+new\n", aPath, bPath, aPath, bPath)

			out, code, err := gitexec.Run(t.Context(), gitDir, []string{"apply", "--exclude=" + tc.pattern}, gitexec.Opts{Input: []byte(patch)})
			testutil.FailErr(t, "bundled git apply", err)
			if code != 0 {
				t.Fatalf("bundled git apply --exclude=%q on %q failed: code=%d out=%s", tc.pattern, tc.path, code, out)
			}
			raw, err := os.ReadFile(full)
			testutil.FailErr(t, "read file", err)
			gitExcluded := string(raw) == "old\n"
			got := wildmatch(tc.pattern, tc.path)
			if got != gitExcluded {
				t.Fatalf("wildmatch(%q, %q) = %v, bundled git excluded = %v", tc.pattern, tc.path, got, gitExcluded)
			}
		})
	}

	// End-to-end native git apply --exclude café.txt leaves café.txt unchanged.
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
