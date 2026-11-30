package command

import (
	"context"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
)

// stageSettler records a stage's final reports. Only its first call counts.
type stageSettler func(confine.SandboxRefusals, []confine.EgressHost, ...confine.GitTransportObservation)

// stageTracker counts a program's external stages toward the background job
// that carries it. Until a root program is continued as a job, its stages are
// held here and handed to the job when it starts.
type stageTracker struct {
	mu      sync.Mutex
	attach  func(bgprocess.ProgramStage) stageSettler
	held    []*heldStage
	history bgprocess.ProgramHistory
	// refused runs once when a held stage reports a refusal.
	refused func()
}

type heldStage struct {
	stage  bgprocess.ProgramStage
	settle stageSettler
}

type stageTrackerKey struct{}

func withStageTracker(ctx context.Context, tracker *stageTracker) context.Context {
	return context.WithValue(ctx, stageTrackerKey{}, tracker)
}

// boundStageTracker routes every stage straight to a running job.
func boundStageTracker(attach func(bgprocess.ProgramStage) stageSettler) *stageTracker {
	return &stageTracker{attach: attach}
}

// attachProgramStage counts an external stage toward the program job that
// owns ctx, if any.
func attachProgramStage(ctx context.Context, stage bgprocess.ProgramStage) stageSettler {
	t, _ := ctx.Value(stageTrackerKey{}).(*stageTracker)
	if t == nil {
		return func(confine.SandboxRefusals, []confine.EgressHost, ...confine.GitTransportObservation) {}
	}
	t.mu.Lock()
	if t.attach != nil {
		defer t.mu.Unlock()
		return t.attach(stage)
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

// onHeldRefusal runs fn once, on its own goroutine, when a stage held for a
// job that does not exist yet reports a refusal, including one
// already reported.
func (t *stageTracker) onHeldRefusal(fn func()) {
	t.mu.Lock()
	if t.attach != nil {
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

func (t *stageTracker) heldRefused() {
	t.mu.Lock()
	fn := t.refused
	if t.attach != nil {
		fn = nil
	}
	t.refused = nil
	t.mu.Unlock()
	if fn != nil {
		go fn()
	}
}

func (t *stageTracker) settleHeld(held *heldStage) stageSettler {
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

// bind starts the program's job from what its stages gathered so far, then
// hands running stages to it. Stages launching meanwhile wait on the lock and
// attach to the job.
func (t *stageTracker) bind(
	start func(bgprocess.ProgramHistory, confine.SandboxRefusals) (string, error),
	attach func(handle string) func(bgprocess.ProgramStage) stageSettler,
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
	t.attach = attach(handle)
	for _, held := range t.held {
		held.settle = t.attach(held.stage)
	}
	t.held = nil
	return handle, nil
}
