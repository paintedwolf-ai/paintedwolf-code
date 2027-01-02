package hitl

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func capabilityPathReview(t *testing.T, read bool) *PreparedApproval {
	return capabilityPathReviewWithRung(t, read, ApprovalRungChat)
}

func capabilityPathReviewWithRung(t *testing.T, read bool, rung ApprovalOptionRung) *PreparedApproval {
	t.Helper()
	path := pathgrant.Canonical(filepath.Join(t.TempDir(), "state"))
	access := pathgrant.AccessWrite
	target := api.ApprovalTargetKindWriteRoot
	if read {
		access = pathgrant.AccessRead
		target = api.ApprovalTargetKindReadPath
	}
	scope := ApprovalGrantScopeChat
	title := TitleAllowForThisChat
	expires := ExpiresWhenChatDeleted
	if rung == ApprovalRungDay {
		title = TitleAllowFor1Day
		expires = ExpiresIn1DayOrChatDeleted
	}
	action := ProposedAction{
		Invocation: ActionInvocation{
			Tool:     string(target),
			Args:     map[string]any{"path": path},
			ActionID: "call",
		},
		Scope: ActionScope{
			SessionID: "session",
			ProjectID: "project",
		},
	}
	grant := ApprovalGrant{
		ID: "grant_" + string(target), Scope: scope, ChatSessionID: "session", ProjectID: "project",
		Predicate: ApprovalGrantPredicate{
			Category: ApprovalGrantCategoryPath,
			Pattern:  path,
			Path:     &pathgrant.Path{Path: path, Access: access, Tree: false},
		},
		Title: title, Coverage: path, GrantedAt: time.Now().UTC(),
		ExpiresWhen: expires, ReaskWhen: "a different path is requested",
	}
	delta := ApprovalAuthorityDelta{Kind: AuthorityGrant, Grant: &grant}
	decision := &gate.Decision{Primary: api.GateCapabilityWidening, Posture: gate.PostureBalanced,
		Cited: []gate.Fact{{Gate: api.GateCapabilityWidening, Key: "path", Value: path, Source: "host"}}}
	primary, cited, reasons := PresentDecision(decision)
	plan, err := NewApprovalPlanWithPathSubjects(action, ApprovalStagePreSpawn, ApprovalSubject{Kind: ApprovalSubjectPathAccess, Title: "Allow path access", Targets: []ApprovalTarget{{Kind: api.ApprovalTargetKind(target), Label: path}}}, ApprovalPresentation{
		Action: "Access path", Impact: path, Gate: primary, Cited: cited,
	}, reasons, []ApprovalOption{GrantOption(ApprovalGrantOffer{
		ID: grant.ID, Rung: rung, Scope: grant.Scope, Title: grant.Title, Coverage: grant.Coverage,
		ExpiresWhen: grant.ExpiresWhen, ReaskWhen: grant.ReaskWhen, Grant: grant, Authority: []ApprovalAuthorityDelta{delta},
	})}, []ApprovalPathSubject{{Path: path, Access: access}}, FaceContext{})
	testutil.FailErr(t, "build path review", err)
	return &PreparedApproval{Request: CheckpointRequest{SessionID: "session", ToolCallID: "call", ProjectID: "project", ProposedAction: &action, ApprovalPlan: plan, Decision: decision}}
}

func TestCapabilityCompositionPreservesIndependentPathAuthority(t *testing.T) {
	write, read := capabilityPathReview(t, false), capabilityPathReview(t, true)
	action := ProposedAction{
		Invocation: ActionInvocation{
			Tool:     "command",
			Args:     map[string]any{"command": "true"},
			ActionID: "call",
		},
		Scope: ActionScope{
			SessionID: "session",
			ProjectID: "project",
		},
	}
	plan, _, err := ComposeCapabilityApprovals(action, []*PreparedApproval{write, read})
	testutil.FailErr(t, "compose path approvals", err)
	option, ok := plan.Option(plan.RecommendedOptionID)
	if !ok || option.Rung != ApprovalRungChat || len(option.Authority) != 2 || len(plan.Subject.Targets) != 2 {
		t.Fatalf("incomplete combined plan: %+v", plan)
	}
	for i, review := range []*PreparedApproval{write, read} {
		want := review.Request.ApprovalPlan.Options[0].Authority[0]
		got := option.Authority[i]
		if got.Kind != want.Kind || got.Grant == nil || want.Grant == nil || got.Grant.Predicate.Path == nil || want.Grant.Predicate.Path == nil ||
			!reflect.DeepEqual(got.Grant.Predicate.Path, want.Grant.Predicate.Path) || got.Grant.ID != want.Grant.ID || got.Grant.Scope != want.Grant.Scope {
			t.Fatalf("composition changed path authority: %+v versus %+v", got, want)
		}
	}
	partial := option
	partial.Authority = partial.Authority[:1]
	if plan.OptionContinues(partial) {
		t.Fatal("write authority alone released the protected read")
	}
}

