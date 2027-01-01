package gitcmd

import (
	"strings"
	"testing"
)

// A name means the same commit to every command, however it is spelled.
func TestCheckoutAndResetTakeEveryNameOfACommit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		argv   []string
		commit string
		branch string
	}{
		{"parent", []string{"checkout", "HEAD~1"}, "v1", ""},
		{"tag", []string{"checkout", "v1"}, "v1", ""},
		{"remote branch", []string{"checkout", "origin/main"}, "v1", ""},
		{"full branch name", []string{"checkout", "refs/heads/topic"}, "topic", ""},
		{"branch", []string{"checkout", "topic"}, "topic", "topic"},
		{"current commit", []string{"checkout", "HEAD"}, "topic", "main"},
		{"last branch", []string{"checkout", "-"}, "topic", "topic"},
		{"last branch by switch", []string{"switch", "-"}, "topic", "topic"},
		{"reset to the parent", []string{"reset", "HEAD~1"}, "v1", "main"},
		{"reset to a tag", []string{"reset", "v1"}, "v1", "main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			h.git("reset", "-q", "--hard", "HEAD")
			h.git("update-ref", "refs/remotes/origin/main", "v1")
			h.git("switch", "-q", "topic")
			h.git("switch", "-q", "main")
			want := h.git("rev-parse", tc.commit+"^{commit}")
			done := h.exec(append([]string{"git"}, tc.argv...)...)
			if done.err != nil || done.result.Status != 0 {
				t.Fatalf("%+v %v %s", done.result, done.err, done.stderr)
			}
			if got := h.git("rev-parse", "HEAD"); got != want {
				t.Fatalf("HEAD = %s, want %s", got, want)
			}
			if got := strings.TrimSpace(h.git("branch", "--show-current")); got != tc.branch {
				t.Fatalf("branch = %q, want %q", got, tc.branch)
			}
		})
	}
}

func TestResetTakesPathsAfterACommit(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	if done := h.exec("git", "reset", "HEAD", "staged.txt"); done.err != nil || done.result.Status != 0 {
		t.Fatalf("%+v %v %s", done.result, done.err, done.stderr)
	}
	if staged := strings.TrimSpace(h.git("diff", "--cached", "--name-only")); staged != "" {
		t.Fatalf("still staged: %q", staged)
	}
}

func TestANameOfNothingSaysSo(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.git("reset", "-q", "--hard", "HEAD")
	for _, name := range []string{"absent", "HEAD~9"} {
		h.exec("git", "checkout", name).refused(t, name, "GIT_OPERATION_PRECONDITION")
	}
	// The name of both a commit and a file is for the caller to settle.
	h.write("v1", "a file\n")
	before := h.git("rev-parse", "HEAD")
	if done := h.exec("git", "reset", "v1"); done.result.Status == 0 {
		t.Fatalf("an ambiguous name was taken: %+v", done.result)
	}
	if h.git("rev-parse", "HEAD") != before {
		t.Fatal("HEAD moved")
	}
}
