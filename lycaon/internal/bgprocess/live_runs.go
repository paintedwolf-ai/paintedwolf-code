package bgprocess

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/lycaon/lycaon/internal/processruns"
)

var monotonicOrigin = time.Now()

func monotonic() time.Duration { return time.Since(monotonicOrigin) }

// Moment captures live evidence around the statement's read transaction.
// Another relation may have pinned it before a job started or ended. The
// reader bounds output by the jobs in that transaction and reports gaps
// for buffers that have since been dropped.
func (r *Registry) Moment(ctx context.Context, begin func() (*sql.Tx, error)) (processruns.Moment, error) {
	if err := r.Output.runs.WriteOwed(ctx); err != nil {
		slog.DebugContext(ctx, "process ends are still not recorded", "err", err)
	}
	at := processruns.Moment{Live: r.liveRuns(), Clock: r.Output.mono()}
	var err error
	if at.Tx, err = begin(); err != nil {
		return processruns.Moment{}, err
	}
	at.Output = r.jobs.lastOutput()
	return at, nil
}

// liveRuns reports, by session and handle, what the registry knows of the jobs
// that their run records do not hold.
func (r *Registry) liveRuns() map[string]map[string]processruns.Live {
	unrecorded := r.Output.runs.Unrecorded()
	live := map[string]map[string]processruns.Live{}
	add := func(sessionID, handle string, run processruns.Live) {
		if live[sessionID] == nil {
			live[sessionID] = map[string]processruns.Live{}
		}
		live[sessionID][handle] = run
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	for sessionID, jobs := range r.jobs.sessions {
		for handle, proc := range jobs {
			if proc.kind == processKindPTY {
				continue
			}
			run := processruns.Live{}
			proc.buffer.mu.Lock()
			run.LastWrite = proc.buffer.lastWrite
			proc.buffer.mu.Unlock()
			add(sessionID, handle, run)
		}
	}
	for owed, end := range unrecorded {
		run := live[owed.SessionID][owed.Handle]
		run.End = &end
		add(owed.SessionID, owed.Handle, run)
	}
	return live
}