// A composed plan is published with the action it is bound to, whether it
// keeps a single review's plan or combines several.
func TestComposedPlanBindsItsPublishedAction(t *testing.T) {
	for _, count := range []int{1, 2} {
		reviews := []*PreparedApproval{capabilityPathReview(t, false), capabilityPathReview(t, true)}[:count]
		action := ProposedAction{
			Invocation:   ActionInvocation{Tool: "command", Args: map[string]any{"command": "later"}, ActionID: "call"},
			Presentation: ActionPresentation{Command: "later"},
			Scope:        ActionScope{SessionID: "session", ProjectID: "project"},
		}
		plan, _, err := ComposeCapabilityApprovals(action, reviews)
		testutil.FailErr(t, "compose path approvals", err)
		if published := ComposedApprovalAction(action, reviews); plan.ActionDigest != GrantKey(published).String() {
			t.Fatalf("%d reviews: plan digest %q does not bind the published action", count, plan.ActionDigest)
		}
	}
}

func TestCapabilityCompositionRefusesForeignInvocation(t *testing.T) {
	review := capabilityPathReview(t, true)
	action := *review.Request.ProposedAction
	action.Invocation.ActionID = "another-call"
	if _, _, err := ComposeCapabilityApprovals(action, []*PreparedApproval{review}); err == nil {
		t.Fatal("composition accepted another invocation")
	}
}

func TestCapabilityCompositionAdmitsProgramChildExecutionAndRefusesSiblingExecution(t *testing.T) {
	write, read := capabilityPathReview(t, false), capabilityPathReview(t, true)
	read.Request.ProposedAction.Invocation.ActionID = "child-exec-1"
	action := ProposedAction{
		Invocation: ActionInvocation{
			Tool:       "git ls-remote",
			Args:       map[string]any{"argv": []string{"git", "ls-remote", "origin"}},
			ToolCallID: "call",
			ActionID:   "child-exec-1",
		},
		Scope: ActionScope{
			SessionID: "session",
			ProjectID: "project",
		},
	}
	if _, _, err := ComposeCapabilityApprovals(action, []*PreparedApproval{write, read}); err != nil {
		t.Fatalf("compose program child capability approvals: %v", err)
	}
	read.Request.ProposedAction.Invocation.ActionID = "child-exec-2"
	if _, _, err := ComposeCapabilityApprovals(action, []*PreparedApproval{write, read}); err == nil {
		t.Fatal("composition accepted contribution from sibling child execution")
	}

	// Post-run shared-temp reviews compose without a call ID.
	write.Request.ToolCallID, read.Request.ToolCallID = "", ""
	write.Request.ProposedAction.Invocation.ActionID, read.Request.ProposedAction.Invocation.ActionID = "", ""
	postRun := ProposedAction{
		Invocation: ActionInvocation{Tool: "command"},
		Scope:      ActionScope{SessionID: "session", ProjectID: "project"},
	}
	if _, _, err := ComposeCapabilityApprovals(postRun, []*PreparedApproval{write, read}); err != nil {
		t.Fatalf("compose post-run reviews without call ID: %v", err)
	}
}

