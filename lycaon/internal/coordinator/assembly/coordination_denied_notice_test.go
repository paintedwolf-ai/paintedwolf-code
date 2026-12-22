package assembly

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type coordDeniedRecorderStub struct {
	notice     inject.CoordinationDeniedNotice
	occID      string
	boundReq   string
	provenance map[string]string
	committed  string
	prepareErr error
}

func (s *coordDeniedRecorderStub) PrepareCoordinationDenied(context.Context, *api.Session) (inject.CoordinationDeniedNotice, string, bool, error) {
	if s.prepareErr != nil {
		return inject.CoordinationDeniedNotice{}, "", false, s.prepareErr
	}
	if s.committed == s.occID {
		return inject.CoordinationDeniedNotice{}, "", false, nil
	}
	return s.notice, s.occID, true, nil
}

func (s *coordDeniedRecorderStub) BindCoordinationDeniedRequest(_ context.Context, _, occID, reqID string) error {
	if occID != s.occID {
		return workerops.ErrCoordinationRequestMismatch
	}
	s.boundReq = reqID
	return nil
}

func (s *coordDeniedRecorderStub) RecordCoordinationDeniedResponse(_ context.Context, _, reqID, respID string) error {
	if s.provenance == nil {
		s.provenance = map[string]string{}
	}
	s.provenance[reqID] = respID
	return nil
}

func (s *coordDeniedRecorderStub) CommitCoordinationDenied(_ context.Context, _, occID, reqID, respID string) error {
	if occID != s.occID || reqID != s.boundReq {
		return workerops.ErrCoordinationRequestMismatch
	}
	if s.provenance[reqID] != respID {
		return workerops.ErrCoordinationResponseMismatch
	}
	s.committed = occID
	return nil
}

func findTypedCoordinationDeniedMessage(t *testing.T, msgs []api.Message) (occID string, found bool) {
	t.Helper()
	occ, ok := inject.CoordinationDeniedOccurrenceID(msgs)
	if !ok {
		return "", false
	}
	targetID := inject.CoordinationDeniedMessageID(occ)
	for _, m := range msgs {
		if m.ID != targetID {
			continue
		}
		if m.Role != api.MessageRoleSystem || m.Origin != api.MessageOriginHost || m.Authority != api.ContentAuthoritySystem || m.TrustTier != api.ContentTrustTierTrusted {
			t.Fatalf("coordination denied message metadata = (%q,%q,%q,%q), want system/host/system/trusted", m.Role, m.Origin, m.Authority, m.TrustTier)
		}
		return occ, true
	}
	return "", false
}

func TestCoordinatorReceivesTypedNoticeOnceWhenCoordinationDeniedWithWorkersRunning(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Join(filepath.Dir(file), "..", "..", "..")
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	inj := prompts.NewInjectRenderer(pe)

	rec := &coordDeniedRecorderStub{
		notice: inject.CoordinationDeniedNotice{
			RuleName:       "approvals/rules/deny-coordination",
			RuleScope:      "project",
			RunningWorkers: 2,
			OpenWorkers:    2,
		},
		occID: "occ-stub-1",
	}
	deps := AssemblyDeps{
		Prompts:    pe,
		Injects:    inj,
		Limits:     func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
		Deliveries: Deliveries{CoordinationDenied: rec},
	}
	sess := &api.Session{
		ID: "coord-denied-notice", ProjectID: testdbseed.DefaultProjectID,
		Posture: api.SessionPostureBuild, AgentType: "coordinator", WorkspacePath: t.TempDir(),
	}

	eng := &AssemblyEngine{}
	eng.SetDeps(withTestTurnReader(deps))

	// Turn 0 (transient prepare failure): turn succeeds without losing the turn,
	// and notice is NOT bound or committed so the next turn retries delivery.
	rec.prepareErr = errors.New("transient store timeout")
	eng.BeginPromptTurn(sess.ID, "")
	msgs0, err := eng.BuildCompletionMessages(context.Background(), sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("BuildCompletionMessages under transient prepare error failed turn: %v", err)
	}
	if _, found := findTypedCoordinationDeniedMessage(t, msgs0); found {
		t.Fatal("unexpected coordination denied message during prepare error")
	}
	if rec.committed != "" || rec.boundReq != "" {
		t.Fatalf("notice bound/committed despite prepare failure: bound=%q committed=%q", rec.boundReq, rec.committed)
	}
	rec.prepareErr = nil

	// Turn 1: assembly renders the occurrence ID WITHOUT binding any request yet.
	eng.BeginPromptTurn(sess.ID, "")
	msgs1, err := eng.BuildCompletionMessages(context.Background(), sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("BuildCompletionMessages 1: %v", err)
	}
	occ1, found1 := findTypedCoordinationDeniedMessage(t, msgs1)
	if !found1 || occ1 != "occ-stub-1" || rec.boundReq != "" {
		t.Fatalf("turn 1 assembly = (occ=%q found=%t bound=%q), want occ-stub-1 unbound at assembly", occ1, found1, rec.boundReq)
	}

	// Dispatch binding + durable response provenance + commit -> turn 2 does NOT repeat.
	if err := eng.BindDispatchedCoordinationDenied(context.Background(), sess.ID, occ1, "call-1"); err != nil {
		t.Fatalf("BindDispatchedCoordinationDenied: %v", err)
	}
	if err := eng.RecordCommittedCoordinationDeniedResponse(context.Background(), sess.ID, "call-1", "resp-1"); err != nil {
		t.Fatalf("RecordCommittedCoordinationDeniedResponse: %v", err)
	}
	if err := eng.CommitDispatchedCoordinationDenied(context.Background(), sess.ID, occ1, "call-1", "resp-1"); err != nil {
		t.Fatalf("CommitDispatchedCoordinationDenied: %v", err)
	}
	eng.BeginPromptTurn(sess.ID, "")
	msgs2, err := eng.BuildCompletionMessages(context.Background(), sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("BuildCompletionMessages 2: %v", err)
	}
	if occ2, found2 := findTypedCoordinationDeniedMessage(t, msgs2); found2 {
		t.Fatalf("notice repeated after committed delivery: occ=%q", occ2)
	}
}

