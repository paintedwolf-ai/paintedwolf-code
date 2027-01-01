// Package programstages counts the external stages of a program toward the background job that carries it.
package programstages

import (
	"context"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
)

// Settler records a stage's final reports. Only its first call counts.
type Settler func(confine.SandboxRefusals, []confine.EgressHost, ...confine.GitTransportObservation)

// Tracker counts a program's external stages toward the background job
// that carries it. Until a root program is continued as a job, its stages are
// held here and handed to the job when it starts.
type Tracker struct {
	mu      sync.Mutex
	job     *Job
	held    []*heldStage
	history bgprocess.ProgramHistory
	// refused runs once when a held stage reports a refusal.
	refused func()
}

// Job is the background job that carries a program.
type Job struct {
	enter  func(*bgprocess.ProgramStay) error
	attach func(bgprocess.ProgramStage) Settler
}

// JobOf names a session's program job. Its stages report under ctx.
func JobOf(ctx context.Context, registry *bgprocess.Registry, sessionID, handle string) *Job {
	return &Job{
		enter: func(stay *bgprocess.ProgramStay) error { return registry.EnterFolder(sessionID, handle, stay) },
		attach: func(stage bgprocess.ProgramStage) Settler {
			return registry.AttachProgramStage(ctx, sessionID, handle, stage)
		},
	}
}

type heldStage struct {
	stage  bgprocess.ProgramStage
	settle Settler
}

type trackerKey struct{}

// WithTracker counts every stage launched under the returned context.
func WithTracker(ctx context.Context, tracker *Tracker) context.Context {
	return context.WithValue(ctx, trackerKey{}, tracker)
}

// Bound routes every stage straight to a running job.
func Bound(job *Job) *Tracker {
	return &Tracker{job: job}
}

// Enter admits a process that is about to start in folder to the job that
// carries its program, if one does. The caller leaves when the process has
// ended or did not start.
func Enter(ctx context.Context, folder bgprocess.Folder) (leave func(), err error) {
	stay := bgprocess.NewProgramStay(folder)
	t, _ := ctx.Value(trackerKey{}).(*Tracker)
	if t == nil {
		return stay.End, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job != nil {
		return stay.End, t.job.enter(stay)
	}
	t.history.Stays = append(slices.DeleteFunc(t.history.Stays, (*bgprocess.ProgramStay).Ended), stay)
	return stay.End, nil
}

// Attach counts an external stage toward the tracker ctx carries, if any.
func Attach(ctx context.Context, stage bgprocess.ProgramStage) Settler {
	t, _ := ctx.Value(trackerKey{}).(*Tracker)
	if t == nil {
		return func(confine.SandboxRefusals, []confine.EgressHost, ...confine.GitTransportObservation) {}
	}
	t.mu.Lock()
	if t.job != nil {
		defer t.mu.Unlock()
		return t.job.attach(stage)
	}
	held := &heldStage{stage: stage}
	t.held = append(t.held, held)
	t.mu.Unlock()
	if lease := stage.Lease; lease != nil {
		lease.OnRefusal(func() {
			if len(lease.Refusals().Refusals) > 0 {
				t.heldRefused()
			}
		})
		if len(lease.Refusals().Refusals) > 0 {
			t.heldRefused()
		}
	}
	return t.settleHeld(held)
}

// OnHeldRefusal runs fn once, on its own goroutine, when a stage held for a
// job that does not exist yet reports a refusal, including one
// already reported.
func (t *Tracker) OnHeldRefusal(fn func()) {
	t.mu.Lock()
	if t.job != nil {
		t.mu.Unlock()
		return
	}
	t.refused = fn
	refused := len(t.history.Settled.Refusals) > 0
	for _, held := range t.held {
		refused = refused || (held.stage.Lease != nil && len(held.stage.Lease.Refusals().Refusals) > 0)
	}
	t.mu.Unlock()
	if refused {
		t.heldRefused()
	}
}

func (t *Tracker) heldRefused() {
	t.mu.Lock()
	fn := t.refused
	if t.job != nil {
		fn = nil
	}
	t.refused = nil
	t.mu.Unlock()
	if fn != nil {
		go fn()
	}
}

func (t *Tracker) settleHeld(held *heldStage) Settler {
	return func(refusals confine.SandboxRefusals, network []confine.EgressHost, transports ...confine.GitTransportObservation) {
		t.mu.Lock()
		if held.settle != nil {
			settle := held.settle
			t.mu.Unlock()
			settle(refusals, network, transports...)
			return
		}
		i := slices.Index(t.held, held)
		if i >= 0 {
			t.held = slices.Delete(t.held, i, i+1)
			t.history.Settle(held.stage, refusals, network, transports...)
		}
		t.mu.Unlock()
		if i >= 0 && len(refusals.Refusals) > 0 {
			t.heldRefused()
		}
	}
}

// Bind starts the program's job from what its stages gathered so far and where
// they work, then hands running stages to it. Stages launching meanwhile wait
// on the lock and go to the job.
func (t *Tracker) Bind(
	start func(bgprocess.ProgramHistory, confine.SandboxRefusals) (string, error),
	job func(handle string) *Job,
) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	history := t.history
	observed := history.Settled
	for _, held := range t.held {
		stage := held.stage
		if !history.Boundary.Applied && stage.Boundary.Applied {
			history.Boundary, history.Report = stage.Boundary, stage.Report
		}
		if stage.Lease != nil {
			observed = observed.Merge(stage.Lease.Refusals())
		}
	}
	history.RefusalsShown = len(observed.Refusals)
	handle, err := start(history, observed)
	if err != nil {
		return "", err
	}
	t.job = job(handle)
	for _, held := range t.held {
		held.settle = t.job.attach(held.stage)
	}
	t.held = nil
	return handle, nil
}
