//go:build integration

package session_test

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/approvaloutcome"
	"github.com/lycaon/lycaon/internal/authzcontext"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session"
	sessionprofiles "github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// recordRequestedLoad records a request_tools load the way the host does, as
// a turn load receipt, so the next turn's restore offers the tool.
func recordRequestedLoad(t *testing.T, st *store.Repositories, sessionID, tool string) {
	t.Helper()
	_, err := st.Turns.PutTurnLoadReceipt(context.Background(), store.TurnLoadReceipt{
		SessionID: sessionID,
		Trigger:   store.TurnLoadTriggerRequest,
		Standing:  `{"tools":[{"tool":"` + tool + `","source":"requested"}]}`,
	})
	testutil.FailErr(t, "record requested load", err)
}

func TestPromptAskWriteApproveRunsTool(t *testing.T) {
	ctx := t.Context()
	projectDir := t.TempDir()
	sqlDB := testdbfixture.Open(t, "prompt-approval.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, projectDir)

	store := store.NewSQL(sqlDB)
	mock := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
		Pattern: "write",
		ToolCalls: []llm.MockToolCall{{
			ID: "call_write", Name: "command", Args: map[string]any{"command": "printf x > blueprints/a.md"},
		}},
		FollowUpText: "done",
	}}})

	approvalDir := t.TempDir()
	configtest.Overlay(t, map[config.Rel]string{
		config.SecurityApprovals: "rules:\n  - category: tool\n    pattern: command\n    effect: ask\n",
	})
	approvalStore, err := settings.NewApprovalStoreAt(filepath.Join(approvalDir, "global.yaml"))
	testutil.FailErr(t, "settings.NewApprovalStoreAt failed", err)
	gate := settings.NewRuleApprovalGate(approvalStore, settingstest.EmptySources())

	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Join(filepath.Dir(file), "..", "..")
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	sandboxCfg, err := sandbox.LoadConfig()
	testutil.FailErr(t, "load sandbox config", err)
	boundary := sandbox.NewBoundary(sandboxCfg, profiles)

	reg := tools.NewDefaultRegistry()
	if err := reg.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return "write ok", nil
	}); err != nil {
		testutil.FailErr(t, "register approval command fixture", err)
	}
	policy := toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), gate)
	exec := toolexecution.NewExecutor(policy, reg, "implement")
	hub := events.NewMemoryHub()
	pub := &events.Publisher{Hub: hub}
	hitlMgr := hitl.NewCheckpoints(hitl.NewSQLStore(sqlDB), pub, authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(sqlDB)}})
	hitlMgr.Authority.SetApprovalAuthorityInstaller(promptApprovalInstaller{})
	exec.Approvals.SetCheckpointManager(t.Context(), hitlMgr, gate)
	toolReg := tools.NewExecutorRegistry(exec, reg)

	postureRegistry, err := sessionprofiles.LoadPostureRegistry()
	testutil.FailErr(t, "profiles.LoadPostureRegistry failed", err)
	mgr := session.NewHost(store, session.Models{Client: mock, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolReg)
	oartest.InstallCloseoutPolicy(t, mgr)
	mgr.SetProjectRegistry(project.NewSQLRegistry(sqlDB))
	mgr.Coordinator.Guards.SetToolMetadata(exec.Metadata)
	wirePromptApprovalRejectFmt(t, mgr, root)
	mgr.Profiles.SetPostureRegistry(postureRegistry)
	prog := progress.NewSQLStore(sqlDB, store)
	mgr.SetProgressStore(prog)
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	testdbseed.InsertWorkflowRun(t, sqlDB, "run-"+sess.ID, sess.ID, testdbseed.DefaultProjectID)
	recordRequestedLoad(t, store, sess.ID, "command")
	mgr.Coordinator.Loading.SetLedger(turnload.NewLedger())
	// Keep progress terminal so the write runs once.
	seeded := progresstest.SeedRows(t, prog, sess.ID, progress.RowSpec{Label: "write blueprint stub"})
	progresstest.UpdateRows(t, prog, sess.ID, progress.UpdateRowSpec{ID: seeded.Rows[0].ID, State: progresstest.State("done")})

	done := make(chan error, 1)
	go func() {
		_, err := mgr.Submissions.Prompt(ctx, sess.ID, "please write file")
		done <- err
	}()

	var decisionID, onceID string
	testutil.WaitFor(t, "the approval is pending", func() bool {
		select {
		case err := <-done:
			t.Fatalf("prompt completed before approval: %v", err)
		default:
		}
		pending, err := hitlMgr.ListPending(ctx, sess.ID, nil)
		if err == nil && len(pending) == 1 && pending[0].ToolApproval != nil {
			decisionID = pending[0].ID
			for _, option := range pending[0].ToolApproval.Plan.Options {
				if option.Kind == api.ApprovalOptionKind(hitl.ApprovalOptionCurrentAction) {
					onceID = option.ID
				}
			}
			return true
		}
		return false
	})
	if onceID == "" {
		t.Fatal("the pending approval offers no single-action option")
	}
	if _, err := hitlMgr.Authority.ResolveApprovalOption(promptApprovalDecider(ctx, t, sqlDB), sess.ID, decisionID, onceID); err != nil {
		testutil.FailErr(t, "hitlMgr.ResolveApprovalOption failed", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("prompt err = %v", err)
	}

	msgs, err := store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "store.GetMessages failed", err)
	found := false
	for _, m := range msgs {
		if m.Role == api.MessageRoleTool && strings.Contains(m.Content, "write ok") {
			found = true
		}
	}
	if !found {
		t.Fatalf("messages = %+v", msgs)
	}
}

