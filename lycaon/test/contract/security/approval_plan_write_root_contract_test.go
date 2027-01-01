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
	gate    *settings.RuleApprovalGate
	entered chan struct{}
	release <-chan struct{}
}

func (i writeRootPlanInstaller) InstallApprovalOption(_ context.Context, checkpointID string, option hitl.ApprovalOption) (func(), error) {
	if i.entered != nil {
		close(i.entered)
		<-i.release
	}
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

// TestWriteRootCardAlwaysHasAnOption requires a task overlay when authority minting returns nothing.
func TestWriteRootCardAlwaysHasAnOption(t *testing.T) {
	events := make(chan api.CheckpointEvent, 1)
	store, rec, owner := newApprovalPlanStore(t, "session-floor")
	mgr := hitl.NewCheckpoints(store, approvalPlanEvents{events: events}, rec)
	mgr.SetCheckpointExpiry(func() time.Duration { return 0 })
	runtime, _ := setupWriteRootAuthority(t, mgr)
	broker := &session.WriteRootCheckpointBroker{
		Authority:   settings.BypassApprovalGate{},
		Store:       testutil.StandaloneChats{},
		Checkpoints: mgr, Runtime: runtime,
		Posture: func(string) gate.Posture { return gate.PostureStrict },
	}
	project, outside := t.TempDir(), "/Users/approval-plan-contract/floor-cache"
	type authResult struct {
		result command.SandboxWriteRootResult
		err    error
	}
	resultCh := make(chan authResult, 1)
	go func() {
		result, err := broker.Authorize(context.Background(), command.SandboxWriteRootAsk{
			SessionID: "session-floor", ProjectDir: project, ToolCallID: "floor-call", Command: "build",
			ProposedWriteRoot: outside,
		})
		resultCh <- authResult{result: result, err: err}
	}()
	var event api.CheckpointEvent
	select {
	case event = <-events:
	case got := <-resultCh:
		t.Fatalf("Authorize returned before raising a card: result=%+v err=%v", got.result, got.err)
	}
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
	<-resultCh
}

type unexpectedApproval struct{ cancel context.CancelFunc }

func (e unexpectedApproval) PublishCheckpoint(_ context.Context, _, _ string, event api.CheckpointEvent) {
	if event.Status == api.CheckpointStatusPending {
		e.cancel()
	}
}

func (unexpectedApproval) PublishAttention(context.Context) {}

func TestWriteRootBrokerHomeChildrenWithApprovalsDisabled(t *testing.T) {
	const home = "/Users/approval-plan-contract"
	t.Setenv("HOME", home)
	for _, child := range []string{"cache", ".tool"} {
		t.Run(child, func(t *testing.T) {
			path := filepath.Join(home, child)
			store, rec, _ := newApprovalPlanStore(t, "session")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			broker := &session.WriteRootCheckpointBroker{
				Authority:         settings.BypassApprovalGate{},
				Store:             testutil.StandaloneChats{},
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
		Authority:   settings.BypassApprovalGate{},
		Store:       testutil.StandaloneChats{},
		Checkpoints: mgr, Runtime: runtime,
		Posture: func(string) gate.Posture { return gate.PostureBalanced },
	}
	blocked := "/Users/approval-plan-contract/outside-root"
	resultCh := make(chan command.SandboxWriteRootResult, 1)
	go func() {
		result, _ := broker.Authorize(context.Background(), command.SandboxWriteRootAsk{
			SessionID: "session-balanced-outside-roots", ProjectDir: t.TempDir(),
			ToolCallID: "mkdir-tool", Command: "mkdir -p " + blocked, ProposedWriteRoot: blocked,
		})
		resultCh <- result
	}()
	var event api.CheckpointEvent
	select {
	case event = <-events:
	case result := <-resultCh:
		t.Fatalf("outside-root write returned without a card: %+v", result)
	}
	if event.ToolApproval == nil || event.ToolApproval.Plan.Subject.Kind != api.ApprovalSubjectKind(hitl.ApprovalSubjectPathAccess) {
		t.Fatalf("outside-root write must raise a card: %+v", event.ToolApproval)
	}
	if event.ToolApproval.Plan.Subject.Targets[0].Label != blocked {
		t.Fatalf("card target = %q want %q", event.ToolApproval.Plan.Subject.Targets[0].Label, blocked)
	}
	_, err := resolveExactPath(owner, mgr, "session-balanced-outside-roots", event, event.ToolApproval.Plan.Options[0].ID)
	testutil.FailErr(t, "resolve outside-root option", err)
	result := <-resultCh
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
		Authority:   settings.BypassApprovalGate{},
		Store:       testutil.StandaloneChats{},
		Checkpoints: mgr, Runtime: runtime, ApprovalsDisabled: func(string) bool { return true },
	}
	project, outside := t.TempDir(), "/Users/approval-plan-contract/cache"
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
	installEntered := make(chan struct{})
	installRelease := make(chan struct{})
	mgr.Authority.SetApprovalAuthorityInstaller(writeRootPlanInstaller{
		gate:    approvals,
		entered: installEntered,
		release: installRelease,
	})
	broker := &session.WriteRootCheckpointBroker{
		Authority:   settings.BypassApprovalGate{},
		Store:       testutil.StandaloneChats{},
		Checkpoints: mgr, Runtime: runtime, Posture: func(string) gate.Posture { return gate.PostureStrict },
	}
	project, outside := t.TempDir(), "/Users/approval-plan-contract/cache"

	approvedRootCh := make(chan string, 1)
	type waiterOutcome struct {
		result             command.SandboxWriteRootResult
		err                error
		installedAtRelease bool
	}
	waiterCh := make(chan waiterOutcome, 1)
	go func() {
		result, err := broker.Authorize(context.Background(), command.SandboxWriteRootAsk{
			SessionID: "session", ProjectDir: project, ToolCallID: "call",
			ToolName: "verify", Command: "build",
			ProposedWriteRoot: outside,
		})
		targetRoot := <-approvedRootCh
		installedAtRelease := false
		for _, grant := range approvals.PathGrants("session", "") {
			if pathgrant.CoversCanonicalTarget(grant, targetRoot, pathgrant.AccessWrite) {
				installedAtRelease = true
				break
			}
		}
		waiterCh <- waiterOutcome{result: result, err: err, installedAtRelease: installedAtRelease}
	}()

	event := <-events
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
	approvedRoot := plan.Subject.Targets[0].Label
	approvedRootCh <- approvedRoot

	resolveErrCh := make(chan error, 1)
	go func() {
		_, err := resolveExactPath(owner, mgr, "session", event, affirmative[lease].ID)
		resolveErrCh <- err
	}()

	// Hold grant installation and confirm the waiter stays blocked until installation completes.
	<-installEntered
	select {
	case out := <-waiterCh:
		close(installRelease)
		t.Fatalf("waiter was released before write-root grant installation finished: %+v", out)
	default:
	}
	for _, grant := range approvals.PathGrants("session", "") {
		if pathgrant.CoversCanonicalTarget(grant, approvedRoot, pathgrant.AccessWrite) {
			close(installRelease)
			t.Fatalf("write-root grant appeared before held installer ran")
		}
	}

	close(installRelease)
	testutil.FailErr(t, "resolve write-root option", <-resolveErrCh)
	outcome := <-waiterCh
	testutil.FailErr(t, "await write-root result", outcome.err)
	if !outcome.installedAtRelease {
		t.Fatalf("write-root authority was not installed at the moment the waiter was released")
	}
	if !outcome.result.Raised || !outcome.result.Authorized || outcome.result.Denied {
		t.Fatalf("result = %+v", outcome.result)
	}
}

func TestPathRulesForAWrittenFolderDenyOrAsk(t *testing.T) {
	store, rec, owner := newApprovalPlanStore(t, "session")
	events := make(chan api.CheckpointEvent, 1)
	mgr := hitl.NewCheckpoints(store, approvalPlanEvents{events: events}, rec)
	mgr.SetCheckpointExpiry(func() time.Duration { return 0 })
	runtime, _ := setupWriteRootAuthority(t, mgr)
	project, outside := t.TempDir(), "/Users/approval-plan-contract/rule-cache"

	denyBroker := &session.WriteRootCheckpointBroker{
		Store:       testutil.StandaloneChats{},
		Checkpoints: mgr, Runtime: runtime,
		Authority: settingstest.Gate(t, settings.ApprovalRule{Category: settings.ApprovalCategoryPath, Pattern: outside, Effect: settings.ApprovalEffectDeny}),
	}
	denied, err := denyBroker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "session", ProjectDir: project, ToolCallID: "deny-call", Command: "build",
		ProposedWriteRoot: outside,
	})
	testutil.FailErr(t, "deny path rule", err)
	if !denied.Denied || denied.Raised || denied.Authorized {
		t.Fatalf("deny result = %+v", denied)
	}

	askBroker := &session.WriteRootCheckpointBroker{
		Store:       testutil.StandaloneChats{},
		Checkpoints: mgr, Runtime: runtime,
		Authority: settingstest.Gate(t, settings.ApprovalRule{Category: settings.ApprovalCategoryPath, Pattern: outside, Effect: settings.ApprovalEffectAsk}),
		Posture:   func(string) gate.Posture { return gate.PostureLight },
	}
	resultCh := make(chan command.SandboxWriteRootResult, 1)
	go func() {
		result, _ := askBroker.Authorize(context.Background(), command.SandboxWriteRootAsk{
			SessionID: "session", ProjectDir: project, ToolCallID: "ask-call", Command: "build",
			ProposedWriteRoot: outside,
		})
		resultCh <- result
	}()
	event := <-events
	if event.ToolApproval == nil || event.ToolApproval.Plan.Presentation.Gate != api.GateUserRule {
		t.Fatalf("ask-rule event = %+v", event)
	}
	_, err = resolveExactPath(owner, mgr, "session", event, event.ToolApproval.Plan.Options[0].ID)
	testutil.FailErr(t, "resolve ask-rule checkpoint", err)
	if result := <-resultCh; !result.Raised || !result.Authorized {
		t.Fatalf("ask result = %+v", result)
	}
}

// resolveExactPath answers a card at the exact path it shows: rung 0 for each
// path subject.
func resolveExactPath(ctx context.Context, mgr *hitl.Checkpoints, sessionID string, event api.CheckpointEvent, optionID string) (*hitl.CheckpointResponse, error) {
	rungs := make([]int, len(event.ToolApproval.Plan.PathSubjects))
	return mgr.Authority.ResolveApprovalOptionBy(ctx, sessionID, event.ID, optionID, hitl.HumanApproval().WithPathRungs(rungs))
}
