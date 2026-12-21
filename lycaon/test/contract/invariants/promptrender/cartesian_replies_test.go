package promptrender

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// TestCartesianReplyRejectionPolicies sweeps each reply-reference rejection
// policy as the recipient who reads it (CoordinatorStates for instruct_worker,
// WorkerStates for message_coordinator) across the closed sets of ReplyStates
// and ReplyToArities from hoststate.
func TestCartesianReplyRejectionPolicies(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	s, err := LoadStock(ctx)
	if err != nil {
		t.Fatalf("LoadStock: %v", err)
	}
	states := hoststate.ReplyStates()
	arities := hoststate.ReplyToArities()
	if len(states) == 0 || len(arities) == 0 {
		t.Fatalf("reply axes must be non-empty: states=%v arities=%v", states, arities)
	}
	ruleByID := make(map[string]oar.Rule, len(s.Rules))
	for _, r := range s.Rules {
		ruleByID[r.ID] = r
	}
	instructRule, ok := ruleByID["INSTRUCT_WORKER_REPLY_UNKNOWN"]
	if !ok {
		t.Fatal("missing OAR rule INSTRUCT_WORKER_REPLY_UNKNOWN in stock catalog")
	}
	msgCoordRule, ok := ruleByID["MESSAGE_COORDINATOR_REPLY_UNKNOWN"]
	if !ok {
		t.Fatal("missing OAR rule MESSAGE_COORDINATOR_REPLY_UNKNOWN in stock catalog")
	}

	coordStates, err := hoststate.CoordinatorStates(ctx)
	if err != nil {
		t.Fatalf("CoordinatorStates: %v", err)
	}
	workerStates, err := hoststate.WorkerStates(ctx)
	if err != nil {
		t.Fatalf("WorkerStates: %v", err)
	}

	checkRendered := func(t *testing.T, label string, rule oar.Rule, code, tool string) int {
		t.Helper()
		n := 0
		for _, st := range states {
			for _, arity := range arities {
				n++
				facts := map[string]any{
					"paintedwolf.rejection_code": code,
					"paintedwolf.tool":           tool,
					"reply_state":                string(st),
					"reply_to_arity":             string(arity),
				}
				rendered, rErr := oar.RenderRuleCopy(rule, facts)
				if rErr != nil {
					t.Fatalf("%s render %s (state=%s arity=%s): %v", label, code, st, arity, rErr)
				}
				for field, text := range map[string]string{
					"message": rendered.Message,
					"what":    rendered.What,
					"cause":   rendered.Cause,
					"why":     rendered.Why,
					"fix":     rendered.Fix,
					"instead": rendered.Instead,
				} {
					if strings.TrimSpace(text) == "" {
						t.Errorf("%s %s (%s/%s) empty %s", label, code, st, arity, field)
					}
					if strings.Contains(text, "{{") || strings.Contains(text, "{%") {
						t.Errorf("%s %s (%s/%s) unresolved template in %s: %q", label, code, st, arity, field, text)
					}
				}
				if !strings.Contains(rendered.Instead, code) {
					t.Errorf("%s %s (%s/%s) instead missing code: %q", label, code, st, arity, rendered.Instead)
				}
			}
		}
		return n
	}

	var coordReaders, coordCells int
	for _, cs := range coordStates {
		if cs.Excluded {
			continue
		}
		auth, fErr := hoststate.FreezeAuthority(ctx, cs)
		if fErr != nil {
			t.Fatalf("FreezeAuthority(%s): %v", cs.ID, fErr)
		}
		if !slices.Contains(auth.Offered, "instruct_worker") {
			continue
		}
		coordReaders++
		coordCells += checkRendered(t, "coordinator/"+cs.ID, instructRule, "INSTRUCT_WORKER_REPLY_UNKNOWN", "instruct_worker")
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
		workerCells += checkRendered(t, "worker/"+ws.ID, msgCoordRule, "MESSAGE_COORDINATOR_REPLY_UNKNOWN", "message_coordinator")
	}

	if coordReaders == 0 {
		t.Fatal("no coordinator host state offered instruct_worker")
	}
	if workerReaders == 0 {
		t.Fatal("no worker host state offered message_coordinator")
	}
	t.Logf("swept reply-policy Cartesian matrix: coordinator=%d readers (%d cells), worker=%d readers (%d cells), states=%d, arities=%d",
		coordReaders, coordCells, workerReaders, workerCells, len(states), len(arities))
}
