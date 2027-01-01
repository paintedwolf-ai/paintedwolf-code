package confinetest

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
)

// Judged completes a hand-written observation of a command: what was refused is
// put to its failed stages as one program, as confine.AttributeRefusal does.
func Judged(obs confine.Observation) confine.Observation {
	if obs.Running || len(obs.FailedStages) == 0 || len(obs.Refusals.Refusals) == 0 {
		return obs
	}
	command := strings.Join(obs.FailedStages, " | ")
	obs.RefusedFailed = confine.RefusedPrograms{{
		Program: command, Commands: slices.Clone(obs.FailedStages), Refusals: obs.Refusals,
	}}
	return obs
}
