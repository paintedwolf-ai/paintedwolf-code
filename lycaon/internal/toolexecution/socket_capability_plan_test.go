package toolexecution

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func socketPlanAction() hitl.ProposedAction {
	return hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "command",
		},
		Presentation: hitl.ActionPresentation{
			Command: "docker version",
		},
		Scope: hitl.ActionScope{
			SessionID:  "sess-docker",
			ProjectDir: "/tmp/gitea",
			ProjectID:  "proj-gitea",
		},
	}
}

func socketPlanPresentation() (hitl.ApprovalPresentation, []api.ApprovalGate) {
	_, decision := gate.Evaluate(gate.Facts{
		Stage: gate.StagePreSpawn, Ran: gate.ProducerApprovalRequest,
		ApprovalRequest: &gate.ApprovalRequest{Count: 1},
	}, gate.DefaultPosture)
	primary, cited, reasons := hitl.PresentDecision(decision)
	return hitl.ApprovalPresentation{
		Action: "Connect to local services", Impact: "Connect to 1 local service target(s).",
		Gate: primary, Cited: cited,
	}, reasons
}

func TestSocketProjectDayPlanContinuesHeldSubject(t *testing.T) {
	action := socketPlanAction()
	grant := confine.SocketGrant{ApprovedPath: "/var/run/docker.sock", ResolvedPath: "/var/run/docker.sock"}
	offers := capabilitygrants.SocketExecutionGrantOffers(action, []confine.SocketGrant{grant})
	if len(offers) != 3 || offers[0].Rung != hitl.ApprovalRungDay || offers[0].Scope != hitl.ApprovalGrantScopeProject || offers[2].Rung != hitl.ApprovalRungProject {
		t.Fatalf("project-backed socket offers = %+v", offers)
	}
	permit := socketPermitDelta(action, "digest", tools.ToolContext{
		Identity: tools.InvocationIdentity{ToolCallID: "call-1"},
	}, []hitl.ApprovalSocketTarget{
		{ApprovedPath: grant.ApprovedPath, ResolvedPath: grant.ResolvedPath},
	})
	options := socketCapabilityOptions(permit, offers, nil)
	presentation, reasons := socketPlanPresentation()
	plan, err := hitl.NewApprovalPlan(action, hitl.ApprovalStagePreSpawn, hitl.ApprovalSubject{
		Kind: hitl.ApprovalSubjectSocketSet, Title: "Allow local service: docker.sock",
		Targets: []hitl.ApprovalTarget{{Kind: "socket", Label: grant.ApprovedPath}},
	}, presentation, reasons, options, hitl.FaceContext{})
	testutil.FailErr(t, "NewApprovalPlan", err)

	var day hitl.ApprovalOption
	for _, option := range plan.Options {
		if option.Rung == hitl.ApprovalRungDay && option.Group == "" {
			day = option
		}
	}
	if day.ID == "" {
		t.Fatal("composed plan has no primary day option")
	}
	if !plan.OptionContinues(day) {
		t.Fatalf("project-day option does not continue socket_set: %+v", day.Authority)
	}
	if len(day.Authority) < 2 || day.Authority[0].Kind != hitl.AuthorityGenericGrant ||
		day.Authority[0].Grant == nil || day.Authority[0].Grant.Scope != hitl.ApprovalGrantScopeOnce ||
		day.Authority[0].Grant.Predicate.Socket == nil {
		t.Fatalf("project-day authority = %+v, want current-call once grant then durable grant", day.Authority)
	}
	sawGrant := false
	for _, delta := range day.Authority {
		if delta.Kind == hitl.AuthorityGenericGrant && delta.Grant != nil && delta.Grant.Scope != hitl.ApprovalGrantScopeOnce {
			sawGrant = true
		}
	}
	if !sawGrant {
		t.Fatalf("project-day option dropped the reusable grant: %+v", day.Authority)
	}
}

func TestSocketGenericGrantOnlyDoesNotContinue(t *testing.T) {
	action := socketPlanAction()
	offers := capabilitygrants.SocketExecutionGrantOffers(action, []confine.SocketGrant{{
		ApprovedPath: "/var/run/docker.sock", ResolvedPath: "/var/run/docker.sock",
	}})
	day := offers[0]
	if len(day.Authority) != 1 || day.Authority[0].Kind != hitl.AuthorityGenericGrant {
		t.Fatalf("fixture changed: project-day offer authority = %+v", day.Authority)
	}
	presentation, reasons := socketPlanPresentation()
	_, err := hitl.NewApprovalPlan(action, hitl.ApprovalStagePreSpawn, hitl.ApprovalSubject{
		Kind: hitl.ApprovalSubjectSocketSet, Title: "Allow local services",
		Targets: []hitl.ApprovalTarget{{Kind: "socket", Label: "/var/run/docker.sock"}},
	}, presentation, reasons, []hitl.ApprovalOption{hitl.GrantOption(day)}, hitl.FaceContext{})
	if err == nil || !strings.Contains(err.Error(), "cannot continue its held subject") {
		t.Fatalf("generic-grant-only day option should fail Validate, got %v", err)
	}
}

