package hitl_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/authzcontext"
	"github.com/lycaon/lycaon/internal/authzcontext/authztest"
	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestResolveApprovalOptionRecordsEveryInstalledGrant(t *testing.T) {
	sqlDB, mgr, sessionID := newTestManager(t)
	ctx := testdbseed.OwnerCaller(t, context.Background(), sqlDB)
	insertSession(t, sqlDB, sessionID)
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "command",
			Args: map[string]any{"command": "combined"},
		},
	}
	first := hitl.ApprovalGrant{ID: "grant_first", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: sessionID, Title: "Allow for this chat"}
	second := hitl.ApprovalGrant{ID: "grant_second", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: sessionID, Title: "Allow for this chat"}
	presentation, reasons := approvalPlanPresentation()
	presentation.Action = "Use command capabilities"
	presentation.Impact = "Allow both reviewed capabilities."
	plan, err := hitl.NewApprovalPlan(action, hitl.ApprovalStagePreSpawn, hitl.ApprovalSubject{
		Kind: hitl.ApprovalSubjectActionSet, Title: "Allow command capabilities",
		Targets: []hitl.ApprovalTarget{{Kind: "action", Label: "combined"}},
	}, presentation, reasons, []hitl.ApprovalOption{{
		ID: "combined_chat", Kind: hitl.ApprovalOptionLease, Scope: hitl.ApprovalGrantScopeChat,
		Title: "Allow for this chat", Coverage: "both reviewed capabilities",
		ExpiresWhen: "when this chat ends", ReaskWhen: "either capability changes",
		Rung: hitl.ApprovalRungChat, DecisionAction: hitl.ApprovalOptionApprove,
		Authority: []hitl.ApprovalAuthorityDelta{
			{Kind: hitl.AuthorityGrant, Grant: &first},
			{Kind: hitl.AuthorityGrant, Grant: &second},
		},
	}}, hitl.FaceContext{})
	testutil.FailErr(t, "NewApprovalPlan", err)
	resp, err := mgr.RequestCheckpoint(ctx, hitl.CheckpointRequest{
		SessionID: sessionID, Kind: api.CheckpointKindToolApproval,
		ProposedAction: &action, ApprovalPlan: plan,
	})
	testutil.FailErr(t, "RequestCheckpoint", err)
	mgr.Authority.SetApprovalAuthorityInstaller(noopApprovalInstaller{})
	final, err := mgr.Authority.ResolveApprovalOption(ctx, sessionID, resp.CheckpointID, "combined_chat")
	testutil.FailErr(t, "ResolveApprovalOption", err)
	if final.Result == nil || len(final.Result.GrantIDs) != 2 || final.Result.GrantIDs[0] != first.ID || final.Result.GrantIDs[1] != second.ID {
		t.Fatalf("grant ids = %+v", final.Result)
	}
}

