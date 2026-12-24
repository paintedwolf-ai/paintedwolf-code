package security

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/secretmatch"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/workerrecords"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// retainOutputFile keeps a long result as a file and delivers the message that
// names it, as a turn does.
func (r *recordedResults) retainOutputFile(messageID, body string) string {
	r.t.Helper()
	host := project.HostDataDir(r.dataDir, testdbseed.DefaultProjectID)
	outcome := tooloutput.WireSpillToolOutput(r.t.Context(), host, tooloutput.Screened(body), 64, 0)
	if outcome.SpillPath == "" {
		r.t.Fatal("the result was not retained as a file")
	}
	testutil.FailErr(r.t, "deliver the file", r.store.Transcript.AppendMessages(r.t.Context(), "root-1", wire.Message{
		ID: messageID, Role: wire.MessageRoleTool, Content: "The full output is in " + outcome.SpillPath,
	}))
	return filepath.Join(host, outcome.SpillPath)
}

func (r *recordedResults) startTurn() sessionstore.TurnExecution {
	r.t.Helper()
	turn, err := r.store.Turns.BeginTurn(r.t.Context(), sessionstore.TurnStart{
		SessionID: "root-1", ProjectID: testdbseed.DefaultProjectID, Origin: sessionstore.TurnOriginUser, InputJSON: "{}",
	})
	testutil.FailErr(r.t, "start a turn", err)
	return turn
}

func (r *recordedResults) finishTurn(turn sessionstore.TurnExecution) {
	r.t.Helper()
	_, err := r.store.Turns.FinishTurn(r.t.Context(), turn.Turn.ID, turn.Attempt.ID, sessionstore.TurnStatusComplete, "", "{}", "")
	testutil.FailErr(r.t, "finish the turn", err)
}

func (r *recordedResults) assertGone(texts ...string) {
	r.t.Helper()
	for _, where := range r.copiesOf(texts...) {
		r.t.Error(where)
	}
}

