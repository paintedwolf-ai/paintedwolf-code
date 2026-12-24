package commands

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/workerrecords"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// A coordinator that reads a message whole with sqlite3 has read it once its
// next request is answered, and sees that in worker_rounds. The same message
// fetched by a script stays unread, and neither read writes anything itself.
func TestCoordinatorReadsAWorkerMessageByQuery(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	ctx := t.Context()
	records := run.h.Boards.WorkerRecords
	child, err := run.h.Store.Sessions.CreateChild(ctx, sess, wire.SpawnChildRequest{AgentType: "implementer", Prompt: "notes"})
	testutil.FailErr(t, "create worker session", err)
	coord := workerrecords.Actor{SessionID: sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: sess.ID}
	worker := workerrecords.Actor{SessionID: child.ID, Role: workerrecords.RoleWorker, PrincipalID: child.ID}
	made, err := records.CreateWorker(ctx, coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{Name: "notes", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: child.ID})
	testutil.FailErr(t, "create worker", err)
	_, err = run.h.DB.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('notes-job', ?, ?, ?, 'implementer', 'running', 'notes', 'notes', '2026-12-20T00:00:00Z')`, sess.ProjectID, sess.ID, child.ID)
	testutil.FailErr(t, "insert job", err)
	_, err = records.AdmitRound(ctx, coord, workerrecords.Op{ID: "admit"}, made.WorkerID, workerrecords.RoundSpec{JobID: "notes-job", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round", err)

	// One request shows a page of messages; the last two are far enough back
	// that no request of this turn shows them before the last step.
	var last [2]int64
	for i := range 130 {
		sent, err := records.AppendMessage(ctx, worker, workerrecords.Op{ID: fmt.Sprintf("note-%d", i)}, made.WorkerID, workerrecords.MessageSpec{Body: fmt.Sprintf("note %d\nis complete", i)})
		testutil.FailErr(t, "send note", err)
		last[0], last[1] = last[1], sent.Seq
	}
	state := wiring.CitableStep{Command: fmt.Sprintf(`sqlite3 -readonly "$db/records.db" "SELECT worker_id, round, seq, from_actor, unread, read_state, read_at FROM worker_rounds WHERE seq >= %d"`, last[0])}
	one := func(seq int64) string {
		return fmt.Sprintf("SELECT worker_id, round, seq, text FROM worker_rounds WHERE worker_id = '%s' AND round = 1 AND seq = %d", made.WorkerID, seq)
	}
	results := runRecordSteps(t, run, state,
		wiring.CitableStep{Command: `sqlite3 -readonly "$db/records.db" "` + one(last[1]) + `"`},
		recordScript(fmt.Sprintf("import os, sqlite3\nfor row in sqlite3.connect(os.environ[\"db\"] + \"/records.db\").execute(%q):\n    print(row)\n", one(last[0]))),
		state,
	)
	rows := func(result *wire.ToolResult) [][]string {
		var out command.ProgramOutcome
		_, body, _, ok := hostmarker.SplitToolJSONBody(result.Content)
		if !ok {
			t.Fatalf("query result = %s", result.Content)
		}
		testutil.FailErr(t, "decode query", json.Unmarshal([]byte(body), &out))
		var rows [][]string
		for line := range strings.Lines(out.Stdout) {
			rows = append(rows, strings.Split(strings.TrimSpace(line), "|"))
		}
		return rows
	}
	if !strings.Contains(results[2].Content, "note 128") {
		t.Fatalf("the script printed %s", results[2].Content)
	}
	before, after := rows(results[0]), rows(results[3])
	t.Logf("before %q\nafter %q", before, after)
	if len(before) != 2 || len(after) != 2 {
		t.Fatalf("read states before %q, after %q", before, after)
	}
	for i, row := range before {
		if row[4] != "1" || row[5] != "unread" || row[6] != "" {
			t.Errorf("message %d before any read = %q", i, row)
		}
	}
	if after[0][4] != "1" || after[0][5] != "unread" || after[0][6] != "" {
		t.Errorf("the message a script fetched = %q, want unread", after[0])
	}
	if after[1][4] != "0" || after[1][5] != "read" || after[1][6] == "" {
		t.Errorf("the message read whole = %q, want read", after[1])
	}
	reads, err := records.Messages.Reads(ctx, coord, made.WorkerID, sess.ID)
	testutil.FailErr(t, "stored reads", err)
	if reads[last[1]].Source != workerrecords.ReadSourceQuery {
		t.Errorf("stored read = %+v, want source query", reads[last[1]])
	}
}
