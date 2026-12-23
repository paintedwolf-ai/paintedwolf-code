package bgprocess

import (
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/processruns"
)

var monotonicOrigin = time.Now()

func monotonic() time.Duration { return time.Since(monotonicOrigin) }

// OutputActivity is when a job's program last wrote, on the registry's
// monotonic clock. Text the host adds is not the program's.
type OutputActivity struct {
	// Writes is zero until the program first writes.
	Writes uint64
	LastAt time.Duration
}

type writeNotice struct{ notify func() }

func (b *RingBuffer) wroteLocked() []*writeNotice {
	b.activity = OutputActivity{Writes: b.activity.Writes + 1, LastAt: b.mono()}
	due := b.notices
	b.notices = nil
	return due
}

// OutputActivity reports a job's writes from the program, not from what the
// buffer still retains.
func (r *Output) OutputActivity(sessionID, handle string) (OutputActivity, error) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return OutputActivity{}, err
	}
	proc.buffer.mu.Lock()
	defer proc.buffer.mu.Unlock()
	return proc.buffer.activity, nil
}

// OnNextWrite calls notify once, on the program's first write that seen does
// not include. It returns false without arming when that write has already
// happened. Other writes call nothing. notify runs on the writer and must not
// block.
func (r *Output) OnNextWrite(sessionID, handle string, seen OutputActivity, notify func()) (cancel func(), armed bool, err error) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return nil, false, err
	}
	buffer := proc.buffer
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	if buffer.activity != seen {
		return nil, false, nil
	}
	notice := &writeNotice{notify: notify}
	buffer.notices = append(buffer.notices, notice)
	return func() {
		buffer.mu.Lock()
		defer buffer.mu.Unlock()
		buffer.notices = slices.DeleteFunc(buffer.notices, func(n *writeNotice) bool { return n == notice })
	}, true, nil
}

// LiveRuns reports what the registry knows of the session's jobs that their run
// records do not hold, and the time on the clock LastWrite uses.
func (r *Registry) LiveRuns(sessionID string) (map[string]processruns.Live, time.Duration) {
	sessionID = strings.TrimSpace(sessionID)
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
		if proc.buffer.activity.Writes > 0 {
			at := proc.buffer.activity.LastAt
			run.LastWrite = &at
		}
		proc.buffer.mu.Unlock()
		live[handle] = run
	}
	for handle, end := range r.Output.unrecorded[sessionID] {
		run := live[handle]
		run.End = &end
		live[handle] = run
	}
	return live, r.Output.mono()
}
