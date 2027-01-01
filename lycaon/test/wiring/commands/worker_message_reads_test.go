package commands

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/worker"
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

// A worker whose running command finds instructions in worker_rounds has not
// received them. However the command showed them, whole, cut or screened, each
// still arrives as an instruction.
func TestAWorkersQueryLeavesItsInstructionsToItsRound(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	_, err := putPythonVariable(t, run, sess, "round token", "ROUND_TOKEN", secretcap.ScopeChat)
	testutil.FailErr(t, "store secret", err)
	ctx := t.Context()
	records := run.h.Boards.WorkerRecords
	coord := workerrecords.Actor{SessionID: sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: sess.ID}
	child, err := run.h.Store.Sessions.CreateChild(ctx, sess, wire.SpawnChildRequest{AgentType: orchestration.ProfileImplementer, Prompt: "notes"})
	testutil.FailErr(t, "create worker session", err)
	made, err := records.CreateWorker(ctx, coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{Name: "notes", AgentType: orchestration.ProfileImplementer, ScopeMode: workerrecords.ScopeWrite, ChildSessionID: child.ID})
	testutil.FailErr(t, "create worker", err)
	task := wire.WorkerTask{ParentSessionID: sess.ID, ChildSessionID: child.ID, Prompt: "Read your notes.", Brief: "notes", AgentType: orchestration.ProfileImplementer, Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}}}
	testutil.FailErr(t, "set task defaults", worker.ApplyEnqueueDefaults(&task, project.ProjectScope{ProjectID: sess.ProjectID, WorkspacePath: run.dir}, worker.DefaultWorkersConfig()))
	jobID, err := run.h.Workers.Queue.Enqueue(ctx, task)
	testutil.FailErr(t, "enqueue worker", err)
	_, err = records.AdmitRound(ctx, coord, workerrecords.Op{ID: "admit"}, made.WorkerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: string(wire.ExecutionTargetLocal)})
	testutil.FailErr(t, "admit round", err)
	claimed, err := run.h.Workers.Queue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: sess.ProjectID, ExecutionTarget: wire.ExecutionTargetLocal, ClaimedBy: "query-reader"})
	testutil.FailErr(t, "claim worker", err)

	// An instruction that waits before a call starts is shown first, so these
	// come while the command runs. The last three stand behind two full pages.
	var bodies []string
	for i := range 2 * workerrecords.MaxPageMessages {
		bodies = append(bodies, fmt.Sprintf("instruction %d", i))
	}
	const line, lines = "a line of this instruction", 200
	long := strings.Repeat("\n"+line, lines)
	bodies = append(bodies, "read whole", "sign in with "+sinkSentinel+" now", "read in part"+long)
	first := int64(len(bodies)) - 2
	instruct := func() {
		for i, body := range bodies {
			sent, err := records.AppendMessage(ctx, coord, workerrecords.Op{ID: fmt.Sprintf("instruct-%d", i)}, made.WorkerID, workerrecords.MessageSpec{Body: body})
			testutil.FailErr(t, "send instruction", err)
			if sent.Seq != int64(i+1) {
				t.Errorf("instruction %d has seq %d", i, sent.Seq)
			}
		}
	}
	query := func(statements ...string) string {
		return fmt.Sprintf(`sqlite3 -readonly "$db/records.db" "%s"`, strings.Join(statements, "; "))
	}
	row := func(seq int64) string {
		return fmt.Sprintf("SELECT worker_id, round, seq, text FROM worker_rounds WHERE seq = %d", seq)
	}
	filler := func(size int) string {
		return fmt.Sprintf("SELECT replace(hex(zeroblob(%d)), '00', 'filler' || char(10))", size/len("filler\n"))
	}
	limits, err := run.h.Sessions.Manager.Limits.Compaction(ctx, child)
	testutil.FailErr(t, "read limits", err)
	budget := command.CommandOutputBudget(limits.ModelContextWindow)
	arrived := fmt.Sprintf(`until [ "$(sqlite3 -readonly "$db/records.db" "SELECT count(*) FROM worker_rounds WHERE seq = %d")" = 1 ]; do sleep 0.1; done; `, len(bodies))
	// The output keeps its beginning and its end, and the last row lies across the cut.
	run.script.Steps = []wiring.CitableStep{{Command: arrived +
		query(row(first), row(first+1), filler(budget/2-len(long)/2), row(first+2), filler(budget))}}
	for i := range 6 {
		run.script.Steps = append(run.script.Steps, wiring.CitableStep{Command: fmt.Sprintf("printf 'step %d'", i)})
	}
	run.script.Steps = append(run.script.Steps, wiring.CitableStep{Text: func(modelcall.CompletionRequest) string { return "Done." }})
	ended := make(chan error, 1)
	go func() {
		_, err := wiring.WiringWorkerExecutor(run.h).Execute(ctx, *claimed, worker.RunContextForTask(*claimed, run.dir))
		ended <- err
	}()
	testutil.WaitFor(t, "the worker's command runs", func() bool {
		var runs int
		err := run.h.DB.QueryRowContext(ctx, `SELECT count(*) FROM process_runs WHERE session_id = ?`, child.ID).Scan(&runs)
		return err == nil && runs > 0
	})
	instruct()
	testutil.FailErr(t, "run worker", <-ended)

	messages, err := run.h.Store.Transcript.GetMessages(ctx, child.ID)
	testutil.FailErr(t, "load worker transcript", err)
	var shown []string
	for _, message := range messages {
		if message.ToolResult != nil && message.ToolResult.Tool == "command" {
			shown = append(shown, message.ToolResult.Content)
		}
	}
	if len(shown) == 0 || !strings.Contains(shown[0], "read whole") || !strings.Contains(shown[0], "sign in with ") || strings.Contains(shown[0], sinkSentinel) ||
		!strings.Contains(shown[0], "read in part") || strings.Count(shown[0], line) == lines {
		t.Fatalf("the worker's command did not show an instruction whole, screened and cut: %.1500q", shown)
	}
	reads, err := records.Messages.Reads(ctx, coord, made.WorkerID, child.ID)
	testutil.FailErr(t, "stored reads", err)
	for i := range bodies {
		if got := reads[int64(i+1)].Source; got != workerrecords.ReadSourcePresented {
			t.Errorf("instruction %d has read source %q, want it presented by its round", i+1, got)
		}
	}
	blocks, err := records.Messages.Blocks(ctx, coord, made.WorkerID, child.ID)
	testutil.FailErr(t, "stored blocks", err)
	if len(blocks) != 0 {
		t.Errorf("a query blocked instructions: %+v", blocks)
	}
}
