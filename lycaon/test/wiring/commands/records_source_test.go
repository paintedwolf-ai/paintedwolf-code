package commands

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"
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

// historyEdit saves content to a file as a person does in the editor.
func historyEdit(t *testing.T, h *wiring.Harness, projectID, rootID, path, content string) {
	t.Helper()
	base, client := "/v1/projects/"+projectID+"/editor-documents", uuid.NewString()
	response := doRaw(t, h, http.MethodPost, base+"?checkout_target=project", wire.OpenEditorDocumentRequest{ClientID: client, RootID: rootID, Path: path})
	if response.Code != http.StatusCreated && response.Code != http.StatusOK {
		t.Fatalf("open %s = %d %s", path, response.Code, response.Body)
	}
	var doc wire.EditorDocument
	testutil.FailErr(t, "decode "+path, json.Unmarshal(response.Body.Bytes(), &doc))
	doc = doJSON[wire.EditorDocument](t, h, http.MethodPut, base+"/"+doc.ID, wire.ReplaceEditorDocumentRequest{
		ClientID: client, OperationID: uuid.NewString(), ExpectedRevision: doc.Revision, Content: content, EOL: "lf",
	}, http.StatusOK)
	doJSON[wire.EditorDocument](t, h, http.MethodPost, base+"/"+doc.ID+"/save", wire.SaveEditorDocumentRequest{
		ClientID: client, OperationID: uuid.NewString(), ExpectedRevision: doc.Revision,
	}, http.StatusOK)
}

// Each line answers for the change that wrote it, wherever later lines push
// it, and a file of the same name in another root keeps its own history.
func TestApplicationLineHistoryFollowsTheLineInItsRoot(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	joinsWrite(t, run.dir, map[string]string{"notes.txt": "seed\n"})
	beta := t.TempDir()
	joinsWrite(t, beta, map[string]string{"notes.txt": "seed\n"})
	betaID := run.h.AttachProjectRoot(t, sess.ProjectID, beta)
	alphaID := joinsLabels(t, run.h, sess.ProjectID, betaID)

	// The agent writes line 2 of alpha, then a person puts a line above it. In
	// beta a person wrote line 3, where alpha's agent line now is.
	completedProbeStdout(t, recordsTurn(t, run, wiring.CitableStep{Command: "printf 'agent\\n' >> notes.txt"})[0], "command")
	historyEdit(t, run.h, sess.ProjectID, alphaID, "notes.txt", "person\nseed\nagent\n")
	historyEdit(t, run.h, sess.ProjectID, betaID, "notes.txt", "seed\nseed\nperson\n")

	both := "(SELECT * FROM main.source_lines UNION ALL SELECT * FROM db1.source_lines) l"
	sql := []string{
		"SELECT 'alpha', start_line || '-' || end_line || ' ' || actor FROM main.source_lines WHERE path = 'notes.txt' ORDER BY start_line",
		"SELECT 'agent', c.root_id || ' ' || l.actor FROM main.source_changes c JOIN " + both +
			" ON l.path = c.path AND l.root_id = c.root_id WHERE c.actor = 'you' AND l.start_line <= 3 AND l.end_line >= 3",
		// The failing control: the root is dropped from the join.
		"SELECT 'byname', l.actor FROM main.source_changes c JOIN " + both +
			" ON l.path = c.path WHERE c.actor = 'you' AND l.start_line <= 3 AND l.end_line >= 3 ORDER BY l.actor",
		"SELECT 'beta', start_line || '-' || end_line || ' ' || actor FROM db1.source_lines WHERE path = 'notes.txt' AND actor = 'you'",
	}
	out := recordsTurn(t, run, recordsShellStep("alpha", []string{"beta.db"}, sql), recordsPythonStep("alpha", []string{"beta.db"}, sql))
	for i, tool := range []string{"command", "python"} {
		got := recordsRows(completedProbeStdout(t, out[i], tool))
		if !slices.Contains(got["alpha"], "1-1 user") || !slices.Contains(got["alpha"], "3-3 you") {
			t.Errorf("%s: alpha lines = %q, want the person on line 1 and the agent on line 3", tool, got["alpha"])
		}
		joinsWant(t, tool+": author of the agent's line in its root", got["agent"], alphaID+" you")
		joinsWant(t, tool+" control: joined by name alone", got["byname"], "user", "you")
		joinsWant(t, tool+": the agent's lines in the other root", got["beta"])
	}

	// The application's own line history marks the same line.
	owner := doJSON[wire.SourceAttributionResponse](t, run.h, http.MethodGet, "/v1/projects/"+sess.ProjectID+"/source/attribution?root_id="+alphaID+"&path=notes.txt", nil, http.StatusOK)
	if len(owner.Intervals) != 1 || owner.Intervals[0].StartLine != 3 || owner.Intervals[0].EndLine != 3 {
		t.Errorf("line history of the agent = %+v, want line 3", owner.Intervals)
	}
}

// joinsLabels names the project's roots alpha and beta and returns alpha's id.
func joinsLabels(t *testing.T, h *wiring.Harness, projectID, betaID string) string {
	t.Helper()
	var alphaID string
	testutil.FailErr(t, "find the primary root", h.DB.QueryRowContext(t.Context(), "SELECT id FROM project_roots WHERE project_id = ? AND is_primary = 1", projectID).Scan(&alphaID))
	for label, id := range map[string]string{"alpha": alphaID, "beta": betaID} {
		_, err := h.DB.ExecContext(t.Context(), "UPDATE project_roots SET label = ? WHERE id = ?", label, id)
		testutil.FailErr(t, "label "+label, err)
	}
	return alphaID
}
