package command

import "github.com/lycaon/lycaon/internal/outputspace"

// LimitSessionSpill gives one session a smaller output space than the catalog
// declares, divided in the same proportions. Call it before the first command.
func LimitSessionSpill(r *ProgramRuntime, sessionID string, maximum int64) {
	r.sessionResources(sessionID).space = r.Recorder.OutputSpace(sessionID, outputspace.Limits{Total: maximum, Result: maximum / 4, Start: commandStartBytes})
}