func TestCombinedDirectIPAuthorityMatchesPrimaryRung(t *testing.T) {
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "command",
		},
		Scope: hitl.ActionScope{
			SessionID:     "worker",
			RootSessionID: "root",
		},
	}
	direct := directIPApprovalReview{Action: action, Lease: hitl.DirectIPLease{
		ActionDigest: "action", RequestDigest: "request", ConfinementDigest: "confine",
	}}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ToolCallID: "call"},
	}

	once := hitl.ApprovalOption{Kind: hitl.ApprovalOptionCurrentAction, Rung: hitl.ApprovalRungOnce}
	assertDirectAuthorityScopes(t, combinedDirectIPAuthority(once, direct, tc), hitl.ApprovalGrantScopeOnce)

	day := hitl.ApprovalOption{Kind: hitl.ApprovalOptionLease, Rung: hitl.ApprovalRungDay, Group: ""}
	dayDeltas := combinedDirectIPAuthority(day, direct, tc)
	assertDirectAuthorityScopes(t, dayDeltas, hitl.ApprovalGrantScopeChat, hitl.ApprovalGrantScopeOnce)
	if dayDeltas[0].TTLSeconds != hitl.DayRungTTLSeconds {
		t.Fatalf("day TTL = %d, want %d", dayDeltas[0].TTLSeconds, hitl.DayRungTTLSeconds)
	}

	task := hitl.ApprovalOption{Kind: hitl.ApprovalOptionLease, Rung: hitl.ApprovalRungChat, Group: ""}
	taskDeltas := combinedDirectIPAuthority(task, direct, tc)
	assertDirectAuthorityScopes(t, taskDeltas, hitl.ApprovalGrantScopeChat, hitl.ApprovalGrantScopeOnce)
	if taskDeltas[0].TTLSeconds != 0 {
		t.Fatalf("task TTL = %d, want 0", taskDeltas[0].TTLSeconds)
	}

	absorbed := hitl.ApprovalOption{
		Kind: hitl.ApprovalOptionLease, Rung: hitl.ApprovalRungDay, Group: hitl.GroupAlsoAllow,
	}
	assertDirectAuthorityScopes(t, combinedDirectIPAuthority(absorbed, direct, tc), hitl.ApprovalGrantScopeOnce)
}

func assertDirectAuthorityScopes(t *testing.T, deltas []hitl.ApprovalAuthorityDelta, want ...hitl.ApprovalGrantScope) {
	t.Helper()
	if len(deltas) != len(want) {
		t.Fatalf("authority len = %d, want %d: %+v", len(deltas), len(want), deltas)
	}
	for i, scope := range want {
		if deltas[i].Kind != hitl.AuthorityGenericGrant || deltas[i].Grant == nil ||
			deltas[i].Grant.Scope != scope || deltas[i].Grant.Predicate.DirectIP == nil {
			t.Fatalf("authority[%d] = %+v, want generic_grant direct_ip scope %q", i, deltas[i], scope)
		}
	}
}

func TestAttachRealizationWriteRootsSkipsOnce(t *testing.T) {
	action := socketPlanAction()
	permit := socketPermitDelta(action, "digest", tools.ToolContext{
		Identity: tools.InvocationIdentity{ToolCallID: "call-1"},
	}, []hitl.ApprovalSocketTarget{
		{ApprovedPath: "/var/run/docker.sock", ResolvedPath: "/var/run/docker.sock"},
	})
	offers := capabilitygrants.SocketExecutionGrantOffers(action, []confine.SocketGrant{{
		ApprovedPath: "/var/run/docker.sock", ResolvedPath: "/var/run/docker.sock",
	}})
	fixture := pathgrant.Canonical(t.TempDir())
	roots := []string{filepath.Join(fixture, "buildx"), filepath.Join(fixture, "service-cache")}
	options := attachRealizationWriteRoots(socketCapabilityOptions(permit, offers, nil), action, roots)
	sawLease := false
	for _, option := range options {
		var grantedRoots []string
		for _, delta := range option.Authority {
			if delta.Kind == hitl.AuthorityWriteRootChat {
				t.Fatal("realization root uses the retired write-root delta")
			}
			if delta.Kind != hitl.AuthorityGenericGrant || delta.Grant == nil || delta.Grant.Predicate.Category != hitl.ApprovalGrantCategoryPath {
				continue
			}
			path := delta.Grant.Predicate.Path
			if path == nil || path.Access != pathgrant.AccessWrite || !path.Tree ||
				delta.Grant.Predicate.Pattern != path.Path || delta.Grant.ChatSessionID != action.Scope.ChatSession() {
				t.Fatalf("realization grant has the wrong predicate or scope: %+v", delta.Grant)
			}
			grantedRoots = append(grantedRoots, path.Path)
		}
		if option.Kind == hitl.ApprovalOptionCurrentAction && len(grantedRoots) > 0 {
			t.Fatal("once must not carry reusable write-root authority")
		}
		if option.Kind == hitl.ApprovalOptionLease {
			sawLease = true
			if !slices.Equal(grantedRoots, roots) {
				t.Fatalf("lease root grants = %v, want %v", grantedRoots, roots)
			}
		}
	}
	if !sawLease {
		t.Fatal("expected a lease option")
	}
}
