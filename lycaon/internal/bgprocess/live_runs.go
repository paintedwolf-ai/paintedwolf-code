package bgprocess

import (
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/processruns"
)

var monotonicOrigin = time.Now()

func monotonic() time.Duration { return time.Since(monotonicOrigin) }

// LiveRuns reports what the registry knows of the session's jobs that their run
// records do not hold.
func (r *Registry) LiveRuns(sessionID string) map[string]processruns.Live {
	sessionID = strings.TrimSpace(sessionID)
	unrecorded := r.Output.runs.Unrecorded(sessionID)
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	live := map[string]processruns.Live{}
	for handle, proc := range r.jobs.sessions[sessionID] {
		if proc.kind == processKindPTY {
			continue
		}
		refusals := proc.confinementLocked().Refusals()
		run := processruns.Live{Refusals: len(refusals.Refusals) + refusals.Omitted}
		proc.buffer.mu.Lock()
		run.LastWrite = proc.buffer.lastWrite
		proc.buffer.mu.Unlock()
		live[handle] = run
	}
	for handle, end := range unrecorded {
		run := live[handle]
		run.End = &end
		live[handle] = run
	}
	return live
}
