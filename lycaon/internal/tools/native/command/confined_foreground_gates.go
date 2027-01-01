package command

import (
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/policycode"
)

// appendBoundaryNotes records refusal guidance without changing authority.
func appendBoundaryNotes(toolName, sessionID string, outcome RunOutcome, res *hostcmd.Result) {
	if res == nil || !outcome.Boundary.Applied && outcome.SettledProcesses.Count == 0 && !outcome.Snapshot.OutputLeftOpen {
		return
	}
	stamped := confine.StampRefusal(
		toolName,
		sessionID,
		outcome.Boundary,
		confine.RefusalContext{
			MediatedNetwork:        res.Network,
			RemotePackageExecution: res.RemotePackageExecution,
			CommandLine:            hostcmd.CommandLine(res.Stages),
			FailedStages:           hostcmd.FailedStages(res.Stages, res.ExitCode),
			TerminationReason:      res.TerminationReason,
			SettledProcesses:       outcome.SettledProcesses,
			OutputLeftOpen:         outcome.Snapshot.OutputLeftOpen,
			Refusals:               outcome.Refusals,
		},
	)
	res.BoundaryRefusal = string(stamped.Attribution)
	res.GuidanceCodes = append([]policycode.Code(nil), stamped.GuidanceCodes...)
	res.Observation = stamped.Observation
}