// promptApprovalDecider answers as the host owner, since resolutions record who decided.
func promptApprovalDecider(ctx context.Context, t *testing.T, sqlDB *db.Store) context.Context {
	t.Helper()
	return people.WithCaller(ctx, people.Person{ID: testdbseed.OwnerID(t, sqlDB), Role: api.PersonRoleOwner})
}

type promptApprovalInstaller struct{}

func (promptApprovalInstaller) InstallApprovalOption(context.Context, string, hitl.ApprovalOption) (func(), error) {
	return func() {}, nil
}

func TestPromptAskWriteRejectSurfacesApprovalDenied(t *testing.T) {
	ctx := t.Context()
	projectDir := t.TempDir()
	sqlDB := testdbfixture.Open(t, "prompt-approval-reject.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, projectDir)

	store := store.NewSQL(sqlDB)
	mock := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
		Pattern: "write",
		ToolCalls: []llm.MockToolCall{{
			ID: "call_write", Name: "command", Args: map[string]any{"command": "printf x > blueprints/a.md"},
		}},
		FollowUpText: "done",
	}}})

	approvalDir := t.TempDir()
	configtest.Overlay(t, map[config.Rel]string{
		config.SecurityApprovals: "rules:\n  - category: tool\n    pattern: command\n    effect: ask\n",
	})
	approvalStore, err := settings.NewApprovalStoreAt(filepath.Join(approvalDir, "global.yaml"))
	testutil.FailErr(t, "settings.NewApprovalStoreAt failed", err)
	gate := settings.NewRuleApprovalGate(approvalStore, settingstest.EmptySources())

	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Join(filepath.Dir(file), "..", "..")
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	sandboxCfg, err := sandbox.LoadConfig()
	testutil.FailErr(t, "load sandbox config", err)
	boundary := sandbox.NewBoundary(sandboxCfg, profiles)

	reg := tools.NewDefaultRegistry()
	var mutations atomic.Int32
	if err := reg.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		mutations.Add(1)
		return "write ok", nil
	}); err != nil {
		testutil.FailErr(t, "register rejection command fixture", err)
	}
	policy := toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), gate)
	exec := toolexecution.NewExecutor(policy, reg, "implement")
	outcomeCfg, err := approvaloutcome.Load()
	testutil.FailErr(t, "load approval-outcome catalog", err)
	outcomes := outcomeRenderer{cat: approvaloutcome.NewCatalog(outcomeCfg)}
	exec.Approvals.SetApprovalOutcomeRenderer(outcomes)
	hub := events.NewMemoryHub()
	pub := &events.Publisher{Hub: hub}
	hitlMgr := hitl.NewCheckpoints(hitl.NewSQLStore(sqlDB), pub, authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(sqlDB)}})
	exec.Approvals.SetCheckpointManager(t.Context(), hitlMgr, gate)
	toolReg := tools.NewExecutorRegistry(exec, reg)

	postureRegistry, err := sessionprofiles.LoadPostureRegistry()
	testutil.FailErr(t, "profiles.LoadPostureRegistry failed", err)
	mgr := session.NewHost(store, session.Models{Client: mock, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolReg)
	oartest.InstallCloseoutPolicy(t, mgr)
	mgr.SetProjectRegistry(project.NewSQLRegistry(sqlDB))
	mgr.Coordinator.Guards.SetToolMetadata(exec.Metadata)
	wirePromptApprovalRejectFmt(t, mgr, root)
	mgr.Profiles.SetPostureRegistry(postureRegistry)
	prog := progress.NewSQLStore(sqlDB, store)
	mgr.SetProgressStore(prog)
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	testdbseed.InsertWorkflowRun(t, sqlDB, "run-"+sess.ID, sess.ID, testdbseed.DefaultProjectID)
	recordRequestedLoad(t, store, sess.ID, "command")
	mgr.Coordinator.Loading.SetLedger(turnload.NewLedger())
	// Keep progress terminal so the write runs once.
	seeded := progresstest.SeedRows(t, prog, sess.ID, progress.RowSpec{Label: "write blueprint stub"})
	progresstest.UpdateRows(t, prog, sess.ID, progress.UpdateRowSpec{ID: seeded.Rows[0].ID, State: progresstest.State("done")})

	done := make(chan error, 1)
	go func() {
		_, err := mgr.Submissions.Prompt(ctx, sess.ID, "please write file")
		done <- err
	}()

	var decisionID string
	testutil.WaitFor(t, "the approval is pending", func() bool {
		select {
		case err := <-done:
			t.Fatalf("prompt completed before approval: %v", err)
		default:
		}
		pending, err := hitlMgr.ListPending(ctx, sess.ID, nil)
		if err == nil && len(pending) == 1 {
			decisionID = pending[0].ID
			return true
		}
		return false
	})
	if _, err := hitlMgr.ResolveCheckpoint(promptApprovalDecider(ctx, t, sqlDB), sess.ID, decisionID, api.CheckpointKindToolApproval, &hitl.DecisionResult{Approved: false}, nil); err != nil {
		testutil.FailErr(t, "hitlMgr.ResolveCheckpoint failed", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("prompt err = %v", err)
	}

	if mutations.Load() != 0 {
		t.Fatal("rejected file change reached mutation")
	}

	denied, err := hitlMgr.SessionApprovalDenied(ctx, sess.ID)
	if err != nil || !denied {
		t.Fatalf("SessionApprovalDenied = %v err=%v", denied, err)
	}

	msgs, err := store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "store.GetMessages failed", err)
	wantDenied := outcomes.ApprovalOutcome(policycode.ApprovalDenied.String(), nil)
	foundDenied := false
	for _, m := range msgs {
		if m.Role == api.MessageRoleTool && m.Content == wantDenied {
			foundDenied = true
		}
		if m.Role == api.MessageRoleTool && strings.Contains(m.Content, "write ok") {
			t.Fatal("rejected file change reported success")
		}
	}
	if !foundDenied {
		t.Fatalf("expected approval denied tool message, got %+v", msgs)
	}
}

type outcomeRenderer struct {
	cat *approvaloutcome.Catalog
}

func (o outcomeRenderer) ApprovalOutcome(code string, ctx map[string]any) string {
	return o.cat.Message(code, ctx)
}

func wirePromptApprovalRejectFmt(t *testing.T, mgr *session.Host, root string) {
	t.Helper()
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	hintCfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hint registry", err)
	mgr.SetRejectFormatter(guidance.NewStaticRejectFormatter(hintCfg))
}
