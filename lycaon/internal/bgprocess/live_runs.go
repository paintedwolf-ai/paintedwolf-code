package bgprocess

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/processruns"
)

var monotonicOrigin = time.Now()

func monotonic() time.Duration { return time.Since(monotonicOrigin) }

// RecordOwedEnds writes the ends the database refused before. LiveRuns still
// has those it refuses again.
func (r *Output) RecordOwedEnds(ctx context.Context) {
	if err := r.runs.WriteOwed(ctx); err != nil {
		slog.DebugContext(ctx, "process ends are still not recorded", "err", err)
	}
}

// LiveRuns reports what the registry knows of the session's jobs that their run
// records do not hold, and the time on the clock LastWrite uses.
func (r *Registry) LiveRuns(sessionID string) (map[string]processruns.Live, time.Duration) {
	sessionID = strings.TrimSpace(sessionID)
	unrecorded := r.Output.runs.Unrecorded(sessionID)
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	live := map[string]processruns.Live{}
	for handle, proc := range r.jobs.sessions[sessionID] {
		if proc.kind == processKindPTY {
			continue
		}
		run := processruns.Live{Refusals: proc.confinementLocked().Refusals().Counted()}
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
	return live, r.Output.mono()
}
