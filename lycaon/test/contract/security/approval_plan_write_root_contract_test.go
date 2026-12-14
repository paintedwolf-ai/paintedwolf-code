package contract_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/authzcontext"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

// newApprovalPlanStore also returns a context bound to the store's host owner,
// the person whose answer settles a card.
func newApprovalPlanStore(t *testing.T, sessionID string) (*hitl.SQLStore, authzcontext.LedgerRecorder, context.Context) {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSessionWithRoot(t, sqlDB, sessionID, testdbseed.DefaultProjectID, t.TempDir())
	return hitl.NewSQLStore(sqlDB), authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(sqlDB)}}, testdbseed.OwnerCaller(t, t.Context(), sqlDB)
}

type approvalPlanEvents struct{ events chan api.CheckpointEvent }

func (e approvalPlanEvents) PublishCheckpoint(_ context.Context, _, _ string, event api.CheckpointEvent) {
	if event.Status == api.CheckpointStatusPending {
		e.events <- event
	}
}

func (approvalPlanEvents) PublishAttention(context.Context) {}

type writeRootPlanInstaller struct {
	gate *settings.RuleApprovalGate
}

func (i writeRootPlanInstaller) InstallApprovalOption(_ context.Context, checkpointID string, option hitl.ApprovalOption) (func(), error) {
	var installed []string
	rollback := func() {
		for _, id := range installed {
			_, _ = i.gate.RevokeGrantInstalledBy(id, checkpointID)
		}
	}
	for _, delta := range option.Authority {
		if delta.Kind != hitl.AuthorityGrant || delta.Grant == nil ||
			delta.Grant.Predicate.Category != hitl.ApprovalGrantCategoryPath {
			continue
		}
		grant := *delta.Grant
		grant.OwnerOperationID = checkpointID
		created, err := i.gate.ApplyGrant(grant)
		if err != nil {
			rollback()
			return nil, err
		}
		if created {
			installed = append(installed, grant.ID)
		}
	}
	return rollback, nil
}

func setupWriteRootAuthority(t *testing.T, mgr *hitl.Checkpoints) (*approvalstate.SandboxPathGrantRuntime, *settings.RuleApprovalGate) {
	t.Helper()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "open approval store", err)
	ruleGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	runtime := approvalstate.NewSandboxPathGrantRuntime()
	runtime.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessWrite)
	mgr.Authority.SetApprovalAuthorityInstaller(writeRootPlanInstaller{gate: ruleGate})
	return runtime, ruleGate
}

type writeRootAuthOutcome struct {
	result command.SandboxWriteRootResult
	err    error
}

// missingChildOutsideProject returns a non-existent leaf path beneath a real,
// accessible outside parent directory so creation-parent preflight is exercised
// without depending on host-specific root paths.
func missingChildOutsideProject(t *testing.T, leaf string) string {
	t.Helper()
	parent := pathgrant.Canonical(t.TempDir())
	if parent == "" {
		t.Fatalf("canonical temp dir is empty")
	}
	return filepath.Join(parent, leaf)
}

func awaitPendingWriteRootEvent(t *testing.T, ctx context.Context, events <-chan api.CheckpointEvent, outcomeCh <-chan writeRootAuthOutcome) api.CheckpointEvent {
	t.Helper()
	select {
	case event := <-events:
		return event
	case out := <-outcomeCh:
		t.Fatalf("broker.Authorize returned before raising a card: result=%+v err=%v", out.result, out.err)
		return api.CheckpointEvent{}
	case <-ctx.Done():
		t.Fatalf("context canceled before write-root card arrived: %v", ctx.Err())
		return api.CheckpointEvent{}
	}
}

func awaitWriteRootOutcome(t *testing.T, ctx context.Context, outcomeCh <-chan writeRootAuthOutcome) command.SandboxWriteRootResult {
	t.Helper()
	select {
	case out := <-outcomeCh:
		testutil.FailErr(t, "broker.Authorize", out.err)
		return out.result
	case <-ctx.Done():
		t.Fatalf("context canceled waiting for broker.Authorize result: %v", ctx.Err())
		return command.SandboxWriteRootResult{}
	}
}

