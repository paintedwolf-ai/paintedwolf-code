package guidancedelivery

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/kick"
)

func TestWorkerFinishedActionGroupPreservesDistinctDispositionsInBothOrders(t *testing.T) {
	ordinary1 := kick.CoordinatorKickRenderContext{
		CompletedResult: map[string]any{"worker": "w1", "result_handle": "r1", "disposition": "none"},
	}
	ordinary2 := kick.CoordinatorKickRenderContext{
		CompletedResult: map[string]any{"worker": "w2", "result_handle": "r2", "disposition": "none"},
	}
	overlay := kick.CoordinatorKickRenderContext{
		CompletedResult: map[string]any{"worker": "w3", "result_handle": "r3", "disposition": "pending"},
	}
	decision := kick.CoordinatorKickRenderContext{
		DecisionPending: true,
		CompletedResult: map[string]any{"worker": "w4", "result_handle": "r4", "disposition": "none"},
	}

	runOrder := func(name string, seq []struct {
		label string
		rc    kick.CoordinatorKickRenderContext
		want  bool // wantSuppress
	}) {
		t.Helper()
		seen := map[string]bool{}
		for _, item := range seq {
			group := workerFinishedActionGroup(item.rc)
			suppressed := group != "" && seen[group]
			if suppressed != item.want {
				t.Fatalf("%s/%s: suppressed=%v, want %v (group=%q)", name, item.label, suppressed, item.want, group)
			}
			if group != "" {
				seen[group] = true
			}
		}
	}

	// Order 1: ordinary -> ordinary -> overlay -> decision
	runOrder("ordinary-overlay-decision", []struct {
		label string
		rc    kick.CoordinatorKickRenderContext
		want  bool
	}{
		{"ordinary1", ordinary1, false},
		{"ordinary2", ordinary2, true},
		{"overlay", overlay, false},
		{"decision", decision, false},
	})

	// Order 2: decision -> overlay -> ordinary -> ordinary
	runOrder("decision-overlay-ordinary", []struct {
		label string
		rc    kick.CoordinatorKickRenderContext
		want  bool
	}{
		{"decision", decision, false},
		{"overlay", overlay, false},
		{"ordinary1", ordinary1, false},
		{"ordinary2", ordinary2, true},
	})

	// Two distinct unresolved decisions are never suppressed by each other.
	runOrder("two-decisions", []struct {
		label string
		rc    kick.CoordinatorKickRenderContext
		want  bool
	}{
		{"decision1", decision, false},
		{"decision2", decision, false},
	})
}
