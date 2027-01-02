// Package programstages counts the external stages of a program toward the background job that carries it.
package programstages

import (
	"context"
	"log/slog"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
)

// Settler records a stage's final reports. Only its first call counts.
type Settler func(bgprocess.StageEnd)

// Tracker counts a program's external stages toward the background job
// that carries it. Until a root program is continued as a job, its stages are
// held here and handed to the job when it starts.
type Tracker struct {
	mu      sync.Mutex
	job     *Job
	held    []*heldStage
	history bgprocess.ProgramHistory
	// failed is set while the program has not done anything since a refused stage
	// of it failed in a way the program had not had before.
	failed bool
	// passed is set once it went on after such a failure and nobody listened.
	passed bool
	// onPassed runs once when a program without a job goes on after one.
	onPassed func()
	// ready holds a signal once the program listens on every approved port.
	ready chan struct{}
	// looking is set while a look for listeners runs, and lookAgain once there
	// was a reason for another after it began.
	looking, lookAgain bool
	// oneLook keeps an older answer from replacing a newer one.
	oneLook sync.Mutex
}

// New tracks a program that no job carries yet.
func New() *Tracker { return &Tracker{ready: make(chan struct{}, 1)} }

// Job is the background job that carries a program.
type Job struct {
	enter  func(*bgprocess.ProgramStay) error
	attach func(bgprocess.ProgramStage) func(bgprocess.StageEnd) bool
	wentOn func()
}

// JobOf names a session's program job. Its notices are sent under ctx.
func JobOf(ctx context.Context, registry *bgprocess.Registry, sessionID, handle string) *Job {
	return &Job{
		enter: func(stay *bgprocess.ProgramStay) error { return registry.EnterFolder(sessionID, handle, stay) },
		attach: func(stage bgprocess.ProgramStage) func(bgprocess.StageEnd) bool {
			return registry.AttachProgramStage(sessionID, handle, stage)
		},
		wentOn: func() { registry.ProgramWentOn(ctx, sessionID, handle) },
	}
}

type heldStage struct {
	stage  bgprocess.ProgramStage
	settle func(bgprocess.StageEnd) bool
	// listening are the approved ports on which it listened at the last look.
	listening []uint16
	// unreported is set where it can begin to listen without a report.
	unreported bool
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

// Attach counts an external stage toward the tracker ctx carries, if any. Its
// start shows that the program went on after any earlier failure.
func Attach(ctx context.Context, stage bgprocess.ProgramStage) Settler {
	t, _ := ctx.Value(trackerKey{}).(*Tracker)
	if t == nil {
		return func(bgprocess.StageEnd) {}
	}
	t.WentOn()
	held, settle := t.attach(stage)
	// The lease can report at once, so the lock is free here.
	if held != nil && held.mayListen() {
		ctx := context.WithoutCancel(ctx)
		complete := stage.Lease.OnListening(func() { t.lookSoon(ctx) })
		t.mu.Lock()
		held.unreported = !complete
		t.mu.Unlock()
	}
	return settle
}

func (t *Tracker) attach(stage bgprocess.ProgramStage) (*heldStage, Settler) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job != nil {
		settle := t.job.attach(stage)
		return nil, func(end bgprocess.StageEnd) { t.settled(settle(end)) }
	}
	held := &heldStage{stage: stage}
	t.held = append(t.held, held)
	return held, t.settleHeld(held)
}

// mayListen reports a stage whose listener grant names ports. A grant for any
// port serves programs that take free ports for themselves, such as tests, and
// does not say that the program is a server.
func (h *heldStage) mayListen() bool {
	return h.stage.Lease != nil && len(h.stage.Report.ListenPorts) > 0
}

func (t *Tracker) signalLocked() {
	if !t.listensEverywhereLocked() {
		return
	}
	select {
	case t.ready <- struct{}{}:
	default:
	}
}

// Wrote looks for listeners that were not reported, now that the program wrote
// output: a server tends to say that it is up.
func (t *Tracker) Wrote(ctx context.Context) {
	t.mu.Lock()
	missing := slices.ContainsFunc(t.held, func(h *heldStage) bool {
		return h.unreported && slices.ContainsFunc(h.stage.Report.ListenPorts, func(port uint16) bool { return !slices.Contains(h.listening, port) })
	})
	t.mu.Unlock()
	if missing {
		t.lookSoon(context.WithoutCancel(ctx))
	}
}