func TestCapabilityCompositionKeepsStrictestContributingPosture(t *testing.T) {
	write, read := capabilityPathReview(t, false), capabilityPathReview(t, true)
	write.Request.Decision.Posture, read.Request.Decision.Posture = gate.PostureLight, gate.PostureLight
	_, decision, err := ComposeCapabilityApprovals(*write.Request.ProposedAction, []*PreparedApproval{write, read})
	testutil.FailErr(t, "compose light reviews", err)
	if decision.Posture != gate.PostureLight {
		t.Fatalf("composition changed light posture to %s", decision.Posture)
	}
	read.Request.Decision.Posture = gate.PostureStrict
	_, decision, err = ComposeCapabilityApprovals(*write.Request.ProposedAction, []*PreparedApproval{write, read})
	testutil.FailErr(t, "compose strict review", err)
	if decision.Posture != gate.PostureStrict {
		t.Fatalf("composition weakened strict posture to %s", decision.Posture)
	}
}

func TestCapabilityCompositionKeepsCheckpointConsequence(t *testing.T) {
	write, read := capabilityPathReview(t, false), capabilityPathReview(t, true)
	write.Request.ConsequenceBand, write.Request.ConsequenceCode = api.ConsequenceBandHighRisk, api.ConsequenceCodeDetection
	plan, _, err := ComposeCapabilityApprovals(*write.Request.ProposedAction, []*PreparedApproval{write, read})
	testutil.FailErr(t, "compose detection review", err)
	if plan.Presentation.ConsequenceBand != string(api.ConsequenceBandHighRisk) || plan.Presentation.ConsequenceCode != string(api.ConsequenceCodeDetection) {
		t.Fatalf("composition lowered checkpoint consequence: %+v", plan.Presentation)
	}
}

func TestCapabilityCompositionRefusesIncompatibleDurations(t *testing.T) {
	write, read := capabilityPathReview(t, false), capabilityPathReview(t, true)
	plan := read.Request.ApprovalPlan
	option := plan.Options[0]
	option.Rung = ApprovalRungDay
	var err error
	read.Request.ApprovalPlan, err = NewApprovalPlanWithPathSubjects(*read.Request.ProposedAction, plan.Stage, plan.Subject, plan.Presentation, plan.Reasons, []ApprovalOption{option}, plan.PathSubjects, FaceContext{})
	testutil.FailErr(t, "build incompatible review", err)
	if _, _, err := ComposeCapabilityApprovals(*write.Request.ProposedAction, []*PreparedApproval{write, read}); !errors.Is(err, ErrNoCommonApprovalDuration) {
		t.Fatalf("incompatible durations were combined: %v", err)
	}
}

func TestCapabilityCompositionRetainsBoundedQuietChoice(t *testing.T) {
	write, read := capabilityPathReviewWithRung(t, false, ApprovalRungDay), capabilityPathReviewWithRung(t, true, ApprovalRungDay)
	plan := write.Request.ApprovalPlan
	quiet := quietOption("session", []QuietSubject{{Key: "outside_roots:write", Label: "writing outside roots"}})
	var err error
	write.Request.ApprovalPlan, err = NewApprovalPlanWithPathSubjects(*write.Request.ProposedAction, plan.Stage, plan.Subject, plan.Presentation, plan.Reasons,
		append(plan.Options, quiet), plan.PathSubjects, FaceContext{})
	testutil.FailErr(t, "build quietable path review", err)
	combined, _, err := ComposeCapabilityApprovals(*write.Request.ProposedAction, []*PreparedApproval{write, read})
	testutil.FailErr(t, "compose quietable reviews", err)
	for _, option := range combined.Options {
		if option.Kind == ApprovalOptionQuiet {
			if !combined.OptionContinues(option) || len(option.Authority) != 3 || option.Authority[2].AskQuiet.Key != "outside_roots:write" {
				t.Fatalf("quiet choice lost its bounded authority or subject: %+v", option)
			}
			return
		}
	}
	t.Fatal("composition removed the quiet choice")
}

func TestCapabilityCompositionSkipsQuietWhenTaskLeasePresent(t *testing.T) {
	write, read := capabilityPathReview(t, false), capabilityPathReview(t, true)
	plan := write.Request.ApprovalPlan
	quiet := quietOption("session", []QuietSubject{{Key: "outside_roots:write", Label: "writing outside roots"}})
	var err error
	write.Request.ApprovalPlan, err = NewApprovalPlanWithPathSubjects(*write.Request.ProposedAction, plan.Stage, plan.Subject, plan.Presentation, plan.Reasons,
		append(plan.Options, quiet), plan.PathSubjects, FaceContext{})
	testutil.FailErr(t, "build path review with quiet candidate", err)
	combined, _, err := ComposeCapabilityApprovals(*write.Request.ProposedAction, []*PreparedApproval{write, read})
	testutil.FailErr(t, "compose path reviews", err)
	for _, option := range combined.Options {
		if option.Kind == ApprovalOptionQuiet {
			t.Fatalf("quiet choice was retained despite enabled chat lease: %+v", option)
		}
	}
}