func seedAssemblyAssistantMessage(t *testing.T, sqlDB *db.Store, sessionID, msgID string, ord int64) {
	t.Helper()
	entryID := "entry-" + msgID
	testdbseed.InsertSessionEntry(t, sqlDB, entryID, sessionID, ord)
	if _, err := sqlDB.ExecContext(t.Context(), `
		INSERT INTO messages (id, entry_id, session_id, role, content, origin, authority, trust_tier, ts)
		VALUES (?, ?, ?, 'assistant', 'ok', 'model', 'none', 'trusted', '2026-12-22T00:00:00Z')`,
		msgID, entryID, sessionID); err != nil {
		t.Fatalf("insert committed assistant message %s: %v", msgID, err)
	}
}

type assemblyTurnHarness struct {
	ctx        context.Context
	sqlDB      *db.Store
	spoolDir   string
	records    *workerrecords.Store
	pe         prompts.PromptTemplateEngine
	inj        *prompts.InjectRenderer
	sess       *api.Session
	denied     bool
	backendErr error
}

func newAssemblyTurnHarness(t *testing.T) *assemblyTurnHarness {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Join(filepath.Dir(file), "..", "..", "..")
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	sqlDB := testdbfixture.Open(t, "assembly-coord-denied.db")
	testdbseed.InsertSession(t, sqlDB, "coord-turn", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, sqlDB, "child-turn", "coord-turn")
	records := workerrecords.New(sqlDB)
	coord := workerrecords.Actor{SessionID: "coord-turn", Role: workerrecords.RoleCoordinator, PrincipalID: "coord-turn"}
	w, err := records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "w1"}, workerrecords.WorkerSpec{
		Name: "w-turn", ChildSessionID: "child-turn", AgentType: "implementer", ScopeMode: "read",
	})
	if err != nil {
		t.Fatalf("create worker: %v", err)
	}
	if _, err := sqlDB.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-t1', ?, 'coord-turn', 'child-turn', 'implementer', 'running', 'p', 'b', '2026-12-22T00:00:00Z')`, testdbseed.DefaultProjectID); err != nil {
		t.Fatalf("insert job: %v", err)
	}
	if _, err := records.StartRound(t.Context(), coord, workerrecords.Op{ID: "r1"}, w.WorkerID, workerrecords.RoundStart{
		JobID: "job-t1", ExecutionTarget: "local", Instruction: "work",
	}); err != nil {
		t.Fatalf("start round: %v", err)
	}
	return &assemblyTurnHarness{
		ctx:      t.Context(),
		sqlDB:    sqlDB,
		spoolDir: t.TempDir(),
		records:  records,
		pe:       pe,
		inj:      prompts.NewInjectRenderer(pe),
		sess: &api.Session{
			ID: "coord-turn", ProjectID: testdbseed.DefaultProjectID,
			Posture: api.SessionPostureBuild, AgentType: "coordinator", WorkspacePath: t.TempDir(),
		},
		denied: true,
	}
}

