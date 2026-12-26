package store

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerPresentationOwnership(t *testing.T) {
	for _, batch := range []bool{false, true} {
		name := "notice"
		if batch {
			name = "batch"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			st := openTurnSQLStore(t)
			st.SetEventOutbox(eventoutbox.New(st.DB(), events.NewMemoryHub()), &events.Publisher{})
			exec := func(query string, args ...any) {
				t.Helper()
				_, err := st.DB().ExecContext(ctx, query, args...)
				testutil.FailErr(t, "arrange durable ownership", err)
			}
			parent := func() string {
				sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
				testutil.FailErr(t, "create parent", err)
				return sess.ID
			}
			session := parent()
			result := func(owner string) api.WorkerResultRef {
				ref := api.WorkerResultRef{JobID: uuid.NewString(), ResultID: uuid.NewString(), Attempt: 2}
				exec(`INSERT INTO worker_jobs(id,project_id,parent_session_id,agent_type,status,prompt,brief,created_at)
 VALUES(?,?,?,'researcher','complete','read','inspect',CURRENT_TIMESTAMP)`, ref.JobID, testdbseed.DefaultProjectID, owner)
				for i, status := range []string{"suspended", "succeeded"} {
					id := uuid.NewString()
					exec(`INSERT INTO worker_attempts(id,worker_job_id,attempt,claim_token,status,started_at)
 VALUES(?,?,?,?,?,CURRENT_TIMESTAMP)`, id, ref.JobID, i+1, uuid.NewString(), status)
					if i+1 == ref.Attempt {
						exec(`INSERT INTO worker_results(id,worker_job_id,worker_attempt_id,status,created_at)
 VALUES(?,?,?,'complete',CURRENT_TIMESTAMP)`, ref.ResultID, ref.JobID, id)
					}
				}
				return ref
			}
			own, omitted, foreign := result(session), result(session), result(parent())
			historical, late := result(session), result(session)
			claim := func(ref api.WorkerResultRef) await.WorkerClaim {
				return await.WorkerClaim{JobID: ref.JobID, Attempt: ref.Attempt}
			}
			stale := omitted
			stale.Attempt--
			lease := uuid.NewString()
			winner, err := json.Marshal(await.Condition{Kind: await.AllWorkersIdle})
			testutil.FailErr(t, "encode winner", err)
			exec(`INSERT INTO wait_leases(id,session_id,project_id,tool_call_id,profile_id,status,until_complete,conditions_json,winner_json,created_at,updated_at,resume_delivered_at)
 VALUES(?,?,?,'wait','profile','resolved',1,'[]',?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, lease, session, testdbseed.DefaultProjectID, string(winner))
			_, _, err = st.Submissions.PutPromptSubmission(ctx, PromptSubmission{ID: lease, SessionID: session, ProjectID: testdbseed.DefaultProjectID, InputDigest: "wake", InputJSON: "{}", Origin: PromptSubmissionOriginLoopWake})
			testutil.FailErr(t, "admit lease", err)
			execution, err := st.Turns.BeginTurn(ctx, TurnStart{SessionID: session, ProjectID: testdbseed.DefaultProjectID, Origin: TurnOriginLoopWake, InputJSON: "{}", SubmissionIDs: []string{lease}})
			testutil.FailErr(t, "begin turn", err)
			check := func(ref api.WorkerResultRef, attempt int, presented bool) {
				t.Helper()
				got, seen, err := NewSQL(st.core.db).WorkerPresentation(ctx, session, ref.JobID)
				if err != nil || got != attempt || seen != presented {
					t.Fatalf("durable ownership (%d,%v,%v), want (%d,%v)", got, seen, err, attempt, presented)
				}
			}
			stageWorkerPresentationNotice(t, st, session, foreign, ErrWorkerNoticeObsolete)
			stageWorkerPresentationNotice(t, st, session, stale, ErrWorkerNoticeObsolete)
			first := stageWorkerPresentationNotice(t, st, session, own, nil)
			stageWorkerPresentationNotice(t, st, session, own, ErrWorkerNoticeObsolete)
			check(own, 2, false)
			output := func(iter int) ModelOutput {
				return ModelOutput{ID: uuid.NewString(), TurnAttemptID: execution.Attempt.ID, SessionID: session, Iteration: iter, MessageID: uuid.NewString(), Content: "response"}
			}
			settle := func(out ModelOutput, want error) ModelOutput {
				t.Helper()
				committed, err := st.Turns.SettleModelOutput(ctx, out)
				if !errors.Is(err, want) {
					t.Fatalf("settle: got %v want %v", err, want)
				}
				return committed
			}
			empty := output(1)
			empty.ResumeLease = uuid.NewString()
			empty.WorkerResults = []api.WorkerResultRef{own}
			empty.WorkerClaims = await.BatchClaims{claim(own): {}}
			settle(empty, nil)
			changed := empty
			changed.WorkerNotices = []string{first}
			settle(changed, errPresentationConflict)
			check(own, 2, false)
			testutil.FailErr(t, "project reply", st.Transcript.AppendMessages(ctx, session, api.Message{ID: empty.MessageID, Role: api.MessageRoleAssistant, Content: empty.Content}))
			shown := output(2)
			if batch {
				shown.WorkerResults = []api.WorkerResultRef{historical, foreign, own, omitted, own, late}
				shown.WorkerClaims = await.BatchClaims{claim(foreign): {}, claim(own): {}, claim(stale): {}}
				shown.ResumeLease = lease
			} else {
				next := stageWorkerPresentationNotice(t, st, session, own, nil)
				history, err := st.Transcript.GetMessages(ctx, session)
				testutil.FailErr(t, "reopen transcript", err)
				shown.WorkerNotices = workercompletion.CurrentWorkerNotices(history)
				shown.ResumeLease = lease
				shown.WorkerResults = []api.WorkerResultRef{own}
				shown.WorkerClaims = await.BatchClaims{claim(own): {}}
				if !slices.Equal(shown.WorkerNotices, []string{next}) {
					t.Fatalf("restaging retained historical or duplicate kick: %v", shown.WorkerNotices)
				}
			}
			exec(`CREATE TRIGGER fail_presentation BEFORE INSERT ON worker_result_presentations BEGIN SELECT RAISE(ABORT,'fault'); END`)
			if _, err := st.Turns.SettleModelOutput(ctx, shown); err == nil {
				t.Fatal("failed presentation committed output")
			}
			check(own, 2, false)
			exec("DROP TRIGGER fail_presentation")
			iteration, err := st.Turns.SettledModelOutputIteration(ctx, execution.Attempt.ID)
			if err != nil || iteration != 1 {
				t.Fatalf("partial commit (%d, %v)", iteration, err)
			}
			committed := settle(shown, nil)
			check(own, 2, true)
			check(omitted, 2, false)
			check(foreign, 0, false)
			check(historical, 2, false)
			check(late, 2, false)
			if !batch && len(committed.WorkerResults) != 0 {
				t.Fatal("own notice acquired batch credit")
			}
			if batch && !slices.Equal(committed.WorkerResults, []api.WorkerResultRef{own}) {
				t.Fatalf("settled batch = %+v", committed.WorkerResults)
			}
			committed.WorkerClaims = nil
			if len(settle(committed, nil).WorkerResults) != 0 {
				t.Fatal("retired ticket resurrected on replay")
			}
			removed := committed
			removed.WorkerResults = nil
			removed.WorkerNotices = nil
			settle(removed, errPresentationConflict)
			stageWorkerPresentationNotice(t, st, session, own, ErrWorkerNoticeObsolete)
			repeated := output(3)
			repeated.ResumeLease = lease
			repeated.WorkerResults = []api.WorkerResultRef{own}
			repeated.WorkerClaims = await.BatchClaims{claim(own): {}}
			if len(settle(repeated, nil).WorkerResults) != 0 {
				t.Fatal("history presented twice")
			}
			exec("DELETE FROM worker_attempts WHERE worker_job_id=?", own.JobID)
			exec("DELETE FROM wait_leases WHERE id=?", lease)
			exec("DELETE FROM messages WHERE session_id=? AND kind=?", session, string(api.MessageKindHostKick))
			check(own, 0, true)
			if len(settle(committed, nil).WorkerResults) != 0 {
				t.Fatal("pruned route retired a new ticket")
			}
			exec("DELETE FROM model_outputs WHERE id=?", shown.ID)
			check(own, 0, true)
			exec("DELETE FROM worker_jobs WHERE id=?", own.JobID)
			check(own, 0, false)
		})
	}
}

func stageWorkerPresentationNotice(t *testing.T, st *Repositories, session string, ref api.WorkerResultRef, want error) string {
	t.Helper()
	ctx := t.Context()
	countRows := func(query string, args ...any) int {
		t.Helper()
		var count int
		testutil.FailErr(t, "count rows", st.DB().QueryRowContext(ctx, query, args...).Scan(&count))
		return count
	}
	id := uuid.NewString()
	beforeMsgs := countRows("SELECT COUNT(*) FROM messages WHERE session_id = ?", session)
	beforeOutbox := countRows("SELECT COUNT(*) FROM event_outbox")
	saved, err := st.Transcript.AppendWorkerNotice(ctx, session, api.Message{ID: id, Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Kind: api.MessageKindHostKick, Content: "notice", ContentParts: []api.MessageContentPart{{Origin: api.MessageOriginHost, Source: api.ContentSourceWorkerResultData, Authority: api.ContentAuthorityNone, Content: "notice"}}}, ref)
	if !errors.Is(err, want) {
		t.Fatalf("stage: got %v want %v", err, want)
	}
	afterMsgs := countRows("SELECT COUNT(*) FROM messages WHERE session_id = ?", session)
	afterOutbox := countRows("SELECT COUNT(*) FROM event_outbox")
	if want != nil {
		if saved.ID != "" {
			t.Fatalf("rejected notice returned message identity %q", saved.ID)
		}
		if _, getErr := st.Transcript.GetMessage(ctx, session, id); !errors.Is(getErr, ErrMessageNotFound) {
			t.Fatalf("rejected notice left transcript row: %v", getErr)
		}
		if afterMsgs != beforeMsgs || afterOutbox != beforeOutbox {
			t.Fatalf("rejected notice mutated state: messages %d->%d outbox %d->%d", beforeMsgs, afterMsgs, beforeOutbox, afterOutbox)
		}
		return id
	}
	if saved.ID != id || saved.Seq <= 0 || saved.Ord <= 0 {
		t.Fatalf("accepted notice returned incomplete identity: id=%q seq=%d ord=%d want id=%q", saved.ID, saved.Seq, saved.Ord, id)
	}
	persisted, getErr := st.Transcript.GetMessage(ctx, session, saved.ID)
	testutil.FailErr(t, "read persisted notice", getErr)
	if persisted.ID != saved.ID || persisted.Seq != saved.Seq || persisted.Ord != saved.Ord {
		t.Fatalf("returned notice (%q,%d,%d) != persisted (%q,%d,%d)", saved.ID, saved.Seq, saved.Ord, persisted.ID, persisted.Seq, persisted.Ord)
	}
	if afterMsgs != beforeMsgs+1 || afterOutbox != beforeOutbox+1 {
		t.Fatalf("accepted notice counts: messages %d->%d outbox %d->%d", beforeMsgs, afterMsgs, beforeOutbox, afterOutbox)
	}
	return saved.ID
}

func TestWorkerPresentationSummaryStandingInHistory(t *testing.T) {
	ctx := t.Context()
	st := openTurnSQLStore(t)
	st.SetEventOutbox(eventoutbox.New(st.DB(), events.NewMemoryHub()), &events.Publisher{})
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	foreignSess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create foreign session", err)

	seedResult := func(owner string) api.WorkerResultRef {
		ref := api.WorkerResultRef{JobID: uuid.NewString(), ResultID: uuid.NewString(), Attempt: 1}
		_, err := st.DB().ExecContext(ctx, `INSERT INTO worker_jobs(id,project_id,parent_session_id,agent_type,status,prompt,brief,created_at)
 VALUES(?,?,?,'implementer','complete','edit','edit',CURRENT_TIMESTAMP)`, ref.JobID, testdbseed.DefaultProjectID, owner)
		testutil.FailErr(t, "insert worker_job", err)
		attemptID := uuid.NewString()
		_, err = st.DB().ExecContext(ctx, `INSERT INTO worker_attempts(id,worker_job_id,attempt,claim_token,status,started_at)
 VALUES(?,?,1,?,'succeeded',CURRENT_TIMESTAMP)`, attemptID, ref.JobID, uuid.NewString())
		testutil.FailErr(t, "insert worker_attempt", err)
		_, err = st.DB().ExecContext(ctx, `INSERT INTO worker_results(id,worker_job_id,worker_attempt_id,status,created_at)
 VALUES(?,?,?,'complete',CURRENT_TIMESTAMP)`, ref.ResultID, ref.JobID, attemptID)
		testutil.FailErr(t, "insert worker_result", err)
		return ref
	}

	own := seedResult(sess.ID)
	foreign := seedResult(foreignSess.ID)
	sumID := uuid.NewString()
	dupSumID := uuid.NewString()
	emptySumID := uuid.NewString()
	missingSumID := uuid.NewString()
	mismatchSumID := uuid.NewString()
	foreignSumID := uuid.NewString()
	appendSummary := func(sessionID, msgID, workerID, resultHandle string) {
		t.Helper()
		testutil.FailErr(t, "append summary", st.Transcript.AppendMessages(ctx, sessionID, api.Message{
			ID:      msgID,
			Role:    api.MessageRoleTool,
			Content: "summary",
			WorkerSummary: &api.WorkerSummaryMeta{
				WorkerID:     workerID,
				ResultHandle: resultHandle,
				Status:       api.WorkerSummaryStatusOpen,
				AgentType:    "implementer",
			},
		}))
	}
	appendSummary(sess.ID, sumID, own.JobID, own.ResultID)
	appendSummary(sess.ID, dupSumID, own.JobID, own.ResultID)
	appendSummary(sess.ID, emptySumID, own.JobID, "")
	appendSummary(sess.ID, missingSumID, own.JobID, "missing-handle")
	appendSummary(sess.ID, mismatchSumID, "wrong-job", own.ResultID)
	appendSummary(foreignSess.ID, foreignSumID, foreign.JobID, foreign.ResultID)
	// User writes next after the summary (no notice, no wait lease).
	testutil.FailErr(t, "append user message", st.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID:      uuid.NewString(),
		Role:    api.MessageRoleUser,
		Content: "continue",
	}))
	history, err := st.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read history", err)
	summaries := workercompletion.CurrentWorkerSummaries(history)
	if !slices.Contains(summaries, sumID) {
		t.Fatalf("CurrentWorkerSummaries = %v, want %s", summaries, sumID)
	}

	execTurn, err := st.Turns.BeginTurn(ctx, TurnStart{
		SessionID: sess.ID,
		ProjectID: testdbseed.DefaultProjectID,
		Origin:    TurnOriginUser,
		InputJSON: "{}",
	})
	testutil.FailErr(t, "begin turn", err)

	out := ModelOutput{
		ID:              uuid.NewString(),
		TurnAttemptID:   execTurn.Attempt.ID,
		SessionID:       sess.ID,
		Iteration:       1,
		MessageID:       uuid.NewString(),
		Content:         "reply",
		WorkerSummaries: []string{sumID, dupSumID, emptySumID, missingSumID, mismatchSumID, foreignSumID},
	}
	committed, err := st.Turns.SettleModelOutput(ctx, out)
	testutil.FailErr(t, "settle summary output", err)
	if len(committed.WorkerResults) != 0 {
		t.Fatalf("summary route must not acquire batch credit: %+v", committed.WorkerResults)
	}
	if _, seen, err := NewSQL(st.core.db).WorkerPresentation(ctx, sess.ID, own.JobID); err != nil || !seen {
		t.Fatalf("own presentation = (%v, %v), want true", seen, err)
	}
	if _, seen, err := NewSQL(st.core.db).WorkerPresentation(ctx, foreignSess.ID, foreign.JobID); err != nil || seen {
		t.Fatalf("foreign presentation = (%v, %v), want false", seen, err)
	}
	// A subsequent output referencing the already-presented summary skips re-inserting it.
	second := ModelOutput{
		ID:              uuid.NewString(),
		TurnAttemptID:   execTurn.Attempt.ID,
		SessionID:       sess.ID,
		Iteration:       2,
		MessageID:       uuid.NewString(),
		Content:         "follow-up",
		WorkerSummaries: []string{sumID},
	}
	if _, err := st.Turns.SettleModelOutput(ctx, second); err != nil {
		t.Fatalf("second output with already-presented summary failed: %v", err)
	}
	// Replay succeeds even after transcript pruning, while dropping WorkerSummaries fails.
	_, err = st.DB().ExecContext(ctx, `DELETE FROM messages WHERE id IN (?, ?)`, sumID, dupSumID)
	testutil.FailErr(t, "prune summary message", err)
	if _, err := st.Turns.SettleModelOutput(ctx, out); err != nil {
		t.Fatalf("replay after pruning failed: %v", err)
	}
	conflict := out
	conflict.WorkerSummaries = nil
	if _, err := st.Turns.SettleModelOutput(ctx, conflict); !errors.Is(err, errPresentationConflict) {
		t.Fatalf("conflicting replay err = %v, want errPresentationConflict", err)
	}
}
