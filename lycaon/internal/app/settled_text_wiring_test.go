package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/projectignore"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// The write that ends a row asks the whole matcher while it holds the only
// writer, here with changes of its own already made.
func TestBuildScreensRowsInTheWriteThatEndsThem(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve workspace root", err)
	ignored := projectignore.Path(root)
	testutil.FailErr(t, "create the project settings", os.MkdirAll(filepath.Dir(ignored), 0o700))
	testutil.FailErr(t, "declare a public value", os.WriteFile(ignored, []byte("version: 1\nsecrets:\n  - value: public-orchard-value\n    reason: fixture\n"), 0o600))
	built, err := Build(t.Context(), testBuildConfig(t, configlayout.FindModuleRoot()))
	testutil.FailErr(t, "Build", err)
	t.Cleanup(func() { testutil.FailErr(t, "close the app", built.Close()) })
	testdbseed.InsertProjectRootWithID(t, built.DB, testdbseed.DefaultProjectID, "repo", root)
	sess, err := built.Sessions.Manager.Chats.CreateForProject(t.Context(), testdbseed.DefaultProjectID, wire.SessionPostureBuild)
	testutil.FailErr(t, "create session", err)

	token := "ghp_" + strings.Repeat("a1B2c3D4e5F6", 3)
	const now = "2026-01-01T00:00:00Z"
	tx, err := built.DB.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin", err)
	defer func() { _ = tx.Rollback() }()
	for _, step := range []struct {
		statement string
		args      []any
	}{
		{`UPDATE sessions SET title = 'Changed first' WHERE id = ?`, []any{sess.ID}},
		{`INSERT INTO checkpoints (id, session_id, project_id, project_dir, kind, status, description, created_at) VALUES ('approval', ?, ?, ?, 'tool_approval', 'pending', ?, ?)`,
			[]any{sess.ID, testdbseed.DefaultProjectID, root, "use " + token, now}},
		{`INSERT INTO wait_leases (id, session_id, project_id, project_dir, tool_call_id, profile_id, status, until_complete, conditions_json, reason, created_at, updated_at) VALUES ('wait', ?, ?, ?, 'call', 'implement', 'armed', 1, '[]', ?, ?, ?)`,
			[]any{sess.ID, testdbseed.DefaultProjectID, root, "use " + token, now, now}},
		{`INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, prompt, brief, files_json, created_at) VALUES ('job', ?, ?, 'implementer', 'running', '', '', ?, ?)`,
			[]any{testdbseed.DefaultProjectID, sess.ID, `["` + token + `"]`, now}},
		{`UPDATE checkpoints SET status = 'rejected', resolved_at = ? WHERE id = 'approval'`, []any{now}},
		{`UPDATE wait_leases SET status = 'canceled', resolved_at = ? WHERE id = 'wait'`, []any{now}},
		{`UPDATE worker_jobs SET status = 'complete', completed_at = ? WHERE id = 'job'`, []any{now}},
	} {
		_, err := tx.ExecContext(t.Context(), step.statement, step.args...)
		testutil.FailErr(t, step.statement, err)
	}
	for _, query := range []string{`SELECT description FROM checkpoints WHERE id = 'approval'`, `SELECT reason FROM wait_leases WHERE id = 'wait'`, `SELECT files_json FROM worker_jobs WHERE id = 'job'`} {
		var stored string
		testutil.FailErr(t, query, tx.QueryRowContext(t.Context(), query).Scan(&stored))
		if stored == "" || strings.Contains(stored, token) {
			t.Errorf("%s holds %q", query, stored)
		}
	}
	testutil.FailErr(t, "commit", tx.Commit())
}