// TestWriteRootCardAlwaysHasAnOption requires a task overlay when authority minting returns nothing.
func TestWriteRootCardAlwaysHasAnOption(t *testing.T) {
	events := make(chan api.CheckpointEvent, 1)
	store, rec, owner := newApprovalPlanStore(t, "session-floor")
	mgr := hitl.NewCheckpoints(store, approvalPlanEvents{events: events}, rec)
	mgr.SetCheckpointExpiry(func() time.Duration { return 0 })
	runtime, _ := setupWriteRootAuthority(t, mgr)
	broker := &session.WriteRootCheckpointBroker{
		Checkpoints: mgr, Runtime: runtime,
		Posture: func(string) gate.Posture { return gate.PostureStrict },
	}
	project, outside := t.TempDir(), missingChildOutsideProject(t, "floor-cache")
	outcomeCh := make(chan writeRootAuthOutcome, 1)
	go func() {
		result, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
			SessionID: "session-floor", ProjectDir: project, ToolCallID: "floor-call", Command: "build",
			ProposedWriteRoot: outside,
		})
		outcomeCh <- writeRootAuthOutcome{result: result, err: err}
	}()
	event := awaitPendingWriteRootEvent(t, t.Context(), events, outcomeCh)
	if event.ToolApproval == nil || len(event.ToolApproval.Plan.Options) == 0 {
		t.Fatalf("floor card missing options: %+v", event.ToolApproval)
	}
	plan := event.ToolApproval.Plan
	chat := slices.IndexFunc(plan.Options, func(o api.ApprovalOption) bool {
		return o.Rung == api.ApprovalOptionRung(hitl.ApprovalRungChat)
	})
	if chat < 0 {
		t.Fatalf("floor card has no chat rung: %+v", plan.Options)
	}
	if plan.Options[chat].Title != hitl.TitleAllowForThisChat {
		t.Fatalf("floor title = %q", plan.Options[chat].Title)
	}
	if plan.RecommendedOptionID != plan.Options[chat].ID {
		t.Fatalf("face = %q, want %q", plan.RecommendedOptionID, plan.Options[chat].ID)
	}
	_, err := resolveExactPath(owner, mgr, "session-floor", event, plan.Options[chat].ID)
	testutil.FailErr(t, "resolve floor option", err)
	result := awaitWriteRootOutcome(t, t.Context(), outcomeCh)
	if !result.Raised || !result.Authorized || result.Denied || result.ProposedWriteRoot != outside {
		t.Fatalf("result = %+v, want raised authorized %q", result, outside)
	}
}

type unexpectedApproval struct{ cancel context.CancelFunc }

func (e unexpectedApproval) PublishCheckpoint(_ context.Context, _, _ string, event api.CheckpointEvent) {
	if event.Status == api.CheckpointStatusPending {
		e.cancel()
	}
}

func (unexpectedApproval) PublishAttention(context.Context) {}

func TestWriteRootBrokerHomeChildrenWithApprovalsDisabled(t *testing.T) {
	home := pathgrant.Canonical(t.TempDir())
	t.Setenv("HOME", home)
	for _, child := range []string{"cache", ".tool"} {
		t.Run(child, func(t *testing.T) {
			path := filepath.Join(home, child)
			store, rec, _ := newApprovalPlanStore(t, "session")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			broker := &session.WriteRootCheckpointBroker{
				Checkpoints:       hitl.NewCheckpoints(store, unexpectedApproval{cancel}, rec),
				Runtime:           approvalstate.NewSandboxPathGrantRuntime(),
				ApprovalsDisabled: func(string) bool { return true },
			}
			result, err := broker.Authorize(ctx, command.SandboxWriteRootAsk{
				SessionID: "session", ProjectDir: t.TempDir(), ToolCallID: "mkdir",
				Command: "mkdir -p " + path, ProposedWriteRoot: path,
			})
			testutil.FailErr(t, "authorize ordinary home child", err)
			if result.Raised || !result.Authorized || result.ProposedWriteRoot != path {
				t.Fatalf("home child authorization = %+v, want %q without a checkpoint", result, path)
			}
		})
	}
}

