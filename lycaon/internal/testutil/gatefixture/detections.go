package gatefixture

import (
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
)

type EmptyDetections struct{}

func (EmptyDetections) ActionMatches(hitl.ProposedAction, gate.Posture) []hitl.ActionDetection {
	return nil
}
