package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestModelAllowanceUsesSettledOutputsAcrossTurns(t *testing.T) {

	st := openTurnSQLStore(t)

	ctx := t.Context()
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "configure allowance", st.Turns.ConfigureModelLimit(ctx, sess.ID, 2))
	testutil.FailErr(t, "idempotent allowance", st.Turns.ConfigureModelLimit(ctx, sess.ID, 2))
	if err := st.Turns.ConfigureModelLimit(ctx, sess.ID, 3); err == nil {
		t.Fatal("allowance changed")
	}
	first, err := st.Turns.BeginTurn(ctx, TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser, InputJSON: "{}"})
	testutil.FailErr(t, "begin turn", err)
	settle := func(execution TurnExecution, iteration int, scripted bool) ModelOutput {
		t.Helper()
		testutil.FailErr(t, "admit response", st.Turns.AdmitModelResponse(ctx, sess.ID, execution.Attempt.ID))
		output, err := st.Turns.SettleModelOutput(ctx, ModelOutput{ID: uuid.NewString(), TurnAttemptID: execution.Attempt.ID, SessionID: sess.ID,
			MessageID: uuid.NewString(), Iteration: iteration, Content: "Finished", Scripted: scripted})
		testutil.FailErr(t, "settle output", err)
		_, err = st.Turns.SettleModelOutput(ctx, output)
		testutil.FailErr(t, "idempotent output settlement", err)
		return output
	}
	settle(first, 1, true)
	firstOutput := settle(first, 2, false)
	_, err = st.Turns.FinishTurn(ctx, first.Turn.ID, first.Attempt.ID, TurnStatusComplete, firstOutput.ID, "{}", "")
	testutil.FailErr(t, "finish first turn", err)
	stale := firstOutput
	stale.ID = uuid.NewString()
	stale.Iteration++
	if _, err := st.Turns.SettleModelOutput(ctx, stale); err == nil {
		t.Fatal("stale attempt committed a new output")
	}
	_, err = st.Turns.SettleModelOutput(ctx, firstOutput)
	testutil.FailErr(t, "settled output remains replayable after finalization", err)
	second, err := st.Turns.BeginTurn(ctx, TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginLoopWake, InputJSON: "{}"})
	testutil.FailErr(t, "begin host continuation", err)
	if err := st.Turns.AdmitModelResponse(ctx, sess.ID, first.Attempt.ID); err == nil {
		t.Fatal("old attempt admitted")
	}
	last := settle(second, 1, false)
	// Settlement of the final allowed response is valid; only another request fails.
	if err := st.Turns.AdmitModelResponse(ctx, sess.ID, second.Attempt.ID); !errors.Is(err, ErrModelResponseLimit) {
		t.Fatalf("next request = %v", err)
	}
	testutil.FailErr(t, "seal closeout", st.Turns.SealTurnCloseout(ctx, TurnCloseoutCommit{TurnID: second.Turn.ID, AttemptID: second.Attempt.ID, OutputID: last.ID, Message: &api.Message{ID: last.MessageID, Content: "Finished"}, CheckpointJSON: "{}"}))
	testutil.FailErr(t, "idempotent closeout", st.Turns.SealTurnCloseout(ctx, TurnCloseoutCommit{TurnID: second.Turn.ID, AttemptID: second.Attempt.ID, OutputID: last.ID, Message: &api.Message{ID: last.MessageID, Content: "Finished"}, CheckpointJSON: "{}"}))
	if err := st.Turns.SealTurnCloseout(ctx, TurnCloseoutCommit{TurnID: second.Turn.ID, AttemptID: second.Attempt.ID, OutputID: last.ID, Message: &api.Message{ID: last.MessageID, Content: "Changed"}, CheckpointJSON: "{}"}); err == nil {
		t.Fatal("sealed closeout changed")
	}
	if err := NewSQL(st.core.db).Turns.AdmitModelResponse(ctx, sess.ID, second.Attempt.ID); !errors.Is(err, ErrModelResponseLimit) {
		t.Fatalf("reopened allowance = %v", err)
	}

}