// lookSoon looks on its own goroutine. One such look runs at a time, and one
// more follows if it was asked for meanwhile.
func (t *Tracker) lookSoon(ctx context.Context) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.looking {
		t.lookAgain = true
		return
	}
	t.looking = true
	go func() {
		for again := true; again; {
			t.Look(ctx)
			t.mu.Lock()
			again = t.lookAgain && len(t.held) > 0
			t.looking, t.lookAgain = again, false
			t.mu.Unlock()
		}
	}()
}

// Look asks the system on which approved ports the running stages listen now.
// For a stage it cannot tell of, what was last seen stays. A look that can tell
// of none signals nothing.
func (t *Tracker) Look(ctx context.Context) {
	t.oneLook.Lock()
	defer t.oneLook.Unlock()
	t.mu.Lock()
	stages := slices.Clone(t.held)
	t.mu.Unlock()
	told := false
	for _, held := range stages {
		if !held.mayListen() {
			continue
		}
		listening, err := held.stage.Lease.Listening(ctx)
		if err != nil {
			slog.DebugContext(ctx, "look for listeners", "error", err)
			continue
		}
		t.mu.Lock()
		held.listening = listening
		t.mu.Unlock()
		told = true
	}
	if !told {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.signalLocked()
}

// Ready signals that the program may listen on every approved port by now. A
// Look and ListensEverywhere say whether it still does.
func (t *Tracker) Ready() <-chan struct{} { return t.ready }

// ListensEverywhere reports that the running stages of a program without a job
// listened on every port approved for them at the last look.
func (t *Tracker) ListensEverywhere() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.listensEverywhereLocked()
}

func (t *Tracker) listensEverywhereLocked() bool {
	listening := t.listeningLocked()
	approved := 0
	for _, held := range t.held {
		for _, port := range held.stage.Report.ListenPorts {
			approved++
			if !slices.Contains(listening, port) {
				return false
			}
		}
	}
	return approved > 0
}

func (t *Tracker) listeningLocked() []uint16 {
	var ports []uint16
	for _, held := range t.held {
		ports = append(ports, held.listening...)
	}
	slices.Sort(ports)
	return slices.Compact(ports)
}

// WentOn tells of a refused stage's failure once the program does something
// after it. A program that ends with the failure tells of it in its result.
func (t *Tracker) WentOn() {
	t.mu.Lock()
	if !t.failed {
		t.mu.Unlock()
		return
	}
	t.failed = false
	tell := t.onPassed
	t.onPassed = nil
	if t.job != nil {
		tell = t.job.wentOn
	}
	t.passed = tell == nil
	t.mu.Unlock()
	if tell != nil {
		go tell()
	}
}

// OnWentOn runs fn once, on its own goroutine, when a program without a job goes
// on after a refused stage of it failed, including a time it already did.
func (t *Tracker) OnWentOn(fn func()) {
	t.mu.Lock()
	passed := t.passed && t.job == nil
	t.passed = false
	if !passed && t.job == nil {
		t.onPassed = fn
	}
	t.mu.Unlock()
	if passed {
		go fn()
	}
}

func (t *Tracker) settled(news bool) {
	if !news {
		return
	}
	t.mu.Lock()
	t.failed = true
	t.mu.Unlock()
}

func (t *Tracker) settleHeld(held *heldStage) Settler {
	return func(end bgprocess.StageEnd) {
		t.mu.Lock()
		if settle := held.settle; settle != nil {
			t.mu.Unlock()
			t.settled(settle(end))
			return
		}
		if i := slices.Index(t.held, held); i >= 0 {
			t.held = slices.Delete(t.held, i, i+1)
			t.failed = t.history.Settle(held.stage, end) || t.failed
		}
		t.signalLocked()
		t.mu.Unlock()
	}
}

// Bind starts the program's job from what its stages gathered so far and where
// they work, then hands running stages to it. Stages launching meanwhile wait
// on the lock and go to the job. The result that names the job tells of the
// failures so far.
func (t *Tracker) Bind(
	start func(bgprocess.ProgramHistory, confine.SandboxRefusals) (string, error),
	job func(handle string) *Job,
) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	history := t.history
	history.Listening = t.listeningLocked()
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
	handle, err := start(history, observed)
	if err != nil {
		return "", err
	}
	t.job = job(handle)
	for _, held := range t.held {
		held.settle = t.job.attach(held.stage)
	}
	t.held, t.failed, t.passed, t.onPassed = nil, false, false, nil
	return handle, nil
}
