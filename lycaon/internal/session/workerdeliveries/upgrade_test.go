package workerdeliveries_test

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/internal/testutil"
)

const releasedStore = "../../../testdata/upgrade-corpus/1.0.2/store.db"

// The jobs of a released store that have yet to settle or land have delivered
// what their last completed complete_leg call reported. A refused call delivers
// nothing, and what a finished job reported stays in its conversation.
func TestUpgradeKeepsTheReportsOfUnfinishedJobs(t *testing.T) {
	raw, err := os.ReadFile(releasedStore)
	testutil.FailErr(t, "read released store", err)
	path := filepath.Join(t.TempDir(), "store.db")
	testutil.FailErr(t, "copy released store", os.WriteFile(path, raw, 0o600))
	conn, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open released store", err)
	run := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	type call struct {
		tool, outcome, summary string
	}
	jobs := []struct {
		id, status, merge, result string
		calls                     []call
		want                      string
		traced                    bool
	}{
		{id: "running", status: "running", calls: []call{{"complete_leg", "completed", "running"}}, want: "running"},
		{id: "reported-twice", status: "running", calls: []call{{"complete_leg", "completed", "first"}, {"complete_leg", "completed", "second"}}, want: "second"},
		{id: "later-refusal", status: "held", calls: []call{{"complete_leg", "completed", "accepted"}, {"complete_leg", "rejected", "refused"}}, want: "accepted"},
		{id: "refused", status: "running", calls: []call{{"complete_leg", "rejected", "refused"}}},
		{id: "other-tool", status: "running", calls: []call{{"record_finding", "completed", "finding"}}},
		{id: "silent", status: "waiting"},
		{id: "to-land", status: "complete", merge: "pending", result: `{"grounding":{"traced":true}}`, calls: []call{{"complete_leg", "completed", "to land"}}, want: "to land", traced: true},
		{id: "finished", status: "complete", merge: "applied", result: `{"grounding":{"traced":true}}`, calls: []call{{"complete_leg", "completed", "finished"}}},
		{id: "failed", status: "failed", calls: []call{{"complete_leg", "completed", "failed"}}},
	}
	for _, j := range jobs {
		child := "child-" + j.id
		run(`INSERT INTO sessions (id, project_id, owner_person_id, posture, parent_session_id, title, created_at, updated_at, activity_at)
			SELECT ?, project_id, owner_person_id, posture, id, '', '2026-10-01T00:00:00Z', '2026-10-01T00:00:00Z', '2026-10-01T00:00:00Z'
			FROM sessions WHERE parent_session_id IS NULL ORDER BY id LIMIT 1`, child)
		run(`INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, merge_status, prompt, brief, result_json, created_at)
			SELECT ?, project_id, parent_session_id, id, 'implementer', ?, ?, 'prompt', 'brief', ?, '2026-10-01T00:00:01Z' FROM sessions WHERE id = ?`,
			j.id, j.status, j.merge, j.result, child)
		for i, c := range j.calls {
			callID := j.id + "-" + c.summary
			result, err := json.Marshal(map[string]any{
				"content": "{}", "tool": c.tool, "tool_call_id": callID, "outcome": c.outcome,
				"tool_args":  map[string]any{"leg_status": "complete", "brief": c.summary, "files_modified": []string{"claimed.go"}},
				"invocation": map[string]any{"source_revision": "revision-" + callID, "source_root_digest": "root"},
			})
			testutil.FailErr(t, "encode tool result", err)
			entry := "entry-" + callID
			run(`INSERT INTO session_entries (id, session_id, ord, resource_kind, resource_id, created_at) VALUES (?, ?, ?, 'tool_receipt', ?, '2026-10-01T00:00:02Z')`, entry, child, i+1, callID)
			run(`INSERT INTO messages (id, entry_id, session_id, role, content, origin, authority, trust_tier, worker_job_id, tool_result_json, ord, ts)
				VALUES (?, ?, ?, 'tool', '{}', 'tool', 'none', 'untrusted', ?, ?, ?, '2026-10-01T00:00:02Z')`, callID, entry, child, j.id, string(result), i+1)
		}
	}
	testutil.FailErr(t, "close released store", conn.Close())
	testutil.FailErr(t, "upgrade", db.UpgradeStaged(t.Context(), path))

	upgraded, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open upgraded store", err)
	defer func() { testutil.FailErr(t, "close upgraded store", upgraded.Close()) }()
	deliveries := workerdeliveries.New(upgraded)
	for _, j := range jobs {
		d, found, err := deliveries.Get(t.Context(), j.id)
		if err != nil || found != (j.want != "") {
			t.Errorf("%s: delivered=%t err=%v, want delivered=%t", j.id, found, err, j.want != "")
			continue
		}
		if !found {
			continue
		}
		callID := j.id + "-" + j.want
		if d.Report.Report.Brief != j.want || d.Report.Report.LegStatus != "complete" || d.Report.WorkerID != j.id || d.Report.Grounding.Traced != j.traced {
			t.Errorf("%s delivered %+v, grounding %+v", j.id, d.Report.Report, d.Report.Grounding)
		}
		if len(d.Report.Report.FilesModified) != 0 {
			t.Errorf("%s: the worker named the changed files %v", j.id, d.Report.Report.FilesModified)
		}
		if d.ToolCallID != callID || d.SourceRevision != "revision-"+callID || d.SourceRootDigest != "root" {
			t.Errorf("%s delivered by %q at %q in %q", j.id, d.ToolCallID, d.SourceRevision, d.SourceRootDigest)
		}
	}
}