func TestWriteRootBrokerRaisesBalancedCardOutsideRoots(t *testing.T) {
	events := make(chan api.CheckpointEvent, 1)
	store, rec, owner := newApprovalPlanStore(t, "session-balanced-outside-roots")
	mgr := hitl.NewCheckpoints(store, approvalPlanEvents{events: events}, rec)
	mgr.SetCheckpointExpiry(func() time.Duration { return 0 })
	runtime, _ := setupWriteRootAuthority(t, mgr)
	broker := &session.WriteRootCheckpointBroker{
		Checkpoints: mgr, Runtime: runtime,
		Posture: func(string) gate.Posture { return gate.PostureBalanced },
	}
	blocked := missingChildOutsideProject(t, "outside-root")
	outcomeCh := make(chan writeRootAuthOutcome, 1)
	go func() {
		result, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
			SessionID: "session-balanced-outside-roots", ProjectDir: t.TempDir(),
			ToolCallID: "mkdir-tool", Command: "mkdir -p " + blocked, ProposedWriteRoot: blocked,
		})
		outcomeCh <- writeRootAuthOutcome{result: result, err: err}
	}()
	event := awaitPendingWriteRootEvent(t, t.Context(), events, outcomeCh)
	if event.ToolApproval == nil || event.ToolApproval.Plan.Subject.Kind != api.ApprovalSubjectKind(hitl.ApprovalSubjectPathAccess) {
		t.Fatalf("outside-root write must raise a card: %+v", event.ToolApproval)
	}
	if event.ToolApproval.Plan.Subject.Targets[0].Label != blocked {
		t.Fatalf("card target = %q want %q", event.ToolApproval.Plan.Subject.Targets[0].Label, blocked)
	}
	_, err := resolveExactPath(owner, mgr, "session-balanced-outside-roots", event, event.ToolApproval.Plan.Options[0].ID)
	testutil.FailErr(t, "resolve outside-root option", err)
	result := awaitWriteRootOutcome(t, t.Context(), outcomeCh)
	if !result.Raised || !result.Authorized || result.ProposedWriteRoot != blocked {
		t.Fatalf("result = %+v", result)
	}
}

func TestAdvancedOffGrantsWriteRootWithoutCard(t *testing.T) {
	t.Parallel()
	store, rec, _ := newApprovalPlanStore(t, "session")
	mgr := hitl.NewCheckpoints(store, approvalPlanEvents{events: make(chan api.CheckpointEvent, 1)}, rec)
	runtime := approvalstate.NewSandboxPathGrantRuntime()
	broker := &session.WriteRootCheckpointBroker{
		Checkpoints: mgr, Runtime: runtime, ApprovalsDisabled: func(string) bool { return true },
	}
	project, outside := t.TempDir(), missingChildOutsideProject(t, "cache")
	result, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "session", ProjectDir: project, ToolCallID: "call", Command: "build",
		ProposedWriteRoot: outside,
	})
	testutil.FailErr(t, "await write root with approvals disabled", err)
	if result.Raised || !result.Authorized {
		t.Fatalf("result = %+v", result)
	}
	pending, err := mgr.ListPending(t.Context(), "session", nil)
	testutil.FailErr(t, "list pending", err)
	if len(pending) != 0 {
		t.Fatalf("pending = %d", len(pending))
	}
}

func TestWriteRootUsesToolApprovalPlanAndInstallsBeforeRelease(t *testing.T) {
	events := make(chan api.CheckpointEvent, 1)
	store, rec, owner := newApprovalPlanStore(t, "session")
	mgr := hitl.NewCheckpoints(store, approvalPlanEvents{events: events}, rec)
	mgr.SetCheckpointExpiry(func() time.Duration { return 0 })
	runtime, approvals := setupWriteRootAuthority(t, mgr)
	broker := &session.WriteRootCheckpointBroker{
		Checkpoints: mgr, Runtime: runtime, Posture: func(string) gate.Posture { return gate.PostureStrict },
	}
	project, outside := t.TempDir(), missingChildOutsideProject(t, "cache")

	outcomeCh := make(chan writeRootAuthOutcome, 1)
	go func() {
		result, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
			SessionID: "session", ProjectDir: project, ToolCallID: "call",
			ToolName: "verify", Command: "build",
			ProposedWriteRoot: outside,
		})
		outcomeCh <- writeRootAuthOutcome{result: result, err: err}
	}()

	event := awaitPendingWriteRootEvent(t, t.Context(), events, outcomeCh)
	if event.Kind != api.CheckpointKindToolApproval || event.ToolApproval == nil {
		t.Fatalf("event = %+v", event)
	}
	plan := event.ToolApproval.Plan
	if plan.Presentation.Command != "build" {
		t.Fatalf("presentation.command = %q want build", plan.Presentation.Command)
	}
	if plan.Presentation.Tool != "verify" {
		t.Fatalf("presentation.tool = %q want verify", plan.Presentation.Tool)
	}
	if _, ok := plan.Subject.Targets[0].Details["command"]; ok {
		t.Fatalf("write-root target details must not duplicate presentation.command: %+v", plan.Subject.Targets[0].Details)
	}
	// Write-root offers this action and a chat lease, so no quiet rung is minted.
	var affirmative []api.ApprovalOption
	var quiet int
	for _, opt := range plan.Options {
		if opt.Kind == api.ApprovalOptionKind(hitl.ApprovalOptionQuiet) {
			quiet++
			continue
		}
		affirmative = append(affirmative, opt)
	}
	if plan.Subject.Kind != api.ApprovalSubjectKind(hitl.ApprovalSubjectPathAccess) || len(affirmative) == 0 {
		t.Fatalf("plan = %+v", plan)
	}
	if quiet != 0 {
		t.Fatalf("write-root card with task lease unexpectedly carried quiet rung: %+v", plan.Options)
	}
	lease := slices.IndexFunc(affirmative, func(opt api.ApprovalOption) bool {
		return opt.Kind == api.ApprovalOptionKind(hitl.ApprovalOptionLease)
	})
	if lease < 0 {
		t.Fatalf("write-root card offers no lease: %+v", plan.Options)
	}
	_, err := resolveExactPath(owner, mgr, "session", event, affirmative[lease].ID)
	testutil.FailErr(t, "resolve write-root option", err)
	approvedRoot := plan.Subject.Targets[0].Label
	installed := false
	for _, grant := range approvals.PathGrants("session", "") {
		installed = installed || pathgrant.CoversCanonicalTarget(grant, approvedRoot, pathgrant.AccessWrite)
	}
	if !installed {
		t.Fatalf("write-root authority was not installed before release")
	}
	result := awaitWriteRootOutcome(t, t.Context(), outcomeCh)
	if !result.Raised || !result.Authorized || result.Denied {
		t.Fatalf("result = %+v", result)
	}
}

