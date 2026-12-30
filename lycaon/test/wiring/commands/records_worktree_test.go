package commands

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// A session's worktree belongs to the root it was made from. That root reports
// the branch and distance the session itself reports, the session's other
// repository reports none, and another project's root has no name to ask by.
func TestApplicationWorktreeBelongsToItsRoot(t *testing.T) {
	r := newRecordsRoots(t)
	sess, err := r.run.h.Store.Sessions.Get(t.Context(), r.run.session)
	testutil.FailErr(t, "load session", err)

	read := func(when string, want ...string) {
		t.Helper()
		row := func(db string) string {
			return "SELECT '" + db + "', branch || '|' || base_branch || '|' || ahead_of_base || '|' || behind_base FROM " + db + ".git_worktree"
		}
		sql := []string{row("main"), row("db1")}
		out := recordsTurn(t, r.run,
			recordsShellStep("alpha", []string{"beta.db"}, sql), recordsPythonStep("alpha", []string{"beta.db"}, sql))
		for i, tool := range []string{"command", "python"} {
			got := recordsRows(completedProbeStdout(t, out[i], tool))
			if !slices.Equal(got["main"], want) || len(got["db1"]) != 0 {
				t.Errorf("%s: %s read %q, want %q in the bound root alone", when, tool, got, want)
			}
		}
	}
	read("before a worktree is bound")

	repos := doJSON[wire.GitReposView](t, r.run.h, http.MethodGet, "/v1/projects/"+sess.ProjectID+"/git/repos", nil, http.StatusOK)
	at := slices.IndexFunc(repos.Repos, func(repo wire.GitRepoEntry) bool { return repo.Label == "alpha" })
	if at < 0 {
		t.Fatalf("repositories = %+v, want alpha", repos.Repos)
	}
	path := "/v1/sessions/" + r.run.session + "/git-worktree"
	// The turn is still ending for a moment after its prompt returns.
	testutil.WaitFor(t, "the worktree binds", func() bool {
		res := doRaw(t, r.run.h, http.MethodPut, path, wire.GitWorktreeBindRequest{RepoID: repos.Repos[at].RepoID, Branch: "session/records"})
		if res.Code != http.StatusOK && res.Code != http.StatusConflict {
			t.Fatalf("bind worktree = %d %s", res.Code, res.Body)
		}
		return res.Code == http.StatusOK
	})
	binding, bound, err := r.run.h.Store.Sessions.GetWorktreeBinding(t.Context(), r.run.session)
	testutil.FailErr(t, "load binding", err)
	if !bound {
		t.Fatal("session has no worktree binding")
	}

	commit := func(dir string, names ...string) {
		t.Helper()
		for _, name := range names {
			testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(dir, name), []byte(name+"\n"), 0o600))
			recordsGit(t, dir, "add", name)
			recordsGit(t, dir, "commit", "-m", name)
		}
	}
	commit(binding.WorktreePath, "branch-one.txt")
	commit(r.run.dir, "base-one.txt", "base-two.txt")

	view := doJSON[wire.GitWorktreeView](t, r.run.h, http.MethodGet, path, nil, http.StatusOK)
	if view.AheadOfBase != 1 || view.BehindBase != 2 {
		t.Fatalf("session worktree = %+v, want one commit ahead and two behind", view)
	}
	read("after commits on both sides", fmt.Sprintf("%s|%s|%d|%d", view.Branch, view.BaseBranch, view.AheadOfBase, view.BehindBase))

	out := recordsTurn(t, r.run, wiring.CitableStep{Command: `sqlite3 -readonly "$db/gamma.db" "SELECT branch FROM git_worktree"`})[0]
	result, ok := probeOutcome(t, out)
	if !ok || result.Refusal == nil || result.Refusal.Code != policycode.CommandDatabaseNameUnknown.String() || result.Stdout != "" {
		t.Errorf("another project's worktree read = %+v, want %s", result, policycode.CommandDatabaseNameUnknown)
	}
}
