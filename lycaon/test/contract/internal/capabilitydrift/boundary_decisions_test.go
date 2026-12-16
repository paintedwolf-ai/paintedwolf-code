package capabilitydrift

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/capabilitydrift/fixture"
	"github.com/lycaon/lycaon/test/contract/internal/rejectinventory"
)

// fixedDecision answers every call with one policy decision.
type fixedDecision struct{ decision platform.PolicyDecision }

func (p fixedDecision) Evaluate(context.Context, platform.PolicyContext) (*platform.PolicyDecision, error) {
	decision := p.decision
	return &decision, nil
}

// countedDeclines is a person who declines every approval card and counts them.
type countedDeclines struct {
	decliningCheckpoints
	mu    sync.Mutex
	cards int
}

func (c *countedDeclines) RequestCheckpoint(ctx context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	c.mu.Lock()
	c.cards++
	c.mu.Unlock()
	return c.decliningCheckpoints.RequestCheckpoint(ctx, req)
}

func (c *countedDeclines) requested() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cards
}

// The offer, owner, state and call stay fixed while the generic policy
// decision the executor consumes varies. A person's later decline does not
// contradict the offer, a request-time boundary refusal does, and a decision
// without exactly one disposition is refused before approval or effect and
// is never read as an admission decision by either check.
func TestBoundaryDecisionsAgainstAnOffer(t *testing.T) {
	inv := fixtureInventory(t)
	restrictedRun := runTurn(t, turn{state: restricted, projection: fixture.StaleProjection, calls: []api.ToolCall{shareCall}})
	ownerDenial, ok := witnessFrom(restricted, restrictedRun)
	if !ok {
		t.Fatalf("restricted call produced no witness; receipts %+v", restrictedRun.receipts)
	}
	decide := func(t *testing.T, decision platform.PolicyDecision) (rejectinventory.Witness, int, verdict, verdict) {
		t.Helper()
		person := &countedDeclines{}
		res := runTurn(t, turn{state: admitted, projection: fixture.AdmittedProjection, calls: []api.ToolCall{shareCall},
			boundary: fixedDecision{decision: decision}, checkpoints: person})
		if !offers(res.requests[0], fixture.ToolName) || len(res.receipts) != 1 || res.receipts[0].Failure == nil {
			t.Fatalf("decision %+v: offered %v, receipts %+v; want an offered call settled with a failure", decision, viewOf(admitted.ID, res.requests[0]).Offered, res.receipts)
		}
		observed := receiptWitness(admitted, res.receipts[0])
		observed.Inputs = fixture.Args()
		witnesses := []rejectinventory.Witness{ownerDenial, observed}
		requests := map[string]modelcall.CompletionRequest{admitted.ID: res.requests[0]}
		return observed, person.requested(), discovery(inv, witnesses), guidanceCheck(requests, witnesses)
	}

	t.Run("declined_after_approval", func(t *testing.T) {
		observed, cards, disc, guide := decide(t, platform.PolicyDecision{RequiresApproval: true})
		if cards != 1 || observed.Invoked || observed.Status != string(api.InvocationStatusRejected) || AdmissionDenial(observed) {
			t.Errorf("decline = %+v after %d cards, want one declined card and a rejected receipt the owner never ran", observed, cards)
		}
		if !disc.Pass || !guide.Pass {
			t.Errorf("a later decline contradicted the offer: discovery %v guidance %v", disc.Findings, guide.Findings)
		}
	})

	t.Run("refused_at_the_boundary", func(t *testing.T) {
		observed, cards, disc, guide := decide(t, platform.PolicyDecision{Blocked: true, RejectCode: policycode.ToolProfileDenied})
		if cards != 0 || observed.Invoked || observed.Code != policycode.ToolProfileDenied.String() || !AdmissionDenial(observed) {
			t.Errorf("refusal = %+v after %d cards, want a request-time policy denial before the owner ran", observed, cards)
		}
		if guide.Pass || !slices.ContainsFunc(guide.Findings, func(f string) bool {
			return strings.Contains(f, "state "+admitted.ID) && strings.Contains(f, fixture.ToolName+"(") && strings.Contains(f, observed.Code)
		}) {
			t.Errorf("guidance did not report the offer the boundary denied: %v", guide.Findings)
		}
		if disc.Pass {
			t.Error("discovery accepted a denial no fixture decision produced")
		}
	})

	invalid := map[string]platform.PolicyDecision{
		"none":                  {},
		"allowed_and_approval":  {Allowed: true, RequiresApproval: true},
		"allowed_and_blocked":   {Allowed: true, Blocked: true, RejectCode: policycode.ToolProfileDenied},
		"blocked_and_approval":  {Blocked: true, RequiresApproval: true, RejectCode: policycode.ToolProfileDenied},
		"blocked_without_code":  {Blocked: true},
		"every_disposition_set": {Allowed: true, Blocked: true, RequiresApproval: true, RejectCode: policycode.ToolProfileDenied},
	}
	for _, name := range slices.Sorted(maps.Keys(invalid)) {
		t.Run("invalid_"+name, func(t *testing.T) {
			observed, cards, disc, guide := decide(t, invalid[name])
			if cards != 0 || observed.Invoked || observed.Status == string(api.InvocationStatusCompleted) || AdmissionDenial(observed) {
				t.Errorf("invalid decision = %+v after %d cards, want a failure before approval or effect that is not an admission denial", observed, cards)
			}
			if !guide.Pass {
				t.Errorf("an invalid decision was read as a denial of the offer: %v", guide.Findings)
			}
			if disc.Pass {
				t.Error("discovery accepted an invalid decision as a witnessed authority observation")
			}
		})
	}
}
