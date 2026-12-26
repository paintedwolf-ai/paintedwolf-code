package gitrelations_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRefsLimitCountsOnlyShownNamespaces(t *testing.T) {
	dir := t.TempDir()
	runGitFixture(t, dir, "init", "-b", "main")
	runGitFixture(t, dir, "config", "user.email", "test@example.com")
	runGitFixture(t, dir, "config", "user.name", "Test")
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\n"), 0o600))
	runGitFixture(t, dir, "add", "a.txt")
	runGitFixture(t, dir, "commit", "-m", "initial")
	sha := strings.TrimSpace(runGitFixture(t, dir, "rev-parse", "HEAD"))

	// Seed more hidden refs (which sort between refs/heads and refs/remotes,
	// refs/tags) than MaxRefs so an unfiltered --count would silently drop
	// remote branches and tags.
	for i := range 6 {
		runGitFixture(t, dir, "update-ref", fmt.Sprintf("refs/notes/note-%d", i), sha)
		runGitFixture(t, dir, "update-ref", fmt.Sprintf("refs/pull/%d/head", i+1), sha)
	}
	runGitFixture(t, dir, "update-ref", "refs/remotes/origin/main", sha)
	runGitFixture(t, dir, "tag", "v1.0.0", sha)

	r := gitrelations.NewReader(gitrelations.Config{
		RootID:  "r-refs-limit",
		RootDir: dir,
		MaxRefs: 5,
	})
	rows, gaps, err := r.Refs(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read refs", err)
	if len(gaps) != 0 {
		t.Fatalf("unexpected gaps: %+v", gaps)
	}
	got := map[string]string{}
	for _, row := range rows {
		got[row.Name] = row.Kind
	}
	want := map[string]string{
		"refs/heads/main":          "branch",
		"refs/remotes/origin/main": "remote",
		"refs/tags/v1.0.0":         "tag",
	}
	if len(got) != len(want) {
		t.Fatalf("refs = %+v, want %+v", got, want)
	}
	for name, kind := range want {
		if got[name] != kind {
			t.Fatalf("ref %s kind = %q, want %q (all=%+v)", name, got[name], kind, got)
		}
	}
}
