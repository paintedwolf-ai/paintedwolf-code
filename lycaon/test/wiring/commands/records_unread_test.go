package commands

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/wiring"
)

// A turn runs while the chat's databases cannot be read. Its prompt names no
// database, other programs work and a query says why it cannot. The next turn
// after the repair names the databases again.
func TestTurnRunsWithUnreadableDatabases(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	_, err := run.h.DB.ExecContext(t.Context(), "UPDATE project_roots SET label = ?, variable = ? WHERE project_id = ?", "app", project.AllocateRootVariable("app", nil, nil), sess.ProjectID)
	testutil.FailErr(t, "name project root", err)
	manager := run.h.Sessions.Manager
	folder := filepath.Join(filepath.Dir(run.h.DatabasePath()), enginepaths.SessionDatabaseDirName)

	projectedRow := func() map[string]any {
		t.Helper()
		roots, err := manager.Workspace.Roots(t.Context(), sess)
		testutil.FailErr(t, "session folders", err)
		rows, _ := prompts.WorkspaceRootRows(roots, "")
		rows = manager.Workspace.ProjectDatabases(t.Context(), run.session, prompts.CoordinatorProfileID, rows)
		return rows[0]
	}
	projected := func() prompts.DatabaseCandidate {
		t.Helper()
		row := projectedRow()
		candidate, ok := row["database_candidate"].(prompts.DatabaseCandidate)
		if !ok {
			t.Fatalf("folder says nothing about its database: %+v", row)
		}
		return candidate
	}
	named := func(req modelcall.CompletionRequest, operand string) bool {
		sent, err := json.Marshal(req.Messages)
		testutil.FailErr(t, "encode request", err)
		quoted, err := json.Marshal(operand)
		testutil.FailErr(t, "encode operand", err)
		return strings.Contains(string(sent), strings.Trim(string(quoted), `"`))
	}
	var broken, repaired modelcall.CompletionRequest
	keep := func(into *modelcall.CompletionRequest) func(modelcall.CompletionRequest) string {
		return func(req modelcall.CompletionRequest) string { *into = req; return "" }
	}

	// Break only the session's own database directory so unrelated scratch work areas stay usable.
	var sessionName string
	testutil.FailErr(t, "read session work-area name", run.h.DB.QueryRowContext(t.Context(), "SELECT scratch_name FROM sessions WHERE id = ?", run.session).Scan(&sessionName))
	if sessionName == "" {
		t.Fatalf("session %s has no work-area name", run.session)
	}
	testutil.FailErr(t, "create session database root", os.MkdirAll(folder, 0o700))
	sessionFolder := filepath.Join(folder, sessionName)
	testutil.FailErr(t, "remove the session database folder", os.RemoveAll(sessionFolder))
	testutil.FailErr(t, "put a file in its place", os.WriteFile(sessionFolder, nil, 0o600))

	unreadRow := projectedRow()
	if unread, _ := unreadRow["databases_unread"].(bool); !unread {
		t.Fatalf("unread databases not marked unread: %+v", unreadRow)
	}
	if _, ok := unreadRow["database_candidate"]; ok {
		t.Fatalf("unread databases must not project a candidate: %+v", unreadRow)
	}
	query := `sqlite3 -readonly "$db/records.db" "SELECT count(*) > 0 FROM messages"`
	results := recordsTurn(t, run,
		wiring.CitableStep{Command: "printf usable", Text: keep(&broken)},
		wiring.CitableStep{Command: query})
	if got, ok := probeOutcome(t, results[0]); !ok || got.Status != 0 || got.Stdout != "usable" {
		t.Fatalf("program beside unread databases = %+v", got)
	}
	if got, ok := probeOutcome(t, results[1]); !ok || got.Refusal == nil || got.Refusal.Code != policycode.CommandDatabaseStateUnverified.String() {
		t.Fatalf("query of unread databases = %+v", got)
	}

	testutil.FailErr(t, "repair the session database folder", os.Remove(sessionFolder))
	restored := projected()
	if restored.Unread != "" || restored.Operand == "" {
		t.Fatalf("repaired databases projected as %+v", restored)
	}
	results = recordsTurn(t, run, wiring.CitableStep{Command: query, Text: keep(&repaired)})
	if got, ok := probeOutcome(t, results[0]); !ok || got.Status != 0 || got.Stdout != "1\n" {
		t.Fatalf("query after the repair = %+v", got)
	}
	if named(broken, restored.Operand) || !named(repaired, restored.Operand) {
		t.Fatalf("prompt names %s while unread=%t, after the repair=%t", restored.Operand, named(broken, restored.Operand), named(repaired, restored.Operand))
	}
}