func TestPreparedApprovalAnswerBindsExactSubject(t *testing.T) {
	review := capabilityPathReview(t, true)
	ctx := WithPreparedApprovalAnswer(t.Context(), []*PreparedApproval{review}, &CheckpointResponse{Status: api.CheckpointStatusApproved, Result: &DecisionResult{Approved: true}})
	if _, ok := PreparedApprovalAnswer(ctx, review.Request.ProposedAction, review.Request.ApprovalPlan); !ok {
		t.Fatal("exact held subject lost its answer")
	}
	changed := *review.Request.ApprovalPlan
	changed.Subject.Targets = []ApprovalTarget{{Kind: "read_path", Label: filepath.Dir(changed.Subject.Targets[0].Label)}}
	if _, ok := PreparedApprovalAnswer(ctx, review.Request.ProposedAction, &changed); ok {
		t.Fatal("a broader read inherited the answer")
	}
	err := PrepareApproval(WithApprovalPreparation(t.Context()), review.Request)
	var prepared *PreparedApproval
	if !errors.As(err, &prepared) || prepared.Request.ApprovalPlan.ID != review.Request.ApprovalPlan.ID {
		t.Fatalf("preparation did not suspend the review: %v", err)
	}
}

// A missing outside-root target leads the card with its absence; an existing
// target leads with nothing.
func TestMissingTargetLeadsTheApprovalCard(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cited    []gate.Fact
		wantLead string
	}{
		{
			name: "missing",
			cited: []gate.Fact{
				{Gate: api.GateOutsideRootsRead, Key: "file.path", Value: "/mnt/data/notes.md", Source: "boundary"},
				{Gate: api.GateOutsideRootsRead, Key: "file.exists", Value: "this path doesn't exist", Source: "boundary"},
			},
			wantLead: "This path doesn't exist",
		},
		{
			name: "existing",
			cited: []gate.Fact{
				{Gate: api.GateOutsideRootsRead, Key: "file.path", Value: "/mnt/data/notes.md", Source: "boundary"},
			},
			wantLead: "",
		},
	} {
		decision := &gate.Decision{Primary: api.GateOutsideRootsRead, Posture: gate.PostureLight, Cited: tc.cited}
		action := ProposedAction{
			Invocation: ActionInvocation{Tool: "read", Args: map[string]any{"path": "/mnt/data/notes.md"}, ActionID: "call"},
			Scope:      ActionScope{SessionID: "session", ProjectID: "project"},
		}
		grant := ApprovalGrant{
			ID: "grant_read", Scope: ApprovalGrantScopeChat, ChatSessionID: "session", ProjectID: "project",
			Predicate: ApprovalGrantPredicate{Category: ApprovalGrantCategoryPath, Pattern: "/mnt/data/notes.md"},
			Title:     TitleAllowForThisChat, Coverage: "/mnt/data/notes.md", GrantedAt: time.Now().UTC(),
			ExpiresWhen: ExpiresWhenChatDeleted, ReaskWhen: ReaskWhenDifferentPath,
		}
		plan, err := CompileCheckpointApprovalPlan(CheckpointRequest{
			SessionID: "session", ToolCallID: "call", ProjectID: "project",
			ProposedAction: &action, Decision: decision,
			GrantOffers: []ApprovalGrantOffer{{
				ID: grant.ID, Rung: ApprovalRungChat, Scope: grant.Scope, Title: grant.Title,
				Coverage: grant.Coverage, ExpiresWhen: grant.ExpiresWhen, ReaskWhen: grant.ReaskWhen, Grant: grant,
			}},
		})
		testutil.FailErr(t, "compile approval plan", err)
		if plan.Presentation.Lead != tc.wantLead {
			t.Fatalf("%s: lead = %q, want %q", tc.name, plan.Presentation.Lead, tc.wantLead)
		}
	}
}
