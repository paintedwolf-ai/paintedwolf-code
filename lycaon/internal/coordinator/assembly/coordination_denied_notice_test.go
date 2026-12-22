package assembly

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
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

func (s *coordDeniedRecorderStub) CommitCoordinationDenied(_ context.Context, _, occID, reqID, _ string) error {
	if occID != s.occID || reqID != s.boundReq {
		return workerops.ErrCoordinationRequestMismatch
	}
	s.committed = occID
	return nil
}

func parseCoordinationDeniedMessageID(id string) (occurrenceID, requestID string, ok bool) {
	rest, found := strings.CutPrefix(id, inject.CoordinationDeniedMessagePrefix)
	if !found {
		return "", "", false
	}
	occ, req, sep := strings.Cut(rest, ":")
	if !sep || occ == "" || req == "" {
		return "", "", false
	}
	return occ, req, true
}

func findTypedCoordinationDeniedMessage(t *testing.T, msgs []api.Message) (occID, reqID string, found bool) {
	t.Helper()
	for _, m := range msgs {
		occ, req, ok := parseCoordinationDeniedMessageID(m.ID)
		if !ok {
			continue
		}
		if m.Role != api.MessageRoleSystem || m.Origin != api.MessageOriginHost || m.Authority != api.ContentAuthoritySystem || m.TrustTier != api.ContentTrustTierTrusted {
			t.Fatalf("coordination denied message metadata = (%q,%q,%q,%q), want system/host/system/trusted", m.Role, m.Origin, m.Authority, m.TrustTier)
		}
		return occ, req, true
	}
	return "", "", false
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
	if _, _, found := findTypedCoordinationDeniedMessage(t, msgs0); found {
		t.Fatal("unexpected coordination denied message during prepare error")
	}
	if err := eng.CommitTurnContext(context.Background(), sess.ID, "resp-0"); err != nil {
		t.Fatalf("CommitTurnContext after prepare error: %v", err)
	}
	if rec.committed != "" || rec.boundReq != "" {
		t.Fatalf("notice bound/committed despite prepare failure: bound=%q committed=%q", rec.boundReq, rec.committed)
	}
	rec.prepareErr = nil

	// Turn 1 (uncommitted): notice is delivered with typed occurrence + request ID.
	eng.BeginPromptTurn(sess.ID, "")
	msgs1, err := eng.BuildCompletionMessages(context.Background(), sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("BuildCompletionMessages 1: %v", err)
	}
	occ1, req1, found1 := findTypedCoordinationDeniedMessage(t, msgs1)
	if !found1 || occ1 != "occ-stub-1" || req1 == "" || rec.boundReq != req1 {
		t.Fatalf("turn 1 delivery = (occ=%q req=%q found=%t bound=%q), want occ-stub-1 bound", occ1, req1, found1, rec.boundReq)
	}

	// Turn 2 before commit (failed request): notice is replayed with a fresh request ID.
	eng.BeginPromptTurn(sess.ID, "")
	msgs2, err := eng.BuildCompletionMessages(context.Background(), sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("BuildCompletionMessages 2: %v", err)
	}
	occ2, req2, found2 := findTypedCoordinationDeniedMessage(t, msgs2)
	if !found2 || occ2 != occ1 || req2 == req1 {
		t.Fatalf("turn 2 replay = (occ=%q req=%q found=%t), want occ=%q with fresh reqID", occ2, req2, found2, occ1)
	}

	// Commit successful response -> turn 3 does NOT repeat the notice.
	if err := eng.CommitTurnContext(context.Background(), sess.ID, "resp-1"); err != nil {
		t.Fatalf("CommitTurnContext: %v", err)
	}
	eng.BeginPromptTurn(sess.ID, "")
	msgs3, err := eng.BuildCompletionMessages(context.Background(), sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("BuildCompletionMessages 3: %v", err)
	}
	if occ3, _, found3 := findTypedCoordinationDeniedMessage(t, msgs3); found3 {
		t.Fatalf("notice repeated after successful commit: occ=%q", occ3)
	}
}

type faultCountingRecorder struct {
	*workerops.CoordinationDeniedTracker
	ackFaults int
}

