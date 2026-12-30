package kick

import (
	"testing"
	"time"
)

func TestCloneKickMetaCopiesDesignForkCriterionAndIsolatesSharedFields(t *testing.T) {
	completed := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	orig := kickMeta{
		subject:             "sub-1",
		completedAt:         &completed,
		workerDigest:        "digest-1",
		workerAttempt:       2,
		designForkCriterion: "compare latency vs memory footprint",
		promotedPaths:       []string{"a.go", "b.go"},
		workerRoundNotice:   &WorkerRoundNoticeFacts{Worker: "alpha", Kind: "running"},
		vars:                map[string]any{"k": "v"},
		workerDecisionRequest: map[string]any{
			"question": "proceed?",
		},
	}

	cloned := cloneKickMeta(orig)
	if cloned.designForkCriterion != orig.designForkCriterion {
		t.Fatalf("designForkCriterion = %q, want %q", cloned.designForkCriterion, orig.designForkCriterion)
	}

	// Mutating shared containers/pointers on the clone must not affect the original.
	*cloned.completedAt = completed.Add(time.Hour)
	cloned.workerRoundNotice.Worker = "beta"
	cloned.promotedPaths[0] = "changed.go"
	cloned.vars["k"] = "mutated"
	cloned.workerDecisionRequest["question"] = "mutated"

	if !orig.completedAt.Equal(completed) {
		t.Fatalf("orig.completedAt mutated to %v", orig.completedAt)
	}
	if orig.workerRoundNotice.Worker != "alpha" {
		t.Fatalf("orig.workerRoundNotice mutated to %+v", orig.workerRoundNotice)
	}
	if orig.promotedPaths[0] != "a.go" {
		t.Fatalf("orig.promotedPaths mutated to %v", orig.promotedPaths)
	}
	if orig.vars["k"] != "v" {
		t.Fatalf("orig.vars mutated to %v", orig.vars)
	}
	if orig.workerDecisionRequest["question"] != "proceed?" {
		t.Fatalf("orig.workerDecisionRequest mutated to %v", orig.workerDecisionRequest)
	}
}
