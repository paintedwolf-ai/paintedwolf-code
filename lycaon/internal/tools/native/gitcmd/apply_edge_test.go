package gitcmd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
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

func stageIndexBlob(t *testing.T, ctx context.Context, root, path, content string) {
	t.Helper()
	out, code, err := gitexec.Run(ctx, root, []string{"hash-object", "-w", "--stdin"}, gitexec.Opts{Input: []byte(content)})
	testutil.FailErr(t, "hash-object", err)
	if code != 0 {
		t.Fatalf("hash-object code=%d out=%s", code, out)
	}
	oid := strings.TrimSpace(string(out))
	out, code, err = gitexec.Run(ctx, root, []string{"update-index", "--add", "--cacheinfo", "100644," + oid + "," + path}, gitexec.Opts{})
	testutil.FailErr(t, "update-index", err)
	if code != 0 {
		t.Fatalf("update-index code=%d out=%s", code, out)
	}
}

func TestApplyIndexRefusesClobberingConcurrentlyStagedEntry(t *testing.T) {
	t.Run("before_files_written", func(t *testing.T) {
		h := newApplyHarness(t)
		testutil.FailErr(t, "seed c.txt", os.WriteFile(filepath.Join(h.root, "c.txt"), []byte("base\n"), 0o644))
		cmd := exec.CommandContext(t.Context(), "git", "add", "c.txt")
		cmd.Dir = h.root
		testutil.FailErr(t, "git add c.txt", cmd.Run())

		patch := "diff --git a/c.txt b/c.txt\n--- a/c.txt\n+++ b/c.txt\n@@ -1 +1 @@\n-base\n+patched\n"
		// Stage concurrently during worktree file review (before the file is written).
		raced := false
		h.tc.Files.FileChangeReview = func(ctx context.Context, _ []tools.FileChange) error {
			if !raced {
				raced = true
				stageIndexBlob(t, ctx, h.root, "c.txt", "concurrently staged before write\n")
			}
			return nil
		}
		h.stdin = patch
		r := h.exec("git", "apply", "--index")
		h.stdin = ""
		reject := toolrejection.AsToolReject(r.err)
		if reject == nil || reject.Code != policycode.GitOperationPrecondition || reject.Data["reason"] != "repository_changed_during_review" {
			t.Fatalf("want repository_changed_during_review refusal, got status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
		}
		if got := h.read("c.txt"); got != "base\n" {
			t.Fatalf("worktree file modified despite pre-write index conflict: got %q, want %q", got, "base\n")
		}
		out, code, err := gitexec.Run(t.Context(), h.root, []string{"show", ":c.txt"}, gitexec.Opts{})
		testutil.FailErr(t, "git show :c.txt", err)
		if code != 0 || string(out) != "concurrently staged before write\n" {
			t.Fatalf("concurrently staged index entry lost: code=%d content=%q", code, string(out))
		}
	})

	t.Run("during_index_review", func(t *testing.T) {
		h := newApplyHarness(t)
		testutil.FailErr(t, "seed d.txt", os.WriteFile(filepath.Join(h.root, "d.txt"), []byte("base\n"), 0o644))
		cmd := exec.CommandContext(t.Context(), "git", "add", "d.txt")
		cmd.Dir = h.root
		testutil.FailErr(t, "git add d.txt", cmd.Run())

		patch := "diff --git a/d.txt b/d.txt\n--- a/d.txt\n+++ b/d.txt\n@@ -1 +1 @@\n-base\n+patched\n"
		// Let the first review (worktree file) pass; stage concurrently during the second review (index stage).
		reviews := 0
		h.tc.Files.FileChangeReview = func(ctx context.Context, _ []tools.FileChange) error {
			reviews++
			if reviews == 2 {
				stageIndexBlob(t, ctx, h.root, "d.txt", "concurrently staged during index review\n")
			}
			return nil
		}
		h.stdin = patch
		r := h.exec("git", "apply", "--index")
		h.stdin = ""
		reject := toolrejection.AsToolReject(r.err)
		if reject == nil || reject.Code != policycode.GitOperationPrecondition || reject.Data["reason"] != "repository_changed_during_review" {
			t.Fatalf("want repository_changed_during_review refusal, got status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
		}
		if !strings.Contains(r.stderr, "working tree files were written, but the index was not updated") {
			t.Fatalf("stderr %q does not state that working tree files were written while the index was not updated", r.stderr)
		}
		out, code, err := gitexec.Run(t.Context(), h.root, []string{"show", ":d.txt"}, gitexec.Opts{})
		testutil.FailErr(t, "git show :d.txt", err)
		if code != 0 || string(out) != "concurrently staged during index review\n" {
			t.Fatalf("concurrently staged index entry lost: code=%d content=%q", code, string(out))
		}
	})

	t.Run("rename_target_staged_concurrently", func(t *testing.T) {
		h := newApplyHarness(t)
		testutil.FailErr(t, "seed old.txt", os.WriteFile(filepath.Join(h.root, "old.txt"), []byte("base\n"), 0o644))
		cmd := exec.CommandContext(t.Context(), "git", "add", "old.txt")
		cmd.Dir = h.root
		testutil.FailErr(t, "git add old.txt", cmd.Run())

		patch := "diff --git a/old.txt b/renamed.txt\nsimilarity index 100%\nrename from old.txt\nrename to renamed.txt\n"
		raced := false
		h.tc.Files.FileChangeReview = func(ctx context.Context, _ []tools.FileChange) error {
			if !raced {
				raced = true
				stageIndexBlob(t, ctx, h.root, "renamed.txt", "concurrently staged target\n")
			}
			return nil
		}
		h.stdin = patch
		r := h.exec("git", "apply", "--index")
		h.stdin = ""
		reject := toolrejection.AsToolReject(r.err)
		if reject == nil || reject.Code != policycode.GitOperationPrecondition || reject.Data["reason"] != "repository_changed_during_review" {
			t.Fatalf("want repository_changed_during_review refusal for rename target, got status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
		}
		out, code, err := gitexec.Run(t.Context(), h.root, []string{"show", ":renamed.txt"}, gitexec.Opts{})
		testutil.FailErr(t, "git show :renamed.txt", err)
		if code != 0 || string(out) != "concurrently staged target\n" {
			t.Fatalf("concurrently staged rename target lost: code=%d content=%q", code, string(out))
		}
	})

	t.Run("second_file_staged_during_review", func(t *testing.T) {
		h := newApplyHarness(t)
		testutil.FailErr(t, "seed f1.txt", os.WriteFile(filepath.Join(h.root, "f1.txt"), []byte("one\n"), 0o644))
		testutil.FailErr(t, "seed f2.txt", os.WriteFile(filepath.Join(h.root, "f2.txt"), []byte("two\n"), 0o644))
		cmd := exec.CommandContext(t.Context(), "git", "add", "f1.txt", "f2.txt")
		cmd.Dir = h.root
		testutil.FailErr(t, "git add f1.txt f2.txt", cmd.Run())

		patch := "diff --git a/f1.txt b/f1.txt\n--- a/f1.txt\n+++ b/f1.txt\n@@ -1 +1 @@\n-one\n+ONE\n" +
			"diff --git a/f2.txt b/f2.txt\n--- a/f2.txt\n+++ b/f2.txt\n@@ -1 +1 @@\n-two\n+TWO\n"
		reviews := 0
		h.tc.Files.FileChangeReview = func(ctx context.Context, _ []tools.FileChange) error {
			reviews++
			if reviews == 2 {
				stageIndexBlob(t, ctx, h.root, "f2.txt", "concurrently staged second file\n")
			}
			return nil
		}
		h.stdin = patch
		r := h.exec("git", "apply", "--index")
		h.stdin = ""
		reject := toolrejection.AsToolReject(r.err)
		if reject == nil || reject.Code != policycode.GitOperationPrecondition || reject.Data["reason"] != "repository_changed_during_review" {
			t.Fatalf("want repository_changed_during_review refusal on second file, got status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
		}
		if !strings.Contains(r.stderr, "working tree files were written, but the index was not updated") {
			t.Fatalf("stderr %q does not state that working tree files were written while the index was not updated", r.stderr)
		}
		if got := h.read("f1.txt"); got != "ONE\n" {
			t.Fatalf("first file f1.txt = %q, want %q", got, "ONE\n")
		}
		if got := h.read("f2.txt"); got != "two\n" {
			t.Fatalf("second file f2.txt = %q, want %q", got, "two\n")
		}
		out, code, err := gitexec.Run(t.Context(), h.root, []string{"show", ":f2.txt"}, gitexec.Opts{})
		testutil.FailErr(t, "git show :f2.txt", err)
		if code != 0 || string(out) != "concurrently staged second file\n" {
			t.Fatalf("concurrently staged f2.txt lost: code=%d content=%q", code, string(out))
		}
	})
}
