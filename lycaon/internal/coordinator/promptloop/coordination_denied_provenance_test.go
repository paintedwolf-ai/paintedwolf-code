package promptloop

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type scriptedStreamLLM struct {
	dispatched []modelcall.CompletionRequest
	reply      string
}

func (s *scriptedStreamLLM) Complete(_ context.Context, _ modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return &modelcall.Completion{Content: s.reply, FinishReason: "stop"}, nil
}

func (s *scriptedStreamLLM) Stream(_ context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	s.dispatched = append(s.dispatched, req)
	ch := make(chan modelcall.StreamChunk, 2)
	ch <- modelcall.StreamChunk{Content: s.reply}
	ch <- modelcall.StreamChunk{Done: true, FinishReason: "stop"}
	close(ch)
	return ch, nil
}

func TestPromptLoopDispatchBindingAndResponseCommitProvenance(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "promptloop-coord-denied.db")
	testdbseed.InsertSession(t, sqlDB, "coord-pl", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, sqlDB, "child-pl", "coord-pl")
	records := workerrecords.New(sqlDB)
	coord := workerrecords.Actor{SessionID: "coord-pl", Role: workerrecords.RoleCoordinator, PrincipalID: "coord-pl"}
	w, err := records.CreateWorker(ctx, coord, workerrecords.Op{ID: "w1"}, workerrecords.WorkerSpec{
		Name: "w-pl", ChildSessionID: "child-pl", AgentType: "implementer", ScopeMode: "read",
	})
	testutil.FailErr(t, "create worker", err)
	_, err = sqlDB.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-pl', ?, 'coord-pl', 'child-pl', 'implementer', 'running', 'p', 'b', '2026-12-22T00:00:00Z')`, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "insert job", err)
	_, err = records.StartRound(ctx, coord, workerrecords.Op{ID: "r1"}, w.WorkerID, workerrecords.RoundStart{
		JobID: "job-pl", ExecutionTarget: "local", Instruction: "work",
	})
	testutil.FailErr(t, "start round", err)

	spoolDir := t.TempDir()
	newTracker := func() *workerops.CoordinationDeniedTracker {
		return &workerops.CoordinationDeniedTracker{
			DB:       sqlDB,
			SpoolDir: spoolDir,
			Reader:   workerops.Reader{Records: records},
			CheckRuleDenial: func(context.Context, string, string, string, string) (*workeradmission.CoordinationRuleDenial, error) {
				return &workeradmission.CoordinationRuleDenial{
					Category: "records", Pattern: "coordination",
					UnitID: "approvals/rules/deny-coord", Scope: "project",
				}, nil
			},
		}
	}
	sess := &api.Session{ID: "coord-pl", ProjectID: testdbseed.DefaultProjectID, AgentType: "coordinator"}
	tracker := newTracker()
	testutil.FailErr(t, "ObserveDenial", tracker.ObserveDenial(ctx, sess.ProjectID, sess.ID))
	snap0, err := tracker.Snapshot(ctx, sess.ID)
	testutil.FailErr(t, "snapshot initial", err)
	if len(snap0.Pending) != 1 {
		t.Fatalf("initial pending = %+v, want 1", snap0.Pending)
	}
	occ1 := snap0.Pending[0].ID

	var ordSeq int64
	persistMsg := func(ctx context.Context, sessionID string, msgs ...api.Message) error {
		for _, m := range msgs {
			ordSeq++
			entryID := "entry-" + m.ID
			testdbseed.InsertSessionEntry(t, sqlDB, entryID, sessionID, ordSeq)
			_, err := sqlDB.ExecContext(ctx, `
				INSERT INTO messages (id, entry_id, session_id, role, content, origin, authority, trust_tier, ts)
				VALUES (?, ?, ?, 'assistant', ?, 'model', 'none', 'trusted', '2026-12-22T00:00:00Z')`,
				m.ID, entryID, sessionID, m.Content)
			if err != nil {
				return err
			}
		}
		return nil
	}
	updateMsg := func(ctx context.Context, sessionID, messageID string, msg api.Message) error {
		_, err := sqlDB.ExecContext(ctx, `UPDATE messages SET content = ? WHERE id = ? AND session_id = ?`, msg.Content, messageID, sessionID)
		return err
	}

	// 1. Assembly renders the notice, but FitRequest omits it before final dispatch ->
	//    nothing is bound at dispatch, response commits, and occ1 remains pending.
	llm1 := &scriptedStreamLLM{reply: "first reply without notice"}
	loopOmit := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return append(append([]api.Message(nil), history...), api.Message{
					ID: inject.CoordinationDeniedMessageID(occ1), Role: api.MessageRoleSystem,
					Content: "coordination denied", Origin: api.MessageOriginHost,
					Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
				}), nil
			},
			ContextSurfaceDeps: ContextSurfaceDeps{
				BindDispatchedCoordinationDenied:          tracker.BindCoordinationDeniedRequest,
				RecordCommittedCoordinationDeniedResponse: tracker.RecordCoordinationDeniedResponse,
				CommitDispatchedCoordinationDenied:        tracker.CommitCoordinationDenied,
			},
		},
		Model: ModelDeps{
			LLM: llm1,
			FitRequest: func(_ context.Context, _ *api.Session, _ []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
				req.Messages = stripCoordinationDeniedMessage(req.Messages, occ1)
				return req, nil
			},
		},
		Projection: ProjectionDeps{
			AppendMessages: persistMsg,
			UpdateMessage:  updateMsg,
		},
	})
	stOmit := &promptLoopTurnState{}
	_, _, err = loopOmit.Model.runAssistantStreamTurn(ctx, sess.ID, sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, stOmit, "coordinator", 0, 2, false)
	testutil.FailErr(t, "runAssistantStreamTurn omitted notice", err)
	snapAfterOmit, err := newTracker().Snapshot(ctx, sess.ID)
	testutil.FailErr(t, "snapshot after omitted dispatch", err)
	if len(snapAfterOmit.Pending) != 1 || len(snapAfterOmit.BoundRequests) != 0 || len(snapAfterOmit.Delivered) != 0 {
		t.Fatalf("omitted dispatch mutated delivery state: %+v", snapAfterOmit)
	}

	// 2. Final request carries the notice -> bound at dispatch with llmCallID, response commits
	//    with durable provenance, then process restarts BEFORE CommitDispatchedCoordinationDenied ->
	//    restarted tracker reconciles occ1 from durable provenance alone.
	llm2 := &scriptedStreamLLM{reply: "second reply with notice"}
	loopDeliver := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return append(append([]api.Message(nil), history...), api.Message{
					ID: inject.CoordinationDeniedMessageID(occ1), Role: api.MessageRoleSystem,
					Content: "coordination denied", Origin: api.MessageOriginHost,
					Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
				}), nil
			},
			ContextSurfaceDeps: ContextSurfaceDeps{
				BindDispatchedCoordinationDenied:          tracker.BindCoordinationDeniedRequest,
				RecordCommittedCoordinationDeniedResponse: tracker.RecordCoordinationDeniedResponse,
				// Deliberately leave CommitDispatchedCoordinationDenied uninvoked to simulate crash right after commit.
			},
		},
		Model: ModelDeps{LLM: llm2},
		Projection: ProjectionDeps{
			AppendMessages: persistMsg,
			UpdateMessage:  updateMsg,
		},
	})
	stDeliver := &promptLoopTurnState{}
	assistantMsg, _, err := loopDeliver.Model.runAssistantStreamTurn(ctx, sess.ID, sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, stDeliver, "coordinator", 0, 2, false)
	testutil.FailErr(t, "runAssistantStreamTurn delivered notice", err)
	if len(llm2.dispatched) != 1 || llm2.dispatched[0].Debug.CallID == "" {
		t.Fatalf("expected one dispatched call with CallID, got %d", len(llm2.dispatched))
	}
	callID := llm2.dispatched[0].Debug.CallID
	if stDeliver.dispatchedCoordinationDenied.occurrenceID != occ1 || stDeliver.dispatchedCoordinationDenied.requestID != callID {
		t.Fatalf("dispatchedCoordinationDenied = %+v, want (%q, %q)", stDeliver.dispatchedCoordinationDenied, occ1, callID)
	}

	// Simulate restart immediately after response commit (no CommitDispatchedCoordinationDenied called).
	restarted := newTracker()
	_, _, stillPending, err := restarted.PrepareCoordinationDenied(ctx, sess)
	testutil.FailErr(t, "PrepareCoordinationDenied after crash", err)
	if stillPending {
		t.Fatal("occurrence repeated after crash immediately following durable response commit")
	}
	snapFinal, err := restarted.Snapshot(ctx, sess.ID)
	testutil.FailErr(t, "snapshot final", err)
	if len(snapFinal.Pending) != 0 || len(snapFinal.Delivered) != 1 ||
		snapFinal.Delivered[0].OccurrenceID != occ1 ||
		snapFinal.Delivered[0].RequestID != callID ||
		snapFinal.Delivered[0].ResponseID != assistantMsg.ID {
		t.Fatalf("final snapshot = %+v, want delivered (%q, %q, %q)", snapFinal, occ1, callID, assistantMsg.ID)
	}

	// Idempotent commit callback via PromptLoop clears turn state without failing the turn.
	loopDeliver.Context.Deps.CommitDispatchedCoordinationDenied = restarted.CommitCoordinationDenied
	loopDeliver.commitDispatchedCoordinationDenied(ctx, sess.ID, assistantMsg.ID, stDeliver)
	if stDeliver.dispatchedCoordinationDenied != (dispatchedCoordinationDenied{}) {
		t.Fatalf("dispatchedCoordinationDenied not cleared after commit: %+v", stDeliver.dispatchedCoordinationDenied)
	}
}