func (h *assemblyTurnHarness) newTracker() *workerops.CoordinationDeniedTracker {
	return &workerops.CoordinationDeniedTracker{
		DB:       h.sqlDB,
		SpoolDir: h.spoolDir,
		Reader:   workerops.Reader{Records: h.records},
		CheckRuleDenial: func(context.Context, string, string, string, string) (*workeradmission.CoordinationRuleDenial, error) {
			if h.backendErr != nil {
				return nil, h.backendErr
			}
			if !h.denied {
				return nil, nil
			}
			return &workeradmission.CoordinationRuleDenial{
				Category: "records", Pattern: "coordination",
				UnitID: "approvals/rules/deny-coord", Scope: "project",
			}, nil
		},
	}
}

func (h *assemblyTurnHarness) newEngine(rec CoordinationDeniedDeliveryRecorder, withInjects bool) *AssemblyEngine {
	var inj *prompts.InjectRenderer
	if withInjects {
		inj = h.inj
	}
	eng := &AssemblyEngine{}
	eng.SetDeps(withTestTurnReader(AssemblyDeps{
		Prompts:    h.pe,
		Injects:    inj,
		Limits:     func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
		Deliveries: Deliveries{CoordinationDenied: rec},
	}))
	return eng
}

func TestAssemblyTurnPathWithProductionCoordinationDeniedTracker(t *testing.T) {
	h := newAssemblyTurnHarness(t)
	ctx := h.ctx

	// 1. Backend failure preserves a usable turn without consuming any occurrence.
	tr := h.newTracker()
	eng := h.newEngine(tr, true)
	h.backendErr = errors.New("approval store timeout")
	eng.BeginPromptTurn(h.sess.ID, "")
	msgsErr, err := eng.BuildCompletionMessages(ctx, h.sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("backend error turn failed: %v", err)
	}
	if _, found := findTypedCoordinationDeniedMessage(t, msgsErr); found {
		t.Fatal("unexpected notice during backend error")
	}
	h.backendErr = nil

	// 2. Render in assembly 1, then reassemble omitting the notice (Injects nil) + commit
	//    unrelated response -> MUST NOT bind or consume pending.
	if err := tr.ObserveDenial(ctx, h.sess.ProjectID, h.sess.ID); err != nil {
		t.Fatalf("ObserveDenial: %v", err)
	}
	eng.BeginPromptTurn(h.sess.ID, "")
	msgsRendered, err := eng.BuildCompletionMessages(ctx, h.sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("initial assembly: %v", err)
	}
	occ1, found1 := findTypedCoordinationDeniedMessage(t, msgsRendered)
	if !found1 || occ1 == "" {
		t.Fatalf("initial assembly missing notice: (%q, %t)", occ1, found1)
	}
	// Reassembly omits the notice before dispatch.
	engOmit := h.newEngine(tr, false)
	engOmit.BeginPromptTurn(h.sess.ID, "")
	msgsOmit, err := engOmit.BuildCompletionMessages(ctx, h.sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("reassembly omitting notice: %v", err)
	}
	if _, found := findTypedCoordinationDeniedMessage(t, msgsOmit); found {
		t.Fatal("notice unexpectedly rendered when Injects nil")
	}
	seedAssemblyAssistantMessage(t, h.sqlDB, h.sess.ID, "resp-unrelated", 1)
	if err := engOmit.CommitTurnContext(ctx, h.sess.ID, "resp-unrelated"); err != nil {
		t.Fatalf("CommitTurnContext after omitted reassembly: %v", err)
	}
	snapAfterOmit, err := h.newTracker().Snapshot(ctx, h.sess.ID)
	if err != nil || len(snapAfterOmit.Pending) != 1 || len(snapAfterOmit.BoundRequests) != 0 || len(snapAfterOmit.Delivered) != 0 {
		t.Fatalf("omitted reassembly mutated delivery state: %+v err=%v", snapAfterOmit, err)
	}

	// 3. Valid dispatch binding + unrelated committed response refuses commit without consuming occ1;
	//    intervening allow + second deny preserves both ordered occurrences (occ1, occ2).
	if err := eng.BindDispatchedCoordinationDenied(ctx, h.sess.ID, occ1, "call-1"); err != nil {
		t.Fatalf("BindDispatchedCoordinationDenied: %v", err)
	}
	if err := eng.CommitDispatchedCoordinationDenied(ctx, h.sess.ID, occ1, "call-1", "resp-unrelated"); !errors.Is(err, workerops.ErrCoordinationResponseNotCommitted) {
		t.Fatalf("valid binding + unrelated response = %v, want ErrCoordinationResponseNotCommitted", err)
	}
	h.denied = false
	if err := tr.ObserveDenial(ctx, h.sess.ProjectID, h.sess.ID); err != nil {
		t.Fatalf("ObserveDenial allow: %v", err)
	}
	h.denied = true
	if err := tr.ObserveDenial(ctx, h.sess.ProjectID, h.sess.ID); err != nil {
		t.Fatalf("ObserveDenial second deny: %v", err)
	}
	snapTwo, err := h.newTracker().Snapshot(ctx, h.sess.ID)
	if err != nil || len(snapTwo.Pending) != 2 || snapTwo.Pending[0].ID != occ1 || snapTwo.Pending[1].ID == occ1 {
		t.Fatalf("deny/allow/deny before first ack = %+v err=%v, want 2 ordered distinct occurrences", snapTwo, err)
	}
	occ2 := snapTwo.Pending[1].ID

	// 4. Durable response commit provenance for call-1 -> resp-occ1 followed by immediate restart
	//    (before CommitDispatchedCoordinationDenied ever runs) reconciles occ1 and serves occ2 next.
	seedAssemblyAssistantMessage(t, h.sqlDB, h.sess.ID, "resp-occ1", 2)
	if err := eng.RecordCommittedCoordinationDeniedResponse(ctx, h.sess.ID, "call-1", "resp-occ1"); err != nil {
		t.Fatalf("RecordCommittedCoordinationDeniedResponse: %v", err)
	}

	restartedTracker := h.newTracker()
	engRestarted := h.newEngine(restartedTracker, true)
	engRestarted.BeginPromptTurn(h.sess.ID, "")
	msgsDeliver2, err := engRestarted.BuildCompletionMessages(ctx, h.sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("deliver occ2 after restart: %v", err)
	}
	gotOcc2, found2 := findTypedCoordinationDeniedMessage(t, msgsDeliver2)
	if !found2 || gotOcc2 != occ2 {
		t.Fatalf("after restart = (%q, %t), want occ2=%q (occ1 must not repeat)", gotOcc2, found2, occ2)
	}
	if err := engRestarted.BindDispatchedCoordinationDenied(ctx, h.sess.ID, occ2, "call-2"); err != nil {
		t.Fatalf("bind call-2: %v", err)
	}
	seedAssemblyAssistantMessage(t, h.sqlDB, h.sess.ID, "resp-occ2", 3)
	if err := engRestarted.RecordCommittedCoordinationDeniedResponse(ctx, h.sess.ID, "call-2", "resp-occ2"); err != nil {
		t.Fatalf("record provenance call-2: %v", err)
	}
	if err := engRestarted.CommitDispatchedCoordinationDenied(ctx, h.sess.ID, occ2, "call-2", "resp-occ2"); err != nil {
		t.Fatalf("commit occ2: %v", err)
	}

	engRestarted.BeginPromptTurn(h.sess.ID, "")
	msgsNone, err := engRestarted.BuildCompletionMessages(ctx, h.sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("post-commit turn: %v", err)
	}
	if gotDup, foundDup := findTypedCoordinationDeniedMessage(t, msgsNone); foundDup {
		t.Fatalf("unexpected duplicate after both occurrences committed: %q", gotDup)
	}
	finalSnap, err := h.newTracker().Snapshot(ctx, h.sess.ID)
	if err != nil || len(finalSnap.Pending) != 0 || len(finalSnap.Delivered) != 2 ||
		finalSnap.Delivered[0].OccurrenceID != occ1 || finalSnap.Delivered[0].RequestID != "call-1" || finalSnap.Delivered[0].ResponseID != "resp-occ1" ||
		finalSnap.Delivered[1].OccurrenceID != occ2 || finalSnap.Delivered[1].RequestID != "call-2" || finalSnap.Delivered[1].ResponseID != "resp-occ2" {
		t.Fatalf("final delivery snapshot = %+v err=%v", finalSnap, err)
	}
}
