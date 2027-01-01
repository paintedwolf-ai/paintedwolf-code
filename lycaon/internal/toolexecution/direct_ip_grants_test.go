package toolexecution

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func directIPLadderAction() hitl.ProposedAction {
	return hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "command",
			Args: map[string]any{"command": "ntpdate time.nist.gov"},
		},
		Presentation: hitl.ActionPresentation{
			Command: "ntpdate time.nist.gov",
		},
		Scope: hitl.ActionScope{
			SessionID:  "sess-direct",
			ProjectDir: "/tmp/proj",
		},
		Egress: hitl.ActionEgress{
			DirectIPRequested: true,
		},
		Execution: hitl.ActionExecution{
			Contained: hitl.Contained{
				FSJailed: true,
				Egress:   hitl.ContainedEgressDirectIP,
				Roots:    []string{"/tmp/proj"},
				DirectIP: true,
			},
		},
	}
}

func directIPTestLease() hitl.DirectIPLease {
	return hitl.DirectIPLease{
		ActionDigest:         "action-a",
		RequestDigest:        "req-a",
		ConfinementDigest:    "conf-a",
		DeclaredDestinations: []string{"udp://time.nist.gov:123"},
		CommandSummary:       "ntpdate time.nist.gov",
	}
}

// The direct-IP ladder is two chat-scoped rungs plus a disabled project slot: the
// host cannot describe this authority by destination, so nothing outlives the chat.
func TestDirectIPLadderIsDayAndTaskOnly(t *testing.T) {
	offers := capabilitygrants.DirectIPExecutionGrantOffers(directIPLadderAction(), directIPTestLease())
	if len(offers) != 3 {
		t.Fatalf("offers = %d want day, task, and the disabled durable slot: %+v", len(offers), offers)
	}
	if slot := offers[2]; !slot.Disabled || slot.Rung != hitl.ApprovalRungProject || slot.Note != hitl.NoteEndsWithChat {
		t.Fatalf("durable slot = %+v, want a disabled project row", slot)
	}
	offers = offers[:2]
	ttlCount, recommendedCount := 0, 0
	for i, offer := range offers {
		if offer.Scope != hitl.ApprovalGrantScopeChat {
			t.Fatalf("offer %d scope = %s — direct IP never leaves chat scope", i, offer.Scope)
		}
		if offer.Grant.Predicate.Category != hitl.ApprovalGrantCategoryDirectIP {
			t.Fatalf("offer %d category = %q", i, offer.Grant.Predicate.Category)
		}
		if offer.TTLSeconds > 0 {
			ttlCount++
			if i != 0 {
				t.Fatalf("time rung at position %d — the ladder puts it first", i)
			}
			if offer.Title != offer.Grant.Predicate.DayTitle() {
				t.Fatalf("time rung title = %q", offer.Title)
			}
		}
		if offer.Rung == hitl.ApprovalRungChat {
			recommendedCount++
		}
	}
	if ttlCount != 1 || recommendedCount != 1 {
		t.Fatalf("time rungs = %d, recommended = %d, want exactly 1 of each", ttlCount, recommendedCount)
	}
	if offers[0].ID == offers[1].ID {
		t.Fatal("the hour and task rungs share an id")
	}
}

// Direct-IP chat leases are keyed to confinement roots and egress mode, so
// commands with different declarations share one lease while differing roots do not.
func TestDirectIPOfferIdentityFollowsTheAction(t *testing.T) {
	action := directIPLadderAction()
	base := capabilitygrants.DirectIPExecutionGrantOffers(action, directIPTestLease())
	again := capabilitygrants.DirectIPExecutionGrantOffers(action, directIPTestLease())
	if base[1].ID != again[1].ID {
		t.Fatal("the same action minted two lease identities")
	}
	widened := directIPTestLease()
	widened.RequestDigest = "req-WIDER"
	if capabilitygrants.DirectIPExecutionGrantOffers(action, widened)[1].ID != base[1].ID {
		t.Fatal("commands with different declarations under the same roots should share the task lease")
	}
	differingRoots := directIPLadderAction()
	differingRoots.Execution.Contained.Roots = []string{"/other/path"}
	if capabilitygrants.DirectIPExecutionGrantOffers(differingRoots, directIPTestLease())[1].ID == base[1].ID {
		t.Fatal("differing confinement roots should mint different lease identities")
	}
	expectedPattern := hitl.DirectIPChatConfinementDigest(action.Execution.Contained.Roots, action.Execution.Contained.Egress)
	if base[1].Grant.Predicate.Pattern != expectedPattern {
		t.Fatalf("predicate pattern = %q, want %q", base[1].Grant.Predicate.Pattern, expectedPattern)
	}
}

