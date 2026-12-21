package promptrender

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// TestCartesianReplyRejectionPolicies sweeps MESSAGE_COORDINATOR_REPLY_UNKNOWN
// as the worker who reads it (WorkerStates offering message_coordinator)
// across the closed sets of ReplyStates and ReplyToArities from hoststate.
func TestCartesianReplyRejectionPolicies(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	s, err := LoadStock(ctx)
	if err != nil {
		t.Fatalf("LoadStock: %v", err)
	}
	bundle, err := loadEffectiveOARNextStepsBundle(s)
	if err != nil {
		t.Fatalf("loadEffectiveOARNextStepsBundle: %v", err)
	}
	states := hoststate.ReplyStates()
	arities := hoststate.ReplyToArities()
	if len(states) == 0 || len(arities) == 0 {
		t.Fatalf("reply axes must be non-empty: states=%v arities=%v", states, arities)
	}
	var msgCoordRule *oar.Rule
	for _, r := range bundle.rules.All() {
		if r != nil && r.ID == "MESSAGE_COORDINATOR_REPLY_UNKNOWN" {
			msgCoordRule = r
			break
		}
	}
	if msgCoordRule == nil {
		t.Fatal("missing OAR rule MESSAGE_COORDINATOR_REPLY_UNKNOWN in stock catalog")
	}

	workerStates, err := hoststate.WorkerStates(ctx)
	if err != nil {
		t.Fatalf("WorkerStates: %v", err)
	}

	var workerReaders, workerCells int
	for _, ws := range workerStates {
		if ws.Excluded {
			continue
		}
		auth, fErr := hoststate.FreezeWorkerAuthority(ctx, ws)
		if fErr != nil {
			t.Fatalf("FreezeWorkerAuthority(%s): %v", ws.ID, fErr)
		}
		if !slices.Contains(auth.Offered, "message_coordinator") {
			continue
		}
		workerReaders++
		for _, st := range states {
			for _, arity := range arities {
				workerCells++
				facts := map[string]any{
					"paintedwolf.rejection_code": "MESSAGE_COORDINATOR_REPLY_UNKNOWN",
					"paintedwolf.tool":           "message_coordinator",
					"reply_state":                string(st),
					"reply_to_arity":             string(arity),
				}
				rendered := oar.RenderRuleCopy(msgCoordRule, facts)
				for _, field := range []string{"message", "what", "cause", "why", "fix", "instead"} {
					text := rendered[field]
					if strings.TrimSpace(text) == "" {
						t.Errorf("worker/%s (%s/%s) empty %s", ws.ID, st, arity, field)
					}
					if strings.Contains(text, "{{") || strings.Contains(text, "{%") {
						t.Errorf("worker/%s (%s/%s) unresolved template in %s: %q", ws.ID, st, arity, field, text)
					}
				}
				if !strings.Contains(rendered["instead"], "MESSAGE_COORDINATOR_REPLY_UNKNOWN") {
					t.Errorf("worker/%s (%s/%s) instead missing code: %q", ws.ID, st, arity, rendered["instead"])
				}
			}
		}
	}

	if workerReaders == 0 {
		t.Fatal("no worker host state offered message_coordinator")
	}
	t.Logf("swept reply-policy Cartesian matrix: worker=%d readers (%d cells), states=%d, arities=%d",
		workerReaders, workerCells, len(states), len(arities))
}