func TestSweepScreensEveryCopyATurnLeaves(t *testing.T) {
	r := newRecordedResults(t)
	ctx := t.Context()
	const (
		token  = "orchard-copied-token-61fa"
		first  = "orchard-copied-key-one-5d2c"
		second = "orchard-copied-key-two-b90e"
	)
	long := strings.Repeat("public line\n", 20) + "token=" + token + "\n" + first + "\n" + second + "\npublic last line"
	file := r.retainOutputFile("long-output", long)
	structured := r.retainOutputFile("long-json", jsonText(t, map[string]any{"stdout": long, "exit_code": 0}))
	before := map[string]string{file: r.outputFile(file), structured: r.outputFile(structured)}

	turn := r.startTurn()
	reasoning := jsonText(t, wire.ModelReasoning{Text: "use " + token, Details: []json.RawMessage{json.RawMessage(`{"signature":"signed","text":"use ` + token + `"}`)}})
	output, err := r.store.Turns.SettleModelOutput(ctx, sessionstore.ModelOutput{
		ID: "output-1", TurnAttemptID: turn.Attempt.ID, SessionID: "root-1", Iteration: 1, MessageID: "answer-1",
		Content: "The token is " + token, ReasoningJSON: reasoning,
		ToolCallsJSON: jsonText(t, []wire.ToolCall{{ID: "call-1", Name: "command", Args: map[string]any{"command": "echo " + token}}}),
	})
	testutil.FailErr(t, "settle model output", err)
	r.finishTurn(turn)

	rows, err := r.store.Transcript.GetMessages(ctx, "root-1")
	testutil.FailErr(t, "read messages", err)
	view := sessionstore.CompactionView{
		Generation: 1, CoveredThroughOrd: rows[0].Ord, CoveredThroughID: rows[0].ID, SourceSeq: rows[len(rows)-1].Seq,
		Messages: []wire.Message{{ID: "summary", Role: wire.MessageRoleAssistant, Content: "It used " + token}},
	}
	testutil.FailErr(t, "store a compacted view", r.store.Compaction.PutCompactionView(ctx, "root-1", view))
	staged, err := r.store.Compaction.StagePendingCompactionEnrichment(ctx, "root-1", sessionstore.PendingCompactionEnrichment{
		SourceGeneration: 1, EpisodeID: "episode", ChunkRevision: 1, CoveredThroughOrd: view.CoveredThroughOrd,
		CoveredThroughID: view.CoveredThroughID, SourceSeq: view.SourceSeq, Messages: view.Messages,
	})
	testutil.FailErr(t, "stage a compacted view", err)
	if !staged {
		t.Fatal("the view was not staged")
	}
	testutil.FailErr(t, "store a summary", r.store.Compaction.PutChunkProjection(ctx, "root-1", rows[0].ID, messageview.ChunkProjection{Revision: "one", Content: "It used " + token}))

	testdbseed.InsertChildSession(t, r.store.DB(), "worker-1", "root-1")
	for _, job := range []struct{ id, status, child string }{{"job-1", "running", "worker-1"}, {"job-0", "complete", ""}} {
		_, err = r.store.DB().ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
			VALUES (?, ?, 'root-1', NULLIF(?, ''), 'implementer', ?, 'use ' || ?, 'use ' || ?, '2026-01-01T00:00:00Z')`,
			job.id, testdbseed.DefaultProjectID, job.child, job.status, token, token)
		testutil.FailErr(t, "insert a worker job", err)
	}
	workers := workerrecords.New(r.store.DB())
	coordinator := workerrecords.Actor{SessionID: "root-1", Role: workerrecords.RoleCoordinator, PrincipalID: "root-1"}
	worker, err := workers.CreateWorker(ctx, coordinator, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		Name: "reader", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: "worker-1",
		Charter: wire.WorkerTaskCharter{Goal: "Use " + token, DoneWhen: []string{"it answers"}}, Criteria: []string{"answers to " + token},
	})
	testutil.FailErr(t, "create a worker", err)
	_, err = workers.AdmitRound(ctx, coordinator, workerrecords.Op{ID: "admit"}, worker.WorkerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit a round", err)
	message, err := workers.AppendMessage(ctx, coordinator, workerrecords.Op{ID: "instruct"}, worker.WorkerID, workerrecords.MessageSpec{Body: "The token is " + token})
	testutil.FailErr(t, "instruct the worker", err)

	r.learn("Copied token", token)
	r.learn("Copied key", first+"\n"+second)
	r.service.SweepSessionTree(ctx, "root-1", 1)
	r.reclaim()

	r.assertGone(token, first, second)
	for path, was := range before {
		now := r.outputFile(path)
		if len(now) != len(was) {
			t.Errorf("the output file is %d bytes long, was %d", len(now), len(was))
			continue
		}
		for i := range was {
			if now[i] != was[i] && (now[i] != '*' || was[i] == '\n') {
				t.Errorf("byte %d of the output file became %q, was %q", i, now[i], was[i])
				break
			}
		}
		if !strings.Contains(now, "public last line") {
			t.Error("the output file lost its public text")
		}
	}
	var raw json.RawMessage
	testutil.FailErr(t, "decode the retained JSON", json.Unmarshal([]byte(r.outputFile(structured)), &raw))
	outputs, err := sessionstore.ReadModelOutputs(ctx, db.New(r.store.DB()), r.dataDir, "root-1")
	testutil.FailErr(t, "read the model output", err)
	if len(outputs) != 1 || outputs[0].ID != output.ID || outputs[0].ReasoningJSON != "" || !strings.HasPrefix(outputs[0].Content, "The token is ") {
		t.Errorf("the model output became %+v", outputs)
	}
	if _, found, err := r.store.Compaction.GetCompactionView(ctx, "root-1"); err != nil || !found {
		t.Errorf("the compacted view is lost: %v", err)
	}
	history, err := workers.History(ctx, coordinator, worker.WorkerID, 0, 10)
	testutil.FailErr(t, "read the worker's messages", err)
	if len(history) != 1 || history[0].ID != message.MessageID || !strings.HasPrefix(history[0].Body, "The token is ") {
		t.Errorf("the worker's messages became %+v", history)
	}
}

// A turn can store text it took in before the secret was known, after the
// sweep that followed the discovery has passed.
func TestSweepRunsAgainOnceTheTurnHasSettled(t *testing.T) {
	r := newRecordedResults(t)
	ctx := t.Context()
	const token = "orchard-in-flight-token-2e8d"
	testutil.FailErr(t, "open the chat", r.store.Transcript.AppendMessages(ctx, "root-1", wire.Message{ID: "question", Role: wire.MessageRoleUser, Content: "Hello"}))
	turn := r.startTurn()
	r.learn("In-flight token", token)
	r.service.SweepSessionTree(ctx, "root-1", 1)
	testutil.FailErr(t, "store a late summary", r.store.Compaction.PutChunkProjection(ctx, "root-1", "question", messageview.ChunkProjection{Revision: "one", Content: "It used " + token}))
	r.service.SweepSettled(ctx, "root-1")
	if len(r.copiesOf(token)) == 0 {
		t.Fatal("the sweep did not wait for the turn")
	}
	r.finishTurn(turn)
	r.service.SweepSettled(ctx, "root-1")
	r.assertGone(token)
	if owed, err := r.service.OwedSweeps(ctx); err != nil || len(owed) != 0 {
		t.Fatalf("chats %q are still owed a sweep: %v", owed, err)
	}
}

func TestAnUnfinishedSweepIsOwedAcrossARestart(t *testing.T) {
	r := newRecordedResults(t)
	ctx := t.Context()
	const token = "orchard-owed-token-c417"
	handle := r.deliver("root-1", "command", map[string]any{"command": "show token"}, jsonText(t, map[string]any{"exit_code": 0, "stdout": token}))
	r.learn("Owed token", token)
	_, err := r.store.DB().ExecContext(ctx, `CREATE TRIGGER refuse_rewrite BEFORE UPDATE ON evidence_records BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	testutil.FailErr(t, "refuse rewrites", err)
	r.service.SweepSessionTree(ctx, "root-1", 1)
	_, err = r.store.DB().ExecContext(ctx, `DROP TRIGGER refuse_rewrite`)
	testutil.FailErr(t, "allow rewrites", err)

	owed, err := sessionstore.NewSQL(r.store.DB().(db.ReadHandle)).StoredText.Owed(ctx)
	testutil.FailErr(t, "read owed sweeps", err)
	if len(owed) != 1 || owed[0] != "root-1" {
		t.Fatalf("after a restart %q are owed a sweep, want root-1", owed)
	}
	if !strings.Contains(strings.Join(r.record("root-1", handle).Body, ""), token) {
		t.Fatal("fixture did not refuse the rewrite")
	}
	r.service.SweepSessionTree(ctx, "root-1", 1)
	r.reclaim()
	r.assertGone(token)
}

// A value from the chat alone is forgotten at a restart. Text stored until it
// is found again was not screened against it.
func TestARediscoveredSecretIsScreenedAgain(t *testing.T) {
	r := newRecordedResults(t)
	ctx := t.Context()
	const token = "orchard-found-again-token-90b3"
	testutil.FailErr(t, "open the chat", r.store.Transcript.AppendMessages(ctx, "root-1", wire.Message{ID: "question", Role: wire.MessageRoleUser, Content: "Hello"}))
	remember := func() {
		r.runtime.Harvest.Remember("root-1", secretmatch.Remembered{Name: "found", Secret: token, RuleID: "harvest", Title: "Found value"})
	}
	remember()
	r.service.SweepSessionTree(ctx, "root-1", 1)

	r.runtime.Harvest.Forget("root-1")
	restarted := sessionstore.NewSQL(r.store.DB().(db.ReadHandle))
	restarted.SetDataDir(r.dataDir)
	restarted.StoredText.Bind("messages", noCopies)
	restarted.StoredText.Bind("command outputs", noCopies)
	testutil.FailErr(t, "install the screening", restarted.StoredText.SetScreener(ctx, r.runtime.storedTextScreening(r.matcher)))
	screened := secretmatch.WithAskAttribution(ctx, secretmatch.AskAttribution{RootSessionID: "root-1", SessionID: "root-1", ProjectID: testdbseed.DefaultProjectID})
	_, err := restarted.StoredText.Sweep(screened, "root-1", 1)
	testutil.FailErr(t, "sweep without the value", err)
	testutil.FailErr(t, "store a summary", restarted.Compaction.PutChunkProjection(ctx, "root-1", "question", messageview.ChunkProjection{Revision: "one", Content: "It used " + token}))
	remember()
	_, err = restarted.StoredText.Sweep(screened, "root-1", 1)
	testutil.FailErr(t, "sweep with the value", err)
	r.assertGone(token)
}

// The numbers a file-reading tool puts before each line part the bytes of a
// secret that spans lines. The last line is too short to be found alone.
func TestASecretOverNumberedLinesIsMaskedInMessageAndRecord(t *testing.T) {
	r := newRecordedResults(t)
	const first, second = "orchard-numbered-key-aa17", "#~q"
	content := "     1: public opening\n     2: " + first + "\n     3: " + second + "\n     4: public closing"
	handle := r.deliver("root-1", "read", map[string]any{"path": "notes.txt"}, jsonText(t, map[string]any{"path": "notes.txt", "content": content, "offset": 1, "end_line": 4}))
	r.learn("Numbered key", first+"\n"+second)
	r.service.SweepSessionTree(t.Context(), "root-1", 1)
	r.reclaim()
	r.assertGone(first)
	message, err := r.store.Transcript.GetMessage(t.Context(), "root-1", "root-1-"+handle)
	testutil.FailErr(t, "read message", err)
	for where, stored := range map[string]string{"message": message.Content, "record": strings.Join(r.record("root-1", handle).Body, "\n")} {
		if strings.Contains(stored, second) {
			t.Errorf("the %s holds the last line of the secret: %s", where, stored)
		}
	}
	for _, kept := range []string{"1: public opening", "2: ", "3: ", "4: public closing"} {
		if !strings.Contains(message.Content, kept) {
			t.Errorf("the message lost %q: %s", kept, message.Content)
		}
	}
}
