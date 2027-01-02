package guard

import (
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/batch"
)

// BatchTurnGuard carries synchronous in-turn host state for batch lifecycle guards.
type BatchTurnGuard struct {
	SynthesisAcceptedThisTurn bool
}

func batchPhaseClosed(phase string) bool {
	return strings.TrimSpace(strings.ToLower(phase)) == batch.PhaseClosed
}

func batchAlreadyClosed(latch BatchTurnGuard, phase string) bool {
	return latch.SynthesisAcceptedThisTurn || batchPhaseClosed(phase)
}