func (r *faultCountingRecorder) CommitCoordinationDenied(ctx context.Context, sessionID, occID, reqID, respID string) error {
	err := r.CoordinationDeniedTracker.CommitCoordinationDenied(ctx, sessionID, occID, reqID, respID)
	if err != nil {
		r.ackFaults++
	}
	return err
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
	rec := &faultCountingRecorder{CoordinationDeniedTracker: tr}
	eng := h.newEngine(rec, true)
	h.backendErr = errors.New("approval store timeout")
	eng.BeginPromptTurn(h.sess.ID, "")
	msgsErr, err := eng.BuildCompletionMessages(ctx, h.sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("backend error turn failed: %v", err)
	}
	if _, _, found := findTypedCoordinationDeniedMessage(t, msgsErr); found {
		t.Fatal("unexpected notice during backend error")
	}
	h.backendErr = nil

	// 2. Omitted notice (Injects nil) + unrelated committed response + restart MUST NOT consume pending.
	if err := tr.ObserveDenial(ctx, h.sess.ProjectID, h.sess.ID); err != nil {
		t.Fatalf("ObserveDenial: %v", err)
	}
	engOmit := h.newEngine(rec, false)
	engOmit.BeginPromptTurn(h.sess.ID, "")
	msgsOmit, err := engOmit.BuildCompletionMessages(ctx, h.sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("omitted notice turn failed: %v", err)
	}
	if _, _, found := findTypedCoordinationDeniedMessage(t, msgsOmit); found {
		t.Fatal("notice unexpectedly rendered when Injects nil")
	}
	seedAssemblyAssistantMessage(t, h.sqlDB, h.sess.ID, "resp-unrelated", 1)
	if err := engOmit.CommitTurnContext(ctx, h.sess.ID, "resp-unrelated"); err != nil {
		t.Fatalf("CommitTurnContext after omitted notice: %v", err)
	}
	snapAfterOmit, err := h.newTracker().Snapshot(ctx, h.sess.ID)
	if err != nil || len(snapAfterOmit.Pending) != 1 || len(snapAfterOmit.BoundRequests) != 0 || len(snapAfterOmit.Delivered) != 0 {
		t.Fatalf("omitted notice + unrelated response mutated delivery state: %+v err=%v", snapAfterOmit, err)
	}
	occ1 := snapAfterOmit.Pending[0].ID

	// 3. Deny -> failed turn -> allow -> second deny BEFORE first acknowledgment preserves
	//    both ordered occurrences (occ1, occ2) without overwriting occ1.
	eng.BeginPromptTurn(h.sess.ID, "")
	msgsFail, err := eng.BuildCompletionMessages(ctx, h.sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("failed turn prepare: %v", err)
	}
	gotOcc1, reqFail, foundFail := findTypedCoordinationDeniedMessage(t, msgsFail)
	if !foundFail || gotOcc1 != occ1 || reqFail == "" {
		t.Fatalf("failed turn notice = (%q, %q, %t), want occ1=%q", gotOcc1, reqFail, foundFail, occ1)
	}
	// Intervening allow while occ1 is still unacknowledged, followed by a second denial under the same rule.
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

	// 4. Deliver occ1, commit matching response, inject store_meta ack fault (verify fault actually fires!),
	//    restart tracker -> occ1 is reconciled as delivered (not duplicated) and occ2 is now next!
	eng.BeginPromptTurn(h.sess.ID, "")
	msgsDeliver1, err := eng.BuildCompletionMessages(ctx, h.sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("deliver occ1: %v", err)
	}
	gotOcc1, req1, found1 := findTypedCoordinationDeniedMessage(t, msgsDeliver1)
	if !found1 || gotOcc1 != occ1 {
		t.Fatalf("deliver occ1 = (%q, %q, %t), want %q", gotOcc1, req1, found1, occ1)
	}
	seedAssemblyAssistantMessage(t, h.sqlDB, h.sess.ID, "resp-occ1", 2)
	if _, err := h.sqlDB.ExecContext(ctx, `CREATE TRIGGER fail_ack BEFORE UPDATE ON store_meta BEGIN SELECT RAISE(ABORT, 'disk busy'); END;`); err != nil {
		t.Fatalf("install fail_ack trigger: %v", err)
	}
	if err := eng.CommitTurnContext(ctx, h.sess.ID, "resp-occ1"); err != nil {
		t.Fatalf("CommitTurnContext failed turn on ack error: %v", err)
	}
	if _, err := h.sqlDB.ExecContext(ctx, `DROP TRIGGER IF EXISTS fail_ack`); err != nil {
		t.Fatalf("drop fail_ack trigger: %v", err)
	}
	if rec.ackFaults != 1 {
		t.Fatalf("injected ack fault fired %d times, want 1", rec.ackFaults)
	}

	// Restart: occ1 is reconciled from durable spool (not repeated), and occ2 delivers cleanly!
	restartedTracker := h.newTracker()
	engRestarted := h.newEngine(restartedTracker, true)
	engRestarted.BeginPromptTurn(h.sess.ID, "")
	msgsDeliver2, err := engRestarted.BuildCompletionMessages(ctx, h.sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("deliver occ2 after restart: %v", err)
	}
	gotOcc2, req2, found2 := findTypedCoordinationDeniedMessage(t, msgsDeliver2)
	if !found2 || gotOcc2 != occ2 || req2 == "" {
		t.Fatalf("after restart = (%q, %q, %t), want occ2=%q (occ1 must not repeat)", gotOcc2, req2, found2, occ2)
	}
	seedAssemblyAssistantMessage(t, h.sqlDB, h.sess.ID, "resp-occ2", 3)
	if err := engRestarted.CommitTurnContext(ctx, h.sess.ID, "resp-occ2"); err != nil {
		t.Fatalf("commit occ2: %v", err)
	}
	engRestarted.BeginPromptTurn(h.sess.ID, "")
	msgsNone, err := engRestarted.BuildCompletionMessages(ctx, h.sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("post-commit turn: %v", err)
	}
	if gotDup, _, foundDup := findTypedCoordinationDeniedMessage(t, msgsNone); foundDup {
		t.Fatalf("unexpected duplicate after both occurrences committed: %q", gotDup)
	}
	finalSnap, err := h.newTracker().Snapshot(ctx, h.sess.ID)
	if err != nil || len(finalSnap.Pending) != 0 || len(finalSnap.Delivered) != 2 ||
		finalSnap.Delivered[0].OccurrenceID != occ1 || finalSnap.Delivered[0].RequestID != req1 || finalSnap.Delivered[0].ResponseID != "resp-occ1" ||
		finalSnap.Delivered[1].OccurrenceID != occ2 || finalSnap.Delivered[1].RequestID != req2 || finalSnap.Delivered[1].ResponseID != "resp-occ2" {
		t.Fatalf("final delivery snapshot = %+v err=%v", finalSnap, err)
	}
}