func TestApprovalDecisionStampJoinsLaterToolRow(t *testing.T) {
	sqlDB, mgr, sessionID := newTestManager(t)
	ctx := testdbseed.OwnerCaller(t, t.Context(), sqlDB)
	insertSession(t, sqlDB, sessionID)
	resp, err := requestExplicitApprovalCheckpoint(t, ctx, mgr, hitl.CheckpointRequest{
		SessionID: sessionID, Kind: api.CheckpointKindToolApproval, ToolCallID: "call-stamp",
		ProposedAction: &hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool: "command",
				Args: map[string]any{"command": "git status"},
			},
			Presentation: hitl.ActionPresentation{
				Command: "git status",
			},
		},
	})
	testutil.FailErr(t, "request checkpoint", err)
	mgr.Authority.SetApprovalAuthorityInstaller(noopApprovalInstaller{})
	final, err := mgr.Authority.ResolveApprovalOption(ctx, sessionID, resp.CheckpointID, "approve_current_action")
	testutil.FailErr(t, "resolve checkpoint", err)

	sessions := sessionstore.NewSQL(sqlDB)
	testutil.FailErr(t, "append tool row", sessions.Transcript.AppendMessages(ctx, sessionID, api.Message{
		ID: "message-stamp", Role: api.MessageRoleTool,
		ToolResult: &api.ToolResult{ToolCallID: "call-stamp", Tool: "command", Content: "ok"},
	}))
	messages, err := sessions.Transcript.GetMessages(ctx, sessionID)
	testutil.FailErr(t, "get messages", err)
	if len(messages) != 1 || messages[0].ToolResult == nil || messages[0].ToolResult.CheckpointDecision == nil {
		t.Fatalf("checkpoint decision missing: %+v", messages)
	}
	decision := messages[0].ToolResult.CheckpointDecision
	if decision.CheckpointID != final.CheckpointID ||
		decision.Kind != api.CheckpointKindToolApproval ||
		decision.Status != api.CheckpointStatusApproved ||
		decision.Subject != "git status" {
		t.Fatalf("checkpoint decision = %+v, want approved tool_approval for %q", decision, final.CheckpointID)
	}
	var remaining int
	testutil.FailErr(t, "count stamps", sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM checkpoint_decision_stamps`).Scan(&remaining))
	if remaining != 0 {
		t.Fatalf("remaining stamps = %d", remaining)
	}
}

func TestResolveCheckpointGrantBlockedWhenAuthzLedgerFails(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "hitl-seal-fail.db")
	ctx := testdbseed.OwnerCaller(t, context.Background(), sqlDB)
	sessionID := "sess-hitl-1"
	insertSession(t, sqlDB, sessionID)
	mgr := hitl.NewCheckpoints(hitl.NewSQLStore(sqlDB), &events.Publisher{Hub: events.NewMemoryHub()},
		authztest.RejectEvents(t, sqlDB))
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "command",
			Args: map[string]any{"command": "echo hi"},
		},
	}
	grant := hitl.ApprovalGrant{
		ID:            "grant_seal_fail",
		Scope:         hitl.ApprovalGrantScopeChat,
		ChatSessionID: sessionID,
		Title:         hitl.TitleAllowForThisChat,
	}
	presentation, reasons := approvalPlanPresentation()
	plan, err := hitl.NewApprovalPlan(action, hitl.ApprovalStagePreSpawn, hitl.ApprovalSubject{
		Kind:    hitl.ApprovalSubjectAction,
		Title:   "Approve command",
		Targets: []hitl.ApprovalTarget{{Kind: "action", Label: "echo hi"}},
	}, presentation, reasons, []hitl.ApprovalOption{{
		ID: "chat_grant", Kind: hitl.ApprovalOptionLease, Scope: hitl.ApprovalGrantScopeChat,
		Title: hitl.TitleAllowForThisChat, Coverage: "echo hi",
		ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "action changes",
		Rung: hitl.ApprovalRungChat, DecisionAction: hitl.ApprovalOptionApprove,
		Authority: []hitl.ApprovalAuthorityDelta{{Kind: hitl.AuthorityGrant, Grant: &grant}},
	}}, hitl.FaceContext{})
	testutil.FailErr(t, "NewApprovalPlan", err)
	resp, err := mgr.RequestCheckpoint(ctx, hitl.CheckpointRequest{
		SessionID:      sessionID,
		Kind:           api.CheckpointKindToolApproval,
		Type:           hitl.DecisionTypeApprove,
		Title:          "Approve command",
		ProposedAction: &action,
		ApprovalPlan:   plan,
	})
	testutil.FailErr(t, "RequestCheckpoint", err)
	installer := &trackingApprovalInstaller{}
	mgr.Authority.SetApprovalAuthorityInstaller(installer)
	_, err = mgr.Authority.ResolveApprovalOption(ctx, sessionID, resp.CheckpointID, "chat_grant")
	if err == nil || !errors.Is(err, authzledger.ErrSealFailed) {
		t.Fatalf("want ErrSealFailed, got %v", err)
	}
	if installer.installCalls != 1 {
		t.Fatalf("installCalls = %d, want 1", installer.installCalls)
	}
	if installer.rollbackCalls != 1 || len(installer.activeGrants) != 0 {
		t.Fatalf("installed authority leaked after seal failure: rollbacks=%d active=%+v", installer.rollbackCalls, installer.activeGrants)
	}
	var opStatus string
	testutil.FailErr(t, "read approval operation status", sqlDB.QueryRowContext(ctx, `SELECT status FROM approval_operations WHERE checkpoint_id = ?`, resp.CheckpointID).Scan(&opStatus))
	if opStatus != "rolled_back" {
		t.Fatalf("approval operation status = %q, want rolled_back", opStatus)
	}
	final, err := mgr.PollCheckpoint(ctx, resp.CheckpointID)
	testutil.FailErr(t, "PollCheckpoint", err)
	if final.Status != api.CheckpointStatusPending {
		t.Fatalf("approve must not apply when ledger append fails; status = %q", final.Status)
	}
}

func TestRepeatDoesNotChangePlanID(t *testing.T) {
	sqlDB, mgr, sessionID := newTestManager(t)
	ctx := testdbseed.OwnerCaller(t, context.Background(), sqlDB)
	insertSession(t, sqlDB, sessionID)
	base := hitl.CheckpointRequest{
		SessionID: sessionID,
		Kind:      api.CheckpointKindToolApproval,
		Type:      hitl.DecisionTypeApprove,
		Title:     "Approve command",
		ProposedAction: &hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool: "command",
				Args: map[string]any{"command": "echo hi"},
			},
		},
	}
	respBase, err := requestExplicitApprovalCheckpoint(t, ctx, mgr, base)
	testutil.FailErr(t, "RequestCheckpoint base", err)
	respRepeat, err := requestExplicitApprovalCheckpoint(t, ctx, mgr, hitl.CheckpointRequest{
		SessionID:      base.SessionID,
		Kind:           base.Kind,
		Type:           base.Type,
		Title:          base.Title,
		ProposedAction: base.ProposedAction,
		Repeat: &hitl.RepeatContext{
			ReasonKey: "authority_misuse:aws-cli/s3-remove-bucket",
			Count:     2,
			Subjects:  []string{"aws s3 rb s3://a"},
		},
	})
	testutil.FailErr(t, "RequestCheckpoint repeat", err)
	pending, err := mgr.ListPending(ctx, sessionID, nil)
	testutil.FailErr(t, "ListPending", err)
	var planBase, planRepeat string
	for _, row := range pending {
		if row.ID == respBase.CheckpointID && row.ToolApproval != nil {
			planBase = row.ToolApproval.Plan.ID
		}
		if row.ID == respRepeat.CheckpointID && row.ToolApproval != nil {
			planRepeat = row.ToolApproval.Plan.ID
		}
	}
	if planBase == "" || planRepeat == "" {
		t.Fatalf("plans missing: base=%q repeat=%q pending=%d", planBase, planRepeat, len(pending))
	}
	if planBase != planRepeat {
		t.Fatalf("plan id changed with repeat: base=%q repeat=%q", planBase, planRepeat)
	}
}

func TestManagerResolveExactReplayReturnsCommittedDecision(t *testing.T) {
	sqlDB, mgr, sessionID := newTestManager(t)
	ctx := testdbseed.OwnerCaller(t, context.Background(), sqlDB)
	insertSession(t, sqlDB, sessionID)

	resp, err := requestExplicitApprovalCheckpoint(t, ctx, mgr, hitl.CheckpointRequest{
		SessionID: sessionID,
		Kind:      api.CheckpointKindToolApproval,
		ProposedAction: &hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool: "command",
			},
		},
	})
	testutil.FailErr(t, "mgr.RequestCheckpoint failed", err)
	approveCurrentOption(t, ctx, mgr, sessionID, resp.CheckpointID)
	replayed, err := mgr.Authority.ResolveApprovalOption(ctx, sessionID, resp.CheckpointID, "approve_current_action")
	testutil.FailErr(t, "replay approval option", err)
	if replayed.Status != api.CheckpointStatusApproved || replayed.Result == nil || replayed.Result.OptionID != "approve_current_action" {
		t.Fatalf("replayed = %+v", replayed)
	}
}

type trackingApprovalInstaller struct {
	installCalls  int
	rollbackCalls int
	activeGrants  map[string]hitl.ApprovalGrant
}

func (i *trackingApprovalInstaller) InstallApprovalOption(_ context.Context, _ string, option hitl.ApprovalOption) (func(), error) {
	i.installCalls++
	if i.activeGrants == nil {
		i.activeGrants = map[string]hitl.ApprovalGrant{}
	}
	var installedIDs []string
	for _, delta := range option.Authority {
		if delta.Grant != nil {
			i.activeGrants[delta.Grant.ID] = *delta.Grant
			installedIDs = append(installedIDs, delta.Grant.ID)
		}
	}
	return func() {
		i.rollbackCalls++
		for _, id := range installedIDs {
			delete(i.activeGrants, id)
		}
	}, nil
}

func TestResolveApprovalOptionPathScopeReplay(t *testing.T) {
	const sessionID = "sess-path-scope-replay"
	storePath := filepath.Join(t.TempDir(), "path-scope-replay.db")
	sqlDB := testdbfixture.OpenPath(t, storePath)
	ctx := testdbseed.OwnerCaller(t, t.Context(), sqlDB)
	insertSession(t, sqlDB, sessionID)
	mgr := hitl.NewCheckpoints(hitl.NewSQLStore(sqlDB), &events.Publisher{Hub: events.NewMemoryHub()},
		authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(sqlDB)}})
	t.Cleanup(func() {
		testutil.FailErr(t, "stop checkpoint expiries", mgr.StopExpiryTimers(context.Background()))
	})

	targetPath := pathgrant.Canonical("/workspace/dir/file.txt")
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: "read_file", Args: map[string]any{"path": targetPath}},
		Scope:      hitl.ActionScope{SessionID: sessionID, RootSessionID: sessionID, ProjectID: testdbseed.DefaultProjectID},
	}
	grant := hitl.ApprovalGrant{
		ID: "grant_path_chat", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: sessionID, ProjectID: testdbseed.DefaultProjectID,
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryPath,
			Pattern:  targetPath,
			Path:     &pathgrant.Path{Path: targetPath, Access: pathgrant.AccessRead, Tree: false},
		},
		Title: hitl.TitleAllowForThisChat, Coverage: "read file", ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "a different path is requested",
	}
	widening := &gate.Decision{
		Primary: api.GateCapabilityWidening,
		Posture: gate.PostureBalanced,
		Cited:   []gate.Fact{{Gate: api.GateCapabilityWidening, Key: "path", Value: targetPath, Source: "host"}},
	}
	primary, cited, reasons := hitl.PresentDecision(widening)
	plan, err := hitl.NewApprovalPlanWithPathSubjects(action, hitl.ApprovalStagePreSpawn,
		hitl.ApprovalSubject{
			Kind:    hitl.ApprovalSubjectPathAccess,
			Title:   "Allow path access",
			Targets: []hitl.ApprovalTarget{{Kind: "path", Label: targetPath, Details: map[string]any{"access": "read"}}},
		},
		hitl.ApprovalPresentation{Action: "Access path", Impact: "Read the requested file.", Gate: primary, Cited: cited},
		reasons,
		[]hitl.ApprovalOption{hitl.GrantOption(hitl.ApprovalGrantOffer{
			ID: grant.ID, Rung: hitl.ApprovalRungChat, Scope: grant.Scope, Title: grant.Title, Coverage: grant.Coverage,
			ExpiresWhen: grant.ExpiresWhen, ReaskWhen: grant.ReaskWhen, Grant: grant,
			Authority: []hitl.ApprovalAuthorityDelta{{Kind: hitl.AuthorityGrant, Grant: &grant}},
		})},
		[]hitl.ApprovalPathSubject{{Path: targetPath, Access: pathgrant.AccessRead}},
		hitl.FaceContext{},
	)
	testutil.FailErr(t, "NewApprovalPlanWithPathSubjects", err)

	resp, err := mgr.RequestCheckpoint(ctx, hitl.CheckpointRequest{
		SessionID: sessionID, Kind: api.CheckpointKindToolApproval,
		ProposedAction: &action, ApprovalPlan: plan, Decision: widening,
	})
	testutil.FailErr(t, "RequestCheckpoint", err)

	installer := &trackingApprovalInstaller{}
	mgr.Authority.SetApprovalAuthorityInstaller(installer)

	first, err := mgr.Authority.ResolveApprovalOptionBy(ctx, sessionID, resp.CheckpointID, grant.ID, hitl.HumanApproval().WithPathRungs([]int{0}))
	testutil.FailErr(t, "initial resolve", err)
	if first.Status != api.CheckpointStatusApproved || installer.installCalls != 1 {
		t.Fatalf("initial resolve = (%s, installs=%d), want approved and 1 install", first.Status, installer.installCalls)
	}

	// Identical retry returns the stored decision without reinstalling authority.
	identical, err := mgr.Authority.ResolveApprovalOptionBy(ctx, sessionID, resp.CheckpointID, grant.ID, hitl.HumanApproval().WithPathRungs([]int{0}))
	testutil.FailErr(t, "identical retry", err)
	if identical.Status != api.CheckpointStatusApproved || identical.Result == nil || identical.Result.OptionID != grant.ID {
		t.Fatalf("identical retry = %+v, want stored approved decision", identical)
	}
	if installer.installCalls != 1 {
		t.Fatalf("identical retry installed authority again: installs=%d", installer.installCalls)
	}

	// A different folder scope for the same option reports a conflict and never installs again.
	if _, err := mgr.Authority.ResolveApprovalOptionBy(ctx, sessionID, resp.CheckpointID, grant.ID, hitl.HumanApproval().WithPathRungs([]int{1})); !errors.Is(err, hitl.ErrCheckpointNotPending) {
		t.Fatalf("different scope error = %v, want ErrCheckpointNotPending", err)
	}
	if installer.installCalls != 1 {
		t.Fatalf("different scope installed authority again: installs=%d", installer.installCalls)
	}

	// After a restart, the persisted folder scope still distinguishes exact retries from conflicts.
	restartedDB := testdbfixture.OpenPath(t, storePath)
	restartedCtx := testdbseed.OwnerCaller(t, t.Context(), restartedDB)
	restartedMgr := hitl.NewCheckpoints(hitl.NewSQLStore(restartedDB), &events.Publisher{Hub: events.NewMemoryHub()},
		authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(restartedDB)}})
	t.Cleanup(func() {
		testutil.FailErr(t, "stop restarted checkpoint expiries", restartedMgr.StopExpiryTimers(context.Background()))
	})
	restartedInstaller := &trackingApprovalInstaller{}
	restartedMgr.Authority.SetApprovalAuthorityInstaller(restartedInstaller)

	afterRestart, err := restartedMgr.Authority.ResolveApprovalOptionBy(restartedCtx, sessionID, resp.CheckpointID, grant.ID, hitl.HumanApproval().WithPathRungs([]int{0}))
	testutil.FailErr(t, "identical retry after restart", err)
	if afterRestart.Status != api.CheckpointStatusApproved || afterRestart.Result == nil || afterRestart.Result.OptionID != grant.ID {
		t.Fatalf("identical retry after restart = %+v, want stored approved decision", afterRestart)
	}
	if _, err := restartedMgr.Authority.ResolveApprovalOptionBy(restartedCtx, sessionID, resp.CheckpointID, grant.ID, hitl.HumanApproval().WithPathRungs([]int{1})); !errors.Is(err, hitl.ErrCheckpointNotPending) {
		t.Fatalf("different scope after restart error = %v, want ErrCheckpointNotPending", err)
	}
	if restartedInstaller.installCalls != 0 {
		t.Fatalf("restarted retries installed authority: installs=%d", restartedInstaller.installCalls)
	}
}

func TestManagerRequiresPlanOptionForToolApproval(t *testing.T) {
	sqlDB, mgr, sessionID := newTestManager(t)
	ctx := testdbseed.OwnerCaller(t, context.Background(), sqlDB)
	insertSession(t, sqlDB, sessionID)
	resp, err := requestExplicitApprovalCheckpoint(t, ctx, mgr, hitl.CheckpointRequest{
		SessionID: sessionID, Kind: api.CheckpointKindToolApproval,
		ProposedAction: &hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool: "command",
			},
		},
	})
	testutil.FailErr(t, "RequestCheckpoint", err)
	_, err = mgr.ResolveCheckpoint(ctx, sessionID, resp.CheckpointID, api.CheckpointKindToolApproval, &hitl.DecisionResult{Approved: true}, nil)
	if !errors.Is(err, hitl.ErrApprovalOptionRequired) {
		t.Fatalf("err = %v, want ErrApprovalOptionRequired", err)
	}
}