func TestDirectIPIncompleteLeaseMintsNoOffers(t *testing.T) {
	partial := hitl.DirectIPLease{ActionDigest: "action-a", CommandSummary: "curl example.com"}
	if offers := capabilitygrants.DirectIPExecutionGrantOffers(directIPLadderAction(), partial); offers != nil {
		t.Fatalf("an incomplete lease minted offers: %+v", offers)
	}
}

type captureDirectIPCheckpointStub struct {
	hitl.CheckpointManager
	lastReq hitl.CheckpointRequest
}

func (s *captureDirectIPCheckpointStub) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	s.lastReq = req
	return &hitl.CheckpointResponse{
		CheckpointID: "chk-direct-ip-ladder",
		Status:       api.CheckpointStatusPending,
	}, nil
}

func (s *captureDirectIPCheckpointStub) PollCheckpoint(_ context.Context, checkpointID string) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{
		CheckpointID: checkpointID,
		Status:       api.CheckpointStatusRejected,
		Result:       &hitl.DecisionResult{Approved: false},
	}, nil
}

func (*captureDirectIPCheckpointStub) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}

// Ladder and lease stand-down follow Decision.Reuse — not a parallel withhold list.
func TestDirectIPLadderFollowsDecisionReuse(t *testing.T) {
	action := directIPLadderAction()
	lease := directIPTestLease()
	wantLadder := capabilitygrants.DirectIPExecutionGrantOffers(action, lease)
	if len(wantLadder) == 0 {
		t.Fatal("expected non-empty direct-IP grant ladder for fixture action")
	}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID:  action.Scope.SessionID,
			ToolCallID: "tc-ladder",
		},
	}

	run := func(approval *hitl.ApprovalResult) hitl.CheckpointRequest {
		mgr := &captureDirectIPCheckpointStub{}
		executor := NewExecutor(nil, nil, "implement")
		executor.Approvals.checkpointMgr = mgr
		_ = executor.Capabilities.awaitDirectIPCapability(t.Context(), action, lease, tctx, approval)
		return mgr.lastReq
	}

	for _, g := range api.AllApprovalGateValues() {
		result := &hitl.ApprovalResult{Decision: &gate.Decision{
			Primary: g, Cited: []gate.Fact{{Gate: g, Key: "test", Value: "fixture", Source: "test"}},
		}}
		req := run(result)
		wantOffered := gate.ReuseFor(g).Offered()
		if req.ApprovalPlan == nil {
			t.Fatalf("%s: expected non-nil ApprovalPlan", g)
		}
		if wantOffered {
			if len(req.GrantOffers) != len(wantLadder) {
				t.Fatalf("%s: GrantOffers len = %d, want %d", g, len(req.GrantOffers), len(wantLadder))
			}
			if len(req.ApprovalPlan.Options) != 1+len(wantLadder) {
				t.Fatalf("%s: ApprovalPlan.Options len = %d, want %d", g, len(req.ApprovalPlan.Options), 1+len(wantLadder))
			}
		} else {
			if len(req.GrantOffers) != 0 {
				t.Fatalf("%s: withheld reuse still minted %d grant offers", g, len(req.GrantOffers))
			}
			if len(req.ApprovalPlan.Options) != 1 {
				t.Fatalf("%s: withheld reuse options len = %d, want 1 (once only)", g, len(req.ApprovalPlan.Options))
			}
		}
	}

	// A card must cite the gate that asks, so a result without a decision raises none.
	if silentReq := run(&hitl.ApprovalResult{}); silentReq.ApprovalPlan != nil || len(silentReq.GrantOffers) != 0 {
		t.Fatalf("silent result raised a card: %+v", silentReq.ApprovalPlan)
	}
}

func TestDirectIPWitnessPinsJailNotTransportNarrowing(t *testing.T) {
	wide := directIPLadderAction()
	wide.Execution.Contained.BoundaryPermits = []hitl.BoundaryPermit{
		{Kind: hitl.BoundaryPermitDirectIP, Digest: "enabled", Count: 1},
	}
	narrowed := directIPLadderAction()
	narrowed.Execution.Contained.BoundaryPermits = []hitl.BoundaryPermit{
		{Kind: hitl.BoundaryPermitDirectIP, Digest: "udp-123-digest", Count: 1},
	}

	if !hitl.WitnessEqual(hitl.BoundaryWitness(wide.Execution.Contained), hitl.BoundaryWitness(narrowed.Execution.Contained)) {
		t.Fatal("transport narrowing changed the jail witness")
	}
	if directIPConfinementDigest(wide.Execution.Contained) == directIPConfinementDigest(narrowed.Execution.Contained) {
		t.Fatal("UDP/123 and the open box must not share a confinement digest")
	}
}
