package guidancedelivery

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
)

func TestWorkerFinishedActionGroupPreservesDistinctDispositionsInBothOrders(t *testing.T) {
	ordinary1 := workeroutcomes.CompletionObservation{
		Facts:  workeroutcomes.ResultFacts{Disposition: "none", DecisionPending: false},
		Notice: &anchor.FinishedWorker{Worker: "w1", ResultHandle: "r1"},
	}
	ordinary2 := workeroutcomes.CompletionObservation{
		Facts:  workeroutcomes.ResultFacts{Disposition: "none", DecisionPending: false},
		Notice: &anchor.FinishedWorker{Worker: "w2", ResultHandle: "r2"},
	}
	overlay := workeroutcomes.CompletionObservation{
		Facts:  workeroutcomes.ResultFacts{Disposition: string(workeroutcomes.OverlayPending), DecisionPending: false},
		Notice: &anchor.FinishedWorker{Worker: "w3", ResultHandle: "r3"},
	}
	decision := workeroutcomes.CompletionObservation{
		Facts:  workeroutcomes.ResultFacts{Disposition: "none", DecisionPending: true},
		Notice: &anchor.FinishedWorker{Worker: "w4", ResultHandle: "r4"},
	}

	runOrder := func(name string, seq []struct {
		label string
		rc    workeroutcomes.CompletionObservation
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
		rc    workeroutcomes.CompletionObservation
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
		rc    workeroutcomes.CompletionObservation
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
		rc    workeroutcomes.CompletionObservation
		want  bool
	}{
		{"decision1", decision, false},
		{"decision2", decision, false},
	})
}
