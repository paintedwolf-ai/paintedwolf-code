package command

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// programCall ties one command call to its program. The program follows the
// call's cancellation until the call parks.
type programCall struct {
	ctx context.Context
	// started is the program's start on the runtime clock.
	started time.Time
	park    *programPark
	end     func()
	detach  func() bool
}

func (r *ProgramRuntime) newProgramCall(ctx context.Context) (context.Context, *programCall) {
	clock := r.clock()
	call := &programCall{started: clock.Now()}
	call.park = newProgramPark(clock, call, r.parkThreshold())
	programCtx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	call.detach = context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })
	call.end = func() { cancel(nil) }
	call.ctx = programCtx
	return programCtx, call
}

// programPark is one call's watch over its program's waits. It signals each
// wait that should park the call. A
// signal parks only through claim, which holds while that wait is still the
// program's current one, so a wait that ended before its signal was taken
// never parks the call.
type programPark struct {
	clock     commandprogram.Clock
	started   time.Time
	threshold time.Duration
	// parks carries the latest wait that should park the call.
	parks chan *blockedWait
	// wentOn hears that the program awaits something.
	wentOn func()
	// personWait is how long the program has waited on a person, which does
	// not count as inline time.
	personWait func(at time.Time) time.Duration

	mu        sync.Mutex
	blocked   *blockedWait
	parked    bool
	settled   bool
	stopTimer func() bool
	// plan records how to continue the program from a wait; resume is the
	// latest record and keep puts a newer one on the lease.
	plan   func(commandprogram.WaitState) json.RawMessage
	resume json.RawMessage
	keep   func(json.RawMessage)
}

// blockedWait is one reported wait; its identity is the claim token.
type blockedWait struct{ state commandprogram.WaitState }

var _ commandprogram.ProgramWaits = (*programPark)(nil)

func newProgramPark(clock commandprogram.Clock, call *programCall, threshold time.Duration) *programPark {
	return &programPark{clock: clock, started: call.started, threshold: threshold, parks: make(chan *blockedWait, 1)}
}

func (p *programPark) Block(_ context.Context, state commandprogram.WaitState) (func(), error) {
	blocked := &blockedWait{state: state}
	p.mu.Lock()
	p.blocked = blocked
	if p.parked {
		p.planLocked()
	}
	p.considerLocked(blocked)
	p.mu.Unlock()
	if p.wentOn != nil {
		p.wentOn()
	}
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.blocked == blocked {
			p.blocked = nil
			p.stopTimerLocked()
		}
	}, nil
}

// considerLocked signals a wait that ends after the inline budget. A wait that
// no timer ends has no known wake, so it signals if it still holds the program
// when the budget runs out.
func (p *programPark) considerLocked(blocked *blockedWait) {
	if p.parked || p.settled {
		return
	}
	p.stopTimerLocked()
	now := p.clock.Now()
	inline := p.started.Add(p.threshold)
	if p.personWait != nil {
		inline = inline.Add(p.personWait(now))
	}
	waitInline := inline
	if later := now.Add(p.threshold); later.After(waitInline) {
		waitInline = later
	}
	until := blocked.state.Until
	switch {
	case !until.IsZero() && !until.After(waitInline):
	case until.IsZero() && now.Before(inline):
		p.stopTimer = p.clock.AfterFunc(inline.Sub(now), func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.blocked == blocked {
				p.signalLocked(blocked)
			}
		})
	default:
		p.signalLocked(blocked)
	}
}

// signalLocked replaces any untaken signal with this wait's.
func (p *programPark) signalLocked(blocked *blockedWait) {
	if p.parked || p.settled {
		return
	}
	select {
	case <-p.parks:
	default:
	}
	p.parks <- blocked
}

// claim takes the park for a signaled wait that still holds the program.
func (p *programPark) claim(blocked *blockedWait) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.parked || p.settled || p.blocked != blocked {
		return false
	}
	p.parked = true
	p.planLocked()
	p.stopTimerLocked()
	return true
}

// claimProgram takes the park when the foreground budget expires, unless the
// program has already parked or settled.
func (p *programPark) claimProgram() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.parked || p.settled {
		return false
	}
	p.parked = true
	p.planLocked()
	p.stopTimerLocked()
	return true
}

// planLocked records how to continue the program from its current wait. The
// lock keeps the program in that wait meanwhile.
func (p *programPark) planLocked() {
	if p.plan == nil {
		return
	}
	var resume json.RawMessage
	if p.blocked != nil {
		resume = p.plan(p.blocked.state)
	}
	if bytes.Equal(resume, p.resume) {
		return
	}
	p.resume = resume
	if p.keep != nil {
		p.keep(resume)
	}
}

// planWith sets how waits are recorded once the call parks.
func (p *programPark) planWith(plan func(commandprogram.WaitState) json.RawMessage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.plan = plan
}

func (p *programPark) onWorkers() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.blocked != nil && p.blocked.state.Workers
}

func (p *programPark) atHostWait() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.blocked != nil && p.blocked.state.HostWait()
}

func (p *programPark) currentResume() json.RawMessage {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.resume
}

