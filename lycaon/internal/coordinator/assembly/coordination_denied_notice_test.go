package assembly

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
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
	key        string
	committed  string
	prepareErr error
}

func (s *coordDeniedRecorderStub) PrepareCoordinationDenied(context.Context, *api.Session) (inject.CoordinationDeniedNotice, string, bool, error) {
	if s.prepareErr != nil {
		return inject.CoordinationDeniedNotice{}, "", false, s.prepareErr
	}
	if s.committed == s.key {
		return inject.CoordinationDeniedNotice{}, "", false, nil
	}
	return s.notice, s.key, true, nil
}

func (s *coordDeniedRecorderStub) CommitCoordinationDenied(_ context.Context, _, deliveryKey, _ string) error {
	s.committed = deliveryKey
	return nil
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
		key: "approvals/rules/deny-coordination|project",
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

	findNotice := func(msgs []api.Message) string {
		for _, m := range msgs {
			if m.Role == api.MessageRoleSystem && m.Origin == api.MessageOriginHost && strings.Contains(m.Content, "approvals/rules/deny-coordination") {
				if m.Authority != api.ContentAuthoritySystem || m.TrustTier != api.ContentTrustTierTrusted {
					t.Fatalf("notice authority/trust = %q/%q, want system/trusted", m.Authority, m.TrustTier)
				}
				return m.Content
			}
		}
		return ""
	}

	// Turn 0 (transient prepare failure): turn succeeds without losing the turn,
	// and notice is NOT committed so the next turn retries delivery.
	rec.prepareErr = errors.New("transient store timeout")
	eng.BeginPromptTurn(sess.ID, "")
	msgs0, err := eng.BuildCompletionMessages(context.Background(), sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("BuildCompletionMessages under transient prepare error failed turn: %v", err)
	}
	if got := findNotice(msgs0); got != "" {
		t.Fatalf("unexpected notice during prepare error: %q", got)
	}
	if err := eng.CommitTurnContext(context.Background(), sess.ID, "resp-0"); err != nil {
		t.Fatalf("CommitTurnContext after prepare error: %v", err)
	}
	if rec.committed != "" {
		t.Fatalf("notice committed despite prepare failure: %q", rec.committed)
	}
	rec.prepareErr = nil

	// Turn 1 (uncommitted): notice is delivered.
	eng.BeginPromptTurn(sess.ID, "")
	msgs1, err := eng.BuildCompletionMessages(context.Background(), sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("BuildCompletionMessages 1: %v", err)
	}
	notice1 := findNotice(msgs1)
	if notice1 == "" || !strings.Contains(notice1, "2 worker rounds") {
		t.Fatalf("turn 1 notice = %q, want 2 worker rounds", notice1)
	}

	// Turn 2 before commit (failed request): notice is replayed.
	eng.BeginPromptTurn(sess.ID, "")
	msgs2, err := eng.BuildCompletionMessages(context.Background(), sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("BuildCompletionMessages 2: %v", err)
	}
	if findNotice(msgs2) == "" {
		t.Fatal("uncommitted notice was not replayed on retry")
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
	if got := findNotice(msgs3); got != "" {
		t.Fatalf("notice repeated after successful commit: %q", got)
	}
}

func TestAssemblyTurnPathWithProductionCoordinationDeniedTracker(t *testing.T) {
	ctx := t.Context()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Join(filepath.Dir(file), "..", "..", "..")
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	inj := prompts.NewInjectRenderer(pe)

	sqlDB := testdbfixture.Open(t, "assembly-coord-denied.db")
	testdbseed.InsertSession(t, sqlDB, "coord-turn", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, sqlDB, "child-turn", "coord-turn")
	records := workerrecords.New(sqlDB)
	coord := workerrecords.Actor{SessionID: "coord-turn", Role: workerrecords.RoleCoordinator, PrincipalID: "coord-turn"}
	w, err := records.CreateWorker(ctx, coord, workerrecords.Op{ID: "w1"}, workerrecords.WorkerSpec{
		Name: "w-turn", ChildSessionID: "child-turn", AgentType: "implementer", ScopeMode: "read",
	})
	if err != nil {
		t.Fatalf("create worker: %v", err)
	}
	if _, err := sqlDB.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-t1', ?, 'coord-turn', 'child-turn', 'implementer', 'running', 'p', 'b', '2026-12-22T00:00:00Z')`, testdbseed.DefaultProjectID); err != nil {
		t.Fatalf("insert job: %v", err)
	}
	if _, err := records.StartRound(ctx, coord, workerrecords.Op{ID: "r1"}, w.WorkerID, workerrecords.RoundStart{
		JobID: "job-t1", ExecutionTarget: "local", Instruction: "work",
	}); err != nil {
		t.Fatalf("start round: %v", err)
	}

	denied := true
	var backendErr error
	var latestAssistant string
	newTracker := func() *workerops.CoordinationDeniedTracker {
		return &workerops.CoordinationDeniedTracker{
			DB:     sqlDB,
			Reader: workerops.Reader{Records: records},
			CheckRuleDenial: func(context.Context, string, string, string, string) (*workeradmission.CoordinationRuleDenial, error) {
				if backendErr != nil {
					return nil, backendErr
				}
				if !denied {
					return nil, nil
				}
				return &workeradmission.CoordinationRuleDenial{
					Category: "records", Pattern: "coordination",
					UnitID: "approvals/rules/deny-coord", Scope: "project",
				}, nil
			},
			LatestAssistantMessageID: func(context.Context, string) (string, error) {
				return latestAssistant, nil
			},
		}
	}

	sess := &api.Session{
		ID: "coord-turn", ProjectID: testdbseed.DefaultProjectID,
		Posture: api.SessionPostureBuild, AgentType: "coordinator", WorkspacePath: t.TempDir(),
	}
	hasNotice := func(msgs []api.Message) bool {
		for _, m := range msgs {
			if m.Role == api.MessageRoleSystem && m.Origin == api.MessageOriginHost && strings.Contains(m.Content, "approvals/rules/deny-coord") {
				return true
			}
		}
		return false
	}
	makeEngine := func(tr *workerops.CoordinationDeniedTracker) *AssemblyEngine {
		eng := &AssemblyEngine{}
		eng.SetDeps(withTestTurnReader(AssemblyDeps{
			Prompts:    pe,
			Injects:    inj,
			Limits:     func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
			Deliveries: Deliveries{CoordinationDenied: tr},
		}))
		return eng
	}

	// 1. Backend failure preserves a usable turn.
	tr := newTracker()
	eng := makeEngine(tr)
	backendErr = errors.New("approval store timeout")
	eng.BeginPromptTurn(sess.ID, "")
	msgsErr, err := eng.BuildCompletionMessages(ctx, sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil || hasNotice(msgsErr) {
		t.Fatalf("backend error turn = (hasNotice=%t, err=%v), want usable turn without notice", hasNotice(msgsErr), err)
	}
	backendErr = nil

	// 2. Next turn presents the notice; response commits, then ack fails -> turn still succeeds,
	//    and a restarted engine reconciles committed delivery with zero duplicate presentation.
	eng.BeginPromptTurn(sess.ID, "")
	msgs1, err := eng.BuildCompletionMessages(ctx, sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil || !hasNotice(msgs1) {
		t.Fatalf("turn 1 = (hasNotice=%t, err=%v), want notice", hasNotice(msgs1), err)
	}
	latestAssistant = "resp-1"
	_, _ = sqlDB.ExecContext(ctx, `CREATE TRIGGER fail_ack BEFORE UPDATE ON store_meta BEGIN SELECT RAISE(ABORT, 'disk busy'); END;`)
	if err := eng.CommitTurnContext(ctx, sess.ID, "resp-1"); err != nil {
		t.Fatalf("CommitTurnContext failed turn on ack error: %v", err)
	}
	_, _ = sqlDB.ExecContext(ctx, `DROP TRIGGER IF EXISTS fail_ack`)

	engRestarted := makeEngine(newTracker())
	engRestarted.BeginPromptTurn(sess.ID, "")
	msgs2, err := engRestarted.BuildCompletionMessages(ctx, sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil || hasNotice(msgs2) {
		t.Fatalf("turn 2 after failed ack + restart = (hasNotice=%t, err=%v), want no duplicate", hasNotice(msgs2), err)
	}

	// 3. Intervening allow followed by a second denial under the SAME rule delivers again once.
	denied = false
	engRestarted.BeginPromptTurn(sess.ID, "")
	if _, err := engRestarted.BuildCompletionMessages(ctx, sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil); err != nil {
		t.Fatalf("allow turn: %v", err)
	}
	denied = true
	engRestarted.BeginPromptTurn(sess.ID, "")
	msgs3, err := engRestarted.BuildCompletionMessages(ctx, sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil || !hasNotice(msgs3) {
		t.Fatalf("second denial under same rule = (hasNotice=%t, err=%v), want delivered", hasNotice(msgs3), err)
	}
}