func TestPromptLoopSettleModelOutputOwnsResponseProvenance(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "promptloop-coord-settled.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	testdbseed.InsertSession(t, sqlDB, "coord-settled", testdbseed.DefaultProjectID)
	records := workerrecords.New(sqlDB)
	spoolDir := t.TempDir()
	newTracker := func() *workerops.CoordinationDeniedTracker {
		return &workerops.CoordinationDeniedTracker{
			DB:       sqlDB,
			SpoolDir: spoolDir,
			Reader:   workerops.Reader{Records: records},
			CheckRuleDenial: func(context.Context, string, string, string, string) (*workeradmission.CoordinationRuleDenial, error) {
				return nil, nil
			},
		}
	}
	sess := &api.Session{ID: "coord-settled", ProjectID: testdbseed.DefaultProjectID, AgentType: "coordinator"}
	stStore := store.NewSQL(sqlDB)
	turn, err := stStore.Turns.BeginTurn(ctx, store.TurnStart{
		SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: store.TurnOriginUser, InputJSON: "{}",
	})
	testutil.FailErr(t, "begin turn", err)

	tracker := newTracker()
	tracker.RecordObservedDenial(sess.ID, workeradmission.CoordinationRuleDenial{
		Category: "records", Pattern: "coordination", UnitID: "approvals/rules/deny-settled", Scope: "project",
	})
	snap0, err := tracker.Snapshot(ctx, sess.ID)
	testutil.FailErr(t, "snapshot before settled turn", err)
	if len(snap0.Pending) != 1 {
		t.Fatalf("pending before settled turn = %+v, want 1", snap0.Pending)
	}
	occID := snap0.Pending[0].ID

	var ordSeq int64
	persistMsg := func(ctx context.Context, sessionID string, msgs ...api.Message) error {
		for _, m := range msgs {
			ordSeq++
			entryID := "entry-" + m.ID
			testdbseed.InsertSessionEntry(t, sqlDB, entryID, sessionID, ordSeq)
			_, err := sqlDB.ExecContext(ctx, `
				INSERT INTO messages (id, entry_id, session_id, role, content, origin, authority, trust_tier, ts)
				VALUES (?, ?, ?, 'assistant', ?, 'model', 'none', 'trusted', '2026-12-22T00:00:00Z')`,
				m.ID, entryID, sessionID, m.Content)
			if err != nil {
				return err
			}
		}
		return nil
	}
	updateMsg := func(ctx context.Context, sessionID, messageID string, msg api.Message) error {
		_, err := sqlDB.ExecContext(ctx, `UPDATE messages SET content = ? WHERE id = ? AND session_id = ?`, msg.Content, messageID, sessionID)
		return err
	}

	var fallbackProvenanceCalls int
	llm := &scriptedStreamLLM{reply: "settled reply with notice"}
	loopSettled := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return append(append([]api.Message(nil), history...), api.Message{
					ID: inject.CoordinationDeniedMessageID(occID), Role: api.MessageRoleSystem,
					Content: "coordination denied", Origin: api.MessageOriginHost,
					Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
				}), nil
			},
			ContextSurfaceDeps: ContextSurfaceDeps{
				BindDispatchedCoordinationDenied: tracker.BindCoordinationDeniedRequest,
				RecordCommittedCoordinationDeniedResponse: func(context.Context, string, string, string) error {
					fallbackProvenanceCalls++
					return nil
				},
			},
		},
		Model: ModelDeps{LLM: llm},
		Projection: ProjectionDeps{
			AppendMessages:    persistMsg,
			UpdateMessage:     updateMsg,
			SettleModelOutput: stStore.Turns.SettleModelOutput,
		},
	})
	stSettled := &promptLoopTurnState{turnID: turn.Turn.ID, attemptID: turn.Attempt.ID}
	assistantMsg, _, err := loopSettled.Model.runAssistantStreamTurn(ctx, sess.ID, sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, stSettled, "coordinator", 0, 2, false)
	testutil.FailErr(t, "runAssistantStreamTurn settled", err)
	if fallbackProvenanceCalls != 0 {
		t.Fatalf("RecordCommittedCoordinationDeniedResponse called %d times despite SettleModelOutput owning settlement", fallbackProvenanceCalls)
	}
	callID := llm.dispatched[0].Debug.CallID

	afterRestart := newTracker()
	if _, _, dup, err := afterRestart.PrepareCoordinationDenied(ctx, sess); err != nil || dup {
		t.Fatalf("prepare after SettleModelOutput + restart = (%t, %v), want (false, nil)", dup, err)
	}
	snapFinal, err := afterRestart.Snapshot(ctx, sess.ID)
	testutil.FailErr(t, "snapshot after settled restart", err)
	if len(snapFinal.Pending) != 0 || len(snapFinal.Delivered) != 1 ||
		snapFinal.Delivered[0].OccurrenceID != occID ||
		snapFinal.Delivered[0].RequestID != callID ||
		snapFinal.Delivered[0].ResponseID != assistantMsg.ID {
		t.Fatalf("final settled snapshot = %+v, want delivered (%q, %q, %q)", snapFinal, occID, callID, assistantMsg.ID)
	}
}