// keepWith puts every record newer than stored on the lease.
func (p *programPark) keepWith(stored json.RawMessage, keep func(json.RawMessage)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.keep = keep
	if !bytes.Equal(stored, p.resume) {
		keep(p.resume)
	}
}

// release returns a claim whose park did not happen; later waits signal again.
func (p *programPark) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.parked, p.resume = false, nil
}

func (p *programPark) stopTimerLocked() {
	if p.stopTimer != nil {
		p.stopTimer()
		p.stopTimer = nil
	}
}

// settle ends the watch once the program ended in the foreground.
func (p *programPark) settle() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.settled = true
	p.stopTimerLocked()
}

// screenResume withholds a resume command that carries text the program's own
// output would have been screened for.
func screenResume(ctx context.Context, projector *captureprojection.Projector, run *programRun, resume *commandprogram.Resume) *commandprogram.Resume {
	if resume == nil || resume.Command == "" {
		return resume
	}
	text := resume.Command
	if resume.Cwd != "" {
		text += "\n" + resume.Cwd
	}
	if carriesSecret(ctx, projector, run, text) {
		return &commandprogram.Resume{Unavailable: commandprogram.ResumeGapWithheld}
	}
	return resume
}

// screenSignaled fits the command lines of signaled programs for the receipt
// and leaves out those that carry such text.
func screenSignaled(ctx context.Context, projector *captureprojection.Projector, run *programRun, signaled []tools.SignaledProgram) {
	for i := range signaled[:min(len(signaled), receiptSignaledPrograms)] {
		line := strings.TrimSpace(signaled[i].Command)
		if line != "" && carriesSecret(ctx, projector, run, line) {
			line = ""
		}
		signaled[i].Command = runeclamp.FitBytes(line, signaledCommandBytes)
	}
}

// screenUnstarted fits the command words of programs that did not start for the
// receipt and leaves out those that carry such text.
func screenUnstarted(ctx context.Context, projector *captureprojection.Projector, run *programRun, unstarted []tools.UnstartedProgram) {
	for i := range unstarted[:min(len(unstarted), receiptUnstartedPrograms)] {
		if word := unstarted[i].Program; word != "" && carriesSecret(ctx, projector, run, word) {
			unstarted[i].Program = ""
		}
		unstarted[i].Program = runeclamp.FitBytes(unstarted[i].Program, signaledCommandBytes)
	}
}

// carriesSecret reports text that output screening would redact or cannot screen.
func carriesSecret(ctx context.Context, projector *captureprojection.Projector, run *programRun, text string) bool {
	screening := run.capture.Screening
	screening.Policy = secretmatch.StreamPolicy{ManagedEchoes: true, Cut: false}
	screened, err := projector.ScreenStream(ctx, run.capture.Scope, "capture.native", strings.NewReader(text), io.Discard, screening)
	return err != nil || screened.Redacted
}

// storedResume is the record a parked program's lease keeps of how to continue
// it. Executions are how many the program had started: once it starts another,
// the plan no longer describes what is left.
type storedResume struct {
	Plan       commandprogram.ResumePlan `json:"plan"`
	Executions int64                     `json:"executions"`
}

// recordStoredResume records how to continue a program held by state.
func recordStoredResume(ctx context.Context, r *ProgramRuntime, run *programRun, state commandprogram.WaitState) json.RawMessage {
	if state.Resume == nil {
		return nil
	}
	programID := run.root.Identity.ProgramID
	executions, err := r.Recorder.StartedProgramExecutions(ctx, programID)
	if err != nil {
		slog.WarnContext(ctx, "parked program keeps no resume command", "program_id", programID, "error", err)
		return nil
	}
	plan := state.Resume()
	if stated := screenResume(ctx, r.Projector, run, plan.At(r.clock().Now())); stated.Unavailable != "" {
		plan = commandprogram.ResumePlan{Unavailable: stated.Unavailable}
	}
	stored, err := literaljson.Marshal(storedResume{Plan: plan, Executions: executions})
	if err != nil {
		slog.WarnContext(ctx, "parked program keeps no resume command", "program_id", programID, "error", err)
		return nil
	}
	return stored
}

// lostResume states a stored plan after a restart, which ends every job and
// keeps nothing of what the program did after the plan was made.
func lostResume(ctx context.Context, r *ProgramRuntime, programID string, stored json.RawMessage) (*commandprogram.Resume, error) {
	if len(stored) == 0 || string(stored) == "null" {
		return nil, nil
	}
	var kept storedResume
	if err := json.Unmarshal(stored, &kept); err != nil {
		slog.WarnContext(ctx, "how to continue a lost program cannot be read", "program_id", programID, "error", err)
		return nil, nil
	}
	executions, err := r.Recorder.StartedProgramExecutions(ctx, programID)
	if err != nil {
		return nil, err
	}
	switch {
	case executions != kept.Executions:
		return &commandprogram.Resume{Unavailable: commandprogram.ResumeGapProgress}, nil
	case kept.Plan.Jobs:
		return &commandprogram.Resume{Unavailable: commandprogram.ResumeGapJobs}, nil
	}
	return kept.Plan.At(r.clock().Now()), nil
}