func TestCloseoutAuthorshipDoesNotFollowAReusedDraftSlot(t *testing.T) {
	for _, tc := range []struct {
		name     string
		message  api.Message
		scripted bool
		want     bool
	}{
		{name: "model", message: api.Message{ID: "slot"}, want: true},
		{name: "host reuses slot", message: api.Message{ID: "slot", Origin: api.MessageOriginHost}},
		{name: "host audit", message: api.Message{ID: "slot", Grounding: &api.CitationGrounding{HostAssembled: true}}},
		{name: "new host message", message: api.Message{ID: "replacement"}},
		{name: "preparation", message: api.Message{ID: "slot"}, scripted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := closeoutRecord(tc.message, "output", "slot", tc.scripted)
			if got.ModelAuthored != tc.want {
				t.Fatalf("model authored = %v", got.ModelAuthored)
			}
		})
	}
}

func TestSQLCloseoutSurvivesHostTurnAndClearsOnNewUserAdmission(t *testing.T) {
	st := openTurnSQLStore(t)
	ctx := t.Context()
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	begin := func(origin TurnOrigin) TurnExecution {
		t.Helper()
		turn, err := st.Turns.BeginTurn(ctx, TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: origin, InputJSON: "{}"})
		testutil.FailErr(t, "admit turn", err)
		return turn
	}
	first := begin(TurnOriginUser)
	output, err := st.Turns.SettleModelOutput(ctx, ModelOutput{ID: uuid.NewString(), TurnAttemptID: first.Attempt.ID, SessionID: sess.ID, Iteration: 1, MessageID: uuid.NewString(), Content: "Complete."})
	testutil.FailErr(t, "settle model output", err)
	testutil.FailErr(t, "seal final answer", st.Turns.SealTurnCloseout(ctx, TurnCloseoutCommit{TurnID: first.Turn.ID, AttemptID: first.Attempt.ID, OutputID: output.ID, Message: &api.Message{ID: output.MessageID, Content: "Complete."}, CheckpointJSON: "{}"}))
	_, err = st.Turns.FinishTurn(ctx, first.Turn.ID, first.Attempt.ID, TurnStatusComplete, output.ID, "{}", "")
	testutil.FailErr(t, "finish user turn", err)
	host := begin(TurnOriginLoopWake)
	_, err = st.Turns.FinishTurn(ctx, host.Turn.ID, host.Attempt.ID, TurnStatusComplete, "", "{}", "")
	testutil.FailErr(t, "finish host wake", err)
	var closeout string
	err = st.core.db.QueryRowContext(ctx, `SELECT COALESCE(closeout_attempt_id,'') FROM session_turn_heads WHERE session_id=?`, sess.ID).Scan(&closeout)
	testutil.FailErr(t, "read preserved closeout", err)
	if closeout != first.Attempt.ID {
		t.Fatalf("host wake changed closeout: %s", closeout)
	}
	begin(TurnOriginUser)
	err = st.core.db.QueryRowContext(ctx, `SELECT COALESCE(closeout_attempt_id,'') FROM session_turn_heads WHERE session_id=?`, sess.ID).Scan(&closeout)
	testutil.FailErr(t, "read new task", err)
	if closeout != "" {
		t.Fatal("new user task inherited old closeout")
	}
	var retained int
	testutil.FailErr(t, "read audit retention", st.core.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM turn_attempt_closeouts`).Scan(&retained))
	if retained != 1 {
		t.Fatal("new task deleted immutable closeout history")
	}
}

func TestSealedCloseoutRecoversWithoutRequeueingTheModel(t *testing.T) {

	st := openTurnSQLStore(t)

	ctx := t.Context()
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	submissionID := uuid.NewString()
	_, _, err = st.Submissions.PutPromptSubmission(ctx, PromptSubmission{ID: submissionID, SessionID: sess.ID, ProjectID: sess.ProjectID, InputDigest: "digest", InputJSON: "{}", Origin: PromptSubmissionOriginUser, SubmittedBy: sess.OwnerPersonID})
	testutil.FailErr(t, "submit prompt", err)
	_, claimed, err := st.Submissions.ClaimPromptSubmission(ctx, submissionID)
	testutil.FailErr(t, "claim prompt", err)
	if !claimed {
		t.Fatal("prompt not claimed")
	}
	turn, err := st.Turns.BeginTurn(ctx, TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser, InputJSON: "{}", SubmissionIDs: []string{submissionID}})
	testutil.FailErr(t, "begin turn", err)
	output, err := st.Turns.SettleModelOutput(ctx, ModelOutput{ID: uuid.NewString(), TurnAttemptID: turn.Attempt.ID, SessionID: sess.ID, Iteration: 1, MessageID: uuid.NewString(), Content: "Complete."})
	testutil.FailErr(t, "settle model output", err)
	response := promptresult.Result{MessageID: output.MessageID}
	checkpoint, err := json.Marshal(map[string]any{"final_output_id": output.ID, "result": response})
	testutil.FailErr(t, "encode finalizing checkpoint", err)
	commit := TurnCloseoutCommit{TurnID: turn.Turn.ID, AttemptID: turn.Attempt.ID, OutputID: output.ID,
		Message: &api.Message{ID: output.MessageID, Content: output.Content, Visibility: api.MessageVisibilityTranscript}, CheckpointJSON: "["}
	if err := st.Turns.SealTurnCloseout(ctx, commit); err == nil {
		t.Fatal("invalid checkpoint committed")
	}
	commit.CheckpointJSON = string(checkpoint)
	testutil.FailErr(t, "seal closeout and recovery checkpoint", st.Turns.SealTurnCloseout(ctx, commit))
	recovered, err := st.Turns.RecoverTurns(ctx)
	testutil.FailErr(t, "recover without normal turn finalization", err)
	if len(recovered) != 0 {
		t.Fatalf("completed output requeued: %+v", recovered)
	}
	submission, err := st.Submissions.GetPromptSubmission(ctx, submissionID)
	testutil.FailErr(t, "read recovered submission", err)
	if submission.Status != PromptSubmissionComplete {
		t.Fatalf("submission status=%s", submission.Status)
	}
	var got promptresult.Result
	testutil.FailErr(t, "read recovered handoff", json.Unmarshal([]byte(submission.ResultJSON), &got))
	if got.MessageID != response.MessageID {
		t.Fatalf("recovered response=%+v want=%+v", got, response)
	}
	queued, err := st.Submissions.RecoverPromptSubmissions(ctx)
	testutil.FailErr(t, "recover prompt queue", err)
	if len(queued) != 0 {
		t.Fatalf("completed prompt requeued: %v", queued)
	}

}

func TestCloseoutRollsBackWhenFinalizingCheckpointLosesItsClaim(t *testing.T) {
	st := openTurnSQLStore(t)
	ctx := t.Context()
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	turn, err := st.Turns.BeginTurn(ctx, TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser, InputJSON: "{}"})
	testutil.FailErr(t, "begin turn", err)
	_, err = st.core.db.ExecContext(ctx, "UPDATE turn_attempts SET status='interrupted' WHERE id=?", turn.Attempt.ID)
	testutil.FailErr(t, "invalidate attempt claim", err)
	err = st.Turns.SealTurnCloseout(ctx, TurnCloseoutCommit{TurnID: turn.Turn.ID, AttemptID: turn.Attempt.ID, Message: &api.Message{ID: "message", Content: "Complete."}, CheckpointJSON: "{}"})
	if err == nil {
		t.Fatal("closeout committed after losing its finalizing claim")
	}
	var records, heads int
	testutil.FailErr(t, "read closeout records", st.core.db.QueryRowContext(ctx, "SELECT count(*) FROM turn_attempt_closeouts WHERE turn_attempt_id=?", turn.Attempt.ID).Scan(&records))
	testutil.FailErr(t, "read closeout head", st.core.db.QueryRowContext(ctx, "SELECT count(*) FROM session_turn_heads WHERE session_id=? AND closeout_attempt_id IS NOT NULL", sess.ID).Scan(&heads))
	if records != 0 || heads != 0 {
		t.Fatalf("partial closeout committed: records=%d heads=%d", records, heads)
	}
}

func TestSettleModelOutputIterationCollisionReturnsTypedError(t *testing.T) {
	if got := (*ModelOutputIterationCollisionError)(nil).Error(); got != ErrModelOutputIterationCollision.Error() {
		t.Fatalf("nil collision error = %q want %q", got, ErrModelOutputIterationCollision.Error())
	}

	st := openTurnSQLStore(t)

	ctx := t.Context()
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	turn, err := st.Turns.BeginTurn(ctx, TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser, InputJSON: "{}"})
	testutil.FailErr(t, "begin turn", err)

	emptySeed, err := st.Turns.SettledModelOutputIteration(ctx, "")
	testutil.FailErr(t, "read empty attempt iteration", err)
	if emptySeed != 0 {
		t.Fatalf("empty attempt iteration = %d want 0", emptySeed)
	}
	initialSeed, err := st.Turns.SettledModelOutputIteration(ctx, turn.Attempt.ID)
	testutil.FailErr(t, "read initial attempt iteration", err)
	if initialSeed != 0 {
		t.Fatalf("initial attempt iteration = %d want 0", initialSeed)
	}

	first, err := st.Turns.SettleModelOutput(ctx, ModelOutput{
		ID: uuid.NewString(), TurnAttemptID: turn.Attempt.ID, SessionID: sess.ID,
		Iteration: 1, MessageID: uuid.NewString(), Content: "First output.",
	})
	testutil.FailErr(t, "settle iteration 1", err)
	_, err = st.Turns.SettleModelOutput(ctx, first)
	testutil.FailErr(t, "replay identical iteration 1 output", err)

	afterFirst, err := st.Turns.SettledModelOutputIteration(ctx, turn.Attempt.ID)
	testutil.FailErr(t, "read settled iteration after first output", err)
	if afterFirst != 1 {
		t.Fatalf("settled iteration = %d want 1", afterFirst)
	}

	_, err = st.Turns.SettleModelOutput(ctx, ModelOutput{
		ID: uuid.NewString(), TurnAttemptID: turn.Attempt.ID, SessionID: sess.ID,
		Iteration: 1, MessageID: uuid.NewString(), Content: "Duplicate iteration 1 output.",
	})
	if !errors.Is(err, ErrModelOutputIterationCollision) {
		t.Fatalf("collision error = %v, want errors.Is(_, ErrModelOutputIterationCollision)", err)
	}
	var collision *ModelOutputIterationCollisionError
	if !errors.As(err, &collision) {
		t.Fatalf("collision error = %T (%v), want *ModelOutputIterationCollisionError", err, err)
	}
	if collision.TurnAttemptID != turn.Attempt.ID || collision.Iteration != 1 {
		t.Fatalf("collision = %+v, want TurnAttemptID=%s Iteration=1", collision, turn.Attempt.ID)
	}
	if collision.Error() == "" {
		t.Fatal("collision error string is empty")
	}

	_, err = st.Turns.SettleModelOutput(ctx, ModelOutput{
		ID: uuid.NewString(), TurnAttemptID: turn.Attempt.ID, SessionID: sess.ID,
		Iteration: 3, MessageID: uuid.NewString(), Content: "Third output.",
	})
	testutil.FailErr(t, "settle iteration 3", err)
	afterThird, err := st.Turns.SettledModelOutputIteration(ctx, turn.Attempt.ID)
	testutil.FailErr(t, "read settled iteration after third output", err)
	if afterThird != 3 {
		t.Fatalf("settled iteration = %d want 3", afterThird)
	}
}

func TestResponseProvenanceImmutableAtSettlementAndAcrossRestart(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "provenance.db")
	sqlDB, err := db.Open(dbPath)
	testutil.FailErr(t, "open db", err)
	testdbseed.InsertProject(t, sqlDB, testdbseed.DefaultProjectID)
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	st := NewSQL(sqlDB)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	turn, err := st.Turns.BeginTurn(ctx, TurnStart{
		SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser, InputJSON: "{}",
	})
	testutil.FailErr(t, "begin turn", err)

	out1 := ModelOutput{
		ID:            uuid.NewString(),
		TurnAttemptID: turn.Attempt.ID,
		SessionID:     sess.ID,
		Iteration:     1,
		MessageID:     "resp-1",
		RequestID:     "req-1",
		Content:       "Answer 1",
	}
	committed, err := st.Turns.SettleModelOutput(ctx, out1)
	testutil.FailErr(t, "settle output 1", err)

	// 1. Identical replay succeeds idempotently.
	_, err = st.Turns.SettleModelOutput(ctx, committed)
	testutil.FailErr(t, "identical replay of output 1", err)

	// 2. Conflicting replay with same output/message but different RequestID is rejected.
	conflictReq := committed
	conflictReq.RequestID = "req-2"
	if _, err := st.Turns.SettleModelOutput(ctx, conflictReq); !errors.Is(err, ErrResponseProvenanceConflict) {
		t.Fatalf("replay with conflicting RequestID = %v, want ErrResponseProvenanceConflict", err)
	}
	if got, err := LookupCommittedResponseForRequest(ctx, sqlDB, sess.ID, "req-2"); err != nil || got != "" {
		t.Fatalf("conflicting req-2 lookup = (%q, %v), want empty", got, err)
	}

	// 3. Conflicting settlement with same RequestID but different MessageID is rejected.
	conflictResp := ModelOutput{
		ID:            uuid.NewString(),
		TurnAttemptID: turn.Attempt.ID,
		SessionID:     sess.ID,
		Iteration:     2,
		MessageID:     "resp-2",
		RequestID:     "req-1",
		Content:       "Answer 2",
	}
	if _, err := st.Turns.SettleModelOutput(ctx, conflictResp); !errors.Is(err, ErrResponseProvenanceConflict) {
		t.Fatalf("settlement reusing RequestID for different response = %v, want ErrResponseProvenanceConflict", err)
	}

	// 4. Subsequent RecordResponseProvenance cannot overwrite either direction.
	if err := RecordResponseProvenance(ctx, sqlDB, sess.ID, "req-1", "resp-2"); !errors.Is(err, ErrResponseProvenanceConflict) {
		t.Fatalf("overwrite req->resp = %v, want ErrResponseProvenanceConflict", err)
	}
	if err := RecordResponseProvenance(ctx, sqlDB, sess.ID, "req-2", "resp-1"); !errors.Is(err, ErrResponseProvenanceConflict) {
		t.Fatalf("overwrite resp->req = %v, want ErrResponseProvenanceConflict", err)
	}
	testutil.FailErr(t, "identical RecordResponseProvenance replay", RecordResponseProvenance(ctx, sqlDB, sess.ID, "req-1", "resp-1"))

	// 5. Reopen SQLite DB to verify persistence across process restart.
	testutil.FailErr(t, "close db", sqlDB.Close())
	reopened, err := db.Open(dbPath)
	testutil.FailErr(t, "reopen db", err)
	defer func() { _ = reopened.Close() }()

	got, err := LookupCommittedResponseForRequest(ctx, reopened, sess.ID, "req-1")
	testutil.FailErr(t, "lookup after restart", err)
	if got != "resp-1" {
		t.Fatalf("lookup req-1 after restart = %q, want resp-1", got)
	}
	if got2, err := LookupCommittedResponseForRequest(ctx, reopened, sess.ID, "req-2"); err != nil || got2 != "" {
		t.Fatalf("lookup req-2 after restart = (%q, %v), want empty", got2, err)
	}

	// 6. Session cleanup removes both forward and reverse keys.
	testutil.FailErr(t, "forget provenance", ForgetSessionResponseProvenance(ctx, reopened, sess.ID))
	if gotAfter, err := LookupCommittedResponseForRequest(ctx, reopened, sess.ID, "req-1"); err != nil || gotAfter != "" {
		t.Fatalf("lookup after forget = (%q, %v), want empty", gotAfter, err)
	}
}

func TestResponseProvenanceCleanupIsolationAndRollback(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "provenance-cleanup.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	st := NewSQL(sqlDB)

	type sessionCase struct {
		sid, reqID, respID string
	}
	cases := []sessionCase{
		{sid: "sess_a", reqID: "req-a", respID: "resp-a"},
		{sid: "sessXa", reqID: "req-xa", respID: "resp-xa"},
		{sid: "SESS_A", reqID: "req-upper", respID: "resp-upper"},
		{sid: "sess_a_child", reqID: "req-child", respID: "resp-child"},
		{sid: "sess%1", reqID: "req-pct", respID: "resp-pct"},
		{sid: "sess11", reqID: "req-11", respID: "resp-11"},
		{sid: "sess:a", reqID: "1", respID: "resp-colon"},
		{sid: "sess", reqID: "a:1", respID: "resp-plain"},
	}
	for _, tc := range cases {
		testdbseed.InsertSession(t, sqlDB, tc.sid, testdbseed.DefaultProjectID)
		turn, err := st.Turns.BeginTurn(ctx, TurnStart{
			SessionID: tc.sid, ProjectID: testdbseed.DefaultProjectID, Origin: TurnOriginUser, InputJSON: "{}",
		})
		testutil.FailErr(t, "begin turn "+tc.sid, err)
		_, err = st.Turns.SettleModelOutput(ctx, ModelOutput{
			ID: uuid.NewString(), TurnAttemptID: turn.Attempt.ID, SessionID: tc.sid,
			Iteration: 1, MessageID: tc.respID, RequestID: tc.reqID, Content: "ok",
		})
		testutil.FailErr(t, "settle "+tc.sid, err)
	}

	// 1. Partial delete failure on the reverse key rolls back the forward delete atomically.
	_, err := sqlDB.ExecContext(ctx, `
		CREATE TRIGGER fail_resp_provenance_del BEFORE DELETE ON store_meta
		WHEN substr(old.key, 1, length('model_response_provenance:resp:')) = 'model_response_provenance:resp:'
		BEGIN SELECT RAISE(ABORT, 'simulated reverse delete failure'); END;`)
	testutil.FailErr(t, "install reverse delete failure trigger", err)
	if err := ForgetSessionResponseProvenance(ctx, sqlDB, "sess_a"); err == nil {
		t.Fatal("ForgetSessionResponseProvenance succeeded despite reverse delete failure")
	}
	_, err = sqlDB.ExecContext(ctx, `DROP TRIGGER fail_resp_provenance_del`)
	testutil.FailErr(t, "drop reverse delete failure trigger", err)

	// Both forward and reverse bindings for sess_a must still be intact after rollback.
	if got, err := LookupCommittedResponseForRequest(ctx, sqlDB, "sess_a", "req-a"); err != nil || got != "resp-a" {
		t.Fatalf("after rollback lookup sess_a = (%q, %v), want resp-a", got, err)
	}
	if err := RecordResponseProvenance(ctx, sqlDB, "sess_a", "req-conflict", "resp-a"); !errors.Is(err, ErrResponseProvenanceConflict) {
		t.Fatalf("after rollback reverse immutability = %v, want ErrResponseProvenanceConflict", err)
	}

	// 2. Forgetting sess_a, sess%1, and sess leaves every wildcard, case, prefix, and delimiter neighbor intact.
	for _, target := range []string{"sess_a", "sess%1", "sess"} {
		testutil.FailErr(t, "forget "+target, ForgetSessionResponseProvenance(ctx, sqlDB, target))
	}
	removed := map[string]bool{"sess_a": true, "sess%1": true, "sess": true}
	for _, tc := range cases {
		got, err := LookupCommittedResponseForRequest(ctx, sqlDB, tc.sid, tc.reqID)
		testutil.FailErr(t, "lookup "+tc.sid, err)
		if removed[tc.sid] {
			if got != "" {
				t.Fatalf("forgotten session %q still resolved to %q", tc.sid, got)
			}
			continue
		}
		if got != tc.respID {
			t.Fatalf("sibling session %q lost provenance: got %q, want %q", tc.sid, got, tc.respID)
		}
		if err := RecordResponseProvenance(ctx, sqlDB, tc.sid, "req-reassign", tc.respID); !errors.Is(err, ErrResponseProvenanceConflict) {
			t.Fatalf("sibling session %q lost reverse immutability: %v", tc.sid, err)
		}
	}
}