func TestWriteRootRulesEnforceDenyAndRouteAskThroughGate(t *testing.T) {
	store, rec, owner := newApprovalPlanStore(t, "session")
	events := make(chan api.CheckpointEvent, 1)
	mgr := hitl.NewCheckpoints(store, approvalPlanEvents{events: events}, rec)
	mgr.SetCheckpointExpiry(func() time.Duration { return 0 })
	runtime, _ := setupWriteRootAuthority(t, mgr)
	project, outside := t.TempDir(), missingChildOutsideProject(t, "rule-cache")

	denyBroker := &session.WriteRootCheckpointBroker{
		Checkpoints: mgr, Runtime: runtime,
		Rule: func(context.Context, string, string, string) (settings.ApprovalRule, bool) {
			return settings.ApprovalRule{
				Category: settings.ApprovalCategoryPath,
				Effect:   settings.ApprovalEffectDeny,
			}, true
		},
	}
	denied, err := denyBroker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "session", ProjectDir: project, ToolCallID: "deny-call", Command: "build",
		ProposedWriteRoot: outside,
	})
	testutil.FailErr(t, "deny write-root rule", err)
	if !denied.Denied || denied.Raised || denied.Authorized {
		t.Fatalf("deny result = %+v", denied)
	}

	askBroker := &session.WriteRootCheckpointBroker{
		Checkpoints: mgr, Runtime: runtime,
		Rule: func(context.Context, string, string, string) (settings.ApprovalRule, bool) {
			return settings.ApprovalRule{
				Category: settings.ApprovalCategoryPath,
				Pattern:  outside,
				Effect:   settings.ApprovalEffectAsk,
			}, true
		},
		Posture: func(string) gate.Posture { return gate.PostureLight },
	}
	outcomeCh := make(chan writeRootAuthOutcome, 1)
	go func() {
		result, err := askBroker.Authorize(t.Context(), command.SandboxWriteRootAsk{
			SessionID: "session", ProjectDir: project, ToolCallID: "ask-call", Command: "build",
			ProposedWriteRoot: outside,
		})
		outcomeCh <- writeRootAuthOutcome{result: result, err: err}
	}()
	event := awaitPendingWriteRootEvent(t, t.Context(), events, outcomeCh)
	if event.ToolApproval == nil || event.ToolApproval.Plan.Presentation.Gate != api.GateUserRule {
		t.Fatalf("ask-rule event = %+v", event)
	}
	_, err = resolveExactPath(owner, mgr, "session", event, event.ToolApproval.Plan.Options[0].ID)
	testutil.FailErr(t, "resolve ask-rule checkpoint", err)
	result := awaitWriteRootOutcome(t, t.Context(), outcomeCh)
	if !result.Raised || !result.Authorized || result.Denied {
		t.Fatalf("ask result = %+v", result)
	}
}

// resolveExactPath answers a card at the exact path it shows: rung 0 for each
// path subject.
func resolveExactPath(ctx context.Context, mgr *hitl.Checkpoints, sessionID string, event api.CheckpointEvent, optionID string) (*hitl.CheckpointResponse, error) {
	rungs := make([]int, len(event.ToolApproval.Plan.PathSubjects))
	return mgr.Authority.ResolveApprovalOptionBy(ctx, sessionID, event.ID, optionID, hitl.HumanApproval().WithPathRungs(rungs))
}
