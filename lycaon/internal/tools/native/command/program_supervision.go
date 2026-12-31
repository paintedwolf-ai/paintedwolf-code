package command

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// ProgramInterrupter is the receipt owner's host-loss reconciliation.
type ProgramInterrupter interface {
	InterruptPrograms(ctx context.Context, sessionID, detailReference string) (int64, error)
}

// ErrProgramStopped is the cancellation cause of an explicit stop.
var ErrProgramStopped = errors.New("command program stopped")

// ErrProgramInterrupted is the cancellation cause when the host interrupts a
// program at the statement it waits at.
var ErrProgramInterrupted = errors.New("command program interrupted")

// errSupervisorLost is the cancellation cause when supervision is lost.
var errSupervisorLost = errors.New("command program supervisor lost")

// ProgramSupervisor keeps live programs in memory under host supervision. It
// holds no interpreter checkpoint: stop closes admission, then cancels owned
// work; loss interrupts the program and reconciles receipts without replay.
type ProgramSupervisor struct {
	Interrupter ProgramInterrupter
	// Background is the session process registry that holds & jobs.
	Background     *bgprocess.Registry
	DerivedWatches DerivedWatchRegistrar

	mu       sync.Mutex
	programs map[string]*supervisedProgram
	sessions map[string]*SessionJobs
}

func (s *ProgramSupervisor) SetDerivedWatches(registrar DerivedWatchRegistrar) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.DerivedWatches = registrar
	for _, jobs := range s.sessions {
		jobs.mu.Lock()
		jobs.DerivedWatches = registrar
		jobs.mu.Unlock()
	}
	s.mu.Unlock()
}

// Jobs returns the session's job set; wait and kill read the same outcomes
// StartJob records.
func (s *ProgramSupervisor) Jobs(sessionID, projectID string) *SessionJobs {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, program := range s.programs {
		if program.sessionID == sessionID && program.closed && program.sessionJobs != nil {
			return program.sessionJobs
		}
	}
	if s.sessions == nil {
		s.sessions = map[string]*SessionJobs{}
	}
	jobs, ok := s.sessions[sessionID]
	if !ok {
		jobs = &SessionJobs{
			Registry:       s.Background,
			Supervisor:     s,
			DerivedWatches: s.DerivedWatches,
			SessionID:      sessionID,
			ProjectID:      projectID,
		}
		s.sessions[sessionID] = jobs
	} else if jobs.DerivedWatches == nil && s.DerivedWatches != nil {
		jobs.DerivedWatches = s.DerivedWatches
	}
	return jobs
}

// jobRest is what a job that ended did not start: its record of starts and
// how its program names statements.
type jobRest struct {
	starts *commandprogram.StatementStarts
	name   func([]commandprogram.UnstartedStatement) bgprocess.UnstartedStatements
}

func (r *jobRest) unstarted() bgprocess.UnstartedStatements {
	if r == nil {
		return bgprocess.UnstartedStatements{}
	}
	return r.name(r.starts.Unstarted())
}

// StartJob supervises one statement-trailing & job in the session registry
// under commandLine, the statement as the model wrote it.
func (s *ProgramSupervisor) StartJob(ctx context.Context, invocation toolcontract.OperationInvocation, commandLine string, rest *jobRest, run func(context.Context, string, commandprogram.Streams) (toolcontract.ProducerResult, error)) (commandprogram.StartedJob, error) {
	if s == nil || s.Background == nil {
		return commandprogram.StartedJob{}, fmt.Errorf("program jobs require the session process registry")
	}
	id, _ := ctx.Value(supervisedKey{}).(string)
	s.mu.Lock()
	program := s.programs[id]
	var jobs *SessionJobs
	if program != nil && !program.closed && program.sessionID == invocation.SessionID {
		jobs = program.sessionJobs
	}
	s.mu.Unlock()
	if jobs == nil {
		return commandprogram.StartedJob{}, ErrProgramStopped
	}
	return jobs.start(ctx, invocation.Scope.Directory, commandLine, rest, func(jobCtx context.Context, handle string, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
		return run(hitl.WithStopContext(jobCtx, jobCtx), handle, streams)
	})
}

// runSupervision is one run's supervision port; it names each & job by the
// statement's own source.
type runSupervision struct {
	*ProgramSupervisor
	run *programRun
}

func (s runSupervision) StartJob(ctx context.Context, invocation toolcontract.OperationInvocation, starts *commandprogram.StatementStarts, run func(context.Context, string, commandprogram.Streams) (toolcontract.ProducerResult, error)) (commandprogram.StartedJob, error) {
	return s.ProgramSupervisor.StartJob(ctx, invocation, jobCommandLine(s.run.sourceText(invocation.SourceUnitID), invocation.Span), &jobRest{starts: starts, name: s.run.unstartedStatements}, run)
}

func jobCommandLine(source string, span toolcontract.SourceSpan) string {
	if span.StartByte >= 0 && span.StartByte < span.EndByte && span.EndByte <= len(source) {
		if text := strings.TrimSpace(source[span.StartByte:span.EndByte]); text != "" {
			return text
		}
	}
	return "background job"
}

type supervisedProgram struct {
	sessionID string
	// handle names the program once it continues past its call.
	handle      string
	sessionJobs *SessionJobs
	closed      bool
	cancel      context.CancelCauseFunc
	jobs        map[int]*supervisedJob
	nextJob     int
	foreground  bool
	// interrupted records a foreground the host interrupted.
	interrupted bool
	// jobsStopped counts the & jobs an explicit stop ended with the program.
	jobsStopped int
	settle      func(stopped bool)
}

type supervisedKey struct{}

var _ commandprogram.ProgramSupervision = runSupervision{}

// RunProgram supervises one program to its aggregate outcome. A stop or loss
// overrides the evaluator's status with the typed host stop; children keep the
// outcomes their owners already settled.
func (s *ProgramSupervisor) RunProgram(ctx context.Context, root toolcontract.OperationInvocation, run func(context.Context) (toolcontract.ProducerResult, error)) (toolcontract.ProducerResult, error) {
	if s == nil || run == nil || root.Identity.ProgramID == "" {
		return toolcontract.ProducerResult{}, fmt.Errorf("program supervision requires a supervisor, program and body")
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	program := &supervisedProgram{sessionID: root.SessionID, cancel: cancel}
	s.mu.Lock()
	if s.programs == nil {
		s.programs = map[string]*supervisedProgram{}
	}
	if _, exists := s.programs[root.Identity.ProgramID]; exists {
		s.mu.Unlock()
		return toolcontract.ProducerResult{}, fmt.Errorf("program %s is already supervised", root.Identity.ProgramID)
	}
	program.sessionJobs = s.sessions[root.SessionID]
	if admitted, ok := ctx.Value(sessionJobsKey{}).(programJobsBinding); ok && admitted.owner != program.sessionJobs {
		s.mu.Unlock()
		return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, StopCode: policycode.ToolOwnerInterrupted, EffectCertainty: toolcontract.EffectUnknown}, ErrProgramStopped
	}
	if program.sessionJobs != nil {
		closed := program.sessionJobs.closed.Load()
		if closed {
			s.mu.Unlock()
			return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, StopCode: policycode.ToolOwnerInterrupted, EffectCertainty: toolcontract.EffectUnknown}, ErrProgramStopped
		}
	}
	s.programs[root.Identity.ProgramID] = program
	s.mu.Unlock()
	defer s.foregroundDone(root.Identity.ProgramID)
	ctx = context.WithValue(ctx, supervisedKey{}, root.Identity.ProgramID)
	// Approval waits follow supervision, including after the initiating turn ends.
	result, err := run(hitl.WithStopContext(ctx, ctx))
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, ErrProgramStopped), errors.Is(cause, errSupervisorLost), errors.Is(cause, ErrProgramInterrupted):
		stopped := toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, StopCode: policycode.ToolOwnerInterrupted, EffectCertainty: reportedEffectCertainty(result.EffectCertainty)}
		if errors.Is(cause, ErrProgramInterrupted) {
			// An interrupted wait is the program's typed stop; its result still reaches the turn.
			data := map[string]any{"program_id": root.Identity.ProgramID}
			s.mu.Lock()
			if program.jobsStopped > 0 {
				data["jobs_stopped"] = program.jobsStopped
			}
			s.mu.Unlock()
			return stopped, errors.Join(err, cause, toolrejection.RejectInvalidArguments(policycode.ToolOwnerInterrupted, data))
		}
		return stopped, errors.Join(err, cause)
	}
	return result, err
}

// NamedJobs returns the command lines of the session's running jobs that words
// name.
func (s *ProgramSupervisor) NamedJobs(sessionID string, words []string) []string {
	s.mu.Lock()
	jobs := s.sessions[sessionID]
	registry := s.Background
	s.mu.Unlock()
	if jobs == nil {
		jobs = &SessionJobs{Registry: registry, Supervisor: s, SessionID: sessionID}
	}
	var lines []string
	for _, word := range words {
		handle, err := jobs.Resolve(word)
		if err != nil {
			return nil
		}
		if _, running := registry.State(sessionID, handle); !running {
			return nil
		}
		line, err := registry.CommandLine(sessionID, handle)
		if err != nil || line == "" {
			return nil
		}
		lines = append(lines, line)
	}
	return lines
}

// continueAs records the handle a running program continues under.
func (s *ProgramSupervisor) continueAs(programID, handle string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if program := s.programs[programID]; program != nil {
		program.handle = handle
	}
}

// continuedHandle is the handle ctx's program continues under, or empty while
// its call still holds it.
func (s *ProgramSupervisor) continuedHandle(ctx context.Context) string {
	id, _ := ctx.Value(supervisedKey{}).(string)
	if s == nil || id == "" {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if program := s.programs[id]; program != nil {
		return program.handle
	}
	return ""
}

// AdmitChild refuses new children once their program's admission is closed.
// Dispatch calls it before every child, before any owner is reached.
func (s *ProgramSupervisor) AdmitChild(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id, _ := ctx.Value(supervisedKey{}).(string)
	if s == nil || id == "" {
		return fmt.Errorf("program child is outside supervision")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	program, ok := s.programs[id]
	if !ok || program.closed {
		return toolrejection.RejectInvalidArguments(policycode.ToolOwnerInterrupted, map[string]any{"program_id": id, "reason": "program admission closed"})
	}
	return nil
}

// Stop closes admission for the session's programs and then cancels them. The
// returned IDs acknowledge the request; settlement reports the actual exit.
func (s *ProgramSupervisor) Stop(sessionID string) []string {
	return s.end(sessionID, ErrProgramStopped, bgprocess.TerminationStoppedByUser)
}

// Lost handles supervisor loss for a live host: programs are interrupted,
// receipts reconciled through the owner, and nothing is replayed.
func (s *ProgramSupervisor) Lost(ctx context.Context, sessionID, detailReference string) (int64, error) {
	s.end(sessionID, errSupervisorLost, bgprocess.TerminationReasonFromContext(ctx, bgprocess.TerminationAppQuit))
	if s.Interrupter == nil {
		return 0, fmt.Errorf("program supervisor has no receipt reconciliation")
	}
	return s.Interrupter.InterruptPrograms(ctx, sessionID, detailReference)
}

// Interrupt cancels a program's foreground at the statement it waits at. Its
// & jobs keep running under supervision, as a shell's background jobs outlive
// an interrupted foreground. It reports whether a foreground was running.
func (s *ProgramSupervisor) Interrupt(programID string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	program, ok := s.programs[programID]
	running := ok && !program.foreground && !program.closed
	if running {
		program.interrupted = true
	}
	s.mu.Unlock()
	if running {
		program.cancel(ErrProgramInterrupted)
	}
	return running
}

// StopProgram closes a program's admission, cancels its foreground if still
// running, and stops its held & jobs, for an explicit stop of the program's
// handle. Each external command leads its own session, which ends with its job.
func (s *ProgramSupervisor) StopProgram(programID string, reason bgprocess.TerminationReason) {
	if s == nil {
		return
	}
	if reason == "" {
		reason = bgprocess.TerminationStoppedByAgent
	}
	s.mu.Lock()
	program, ok := s.programs[programID]
	if !ok || program.closed {
		s.mu.Unlock()
		return
	}
	program.closed = true
	interruptForeground := !program.foreground
	if interruptForeground {
		program.interrupted = true
	}
	cancel := program.cancel
	jobs := make([]*supervisedJob, 0, len(program.jobs))
	for _, job := range program.jobs {
		jobs = append(jobs, job)
	}
	program.jobsStopped = len(jobs)
	s.mu.Unlock()
	if interruptForeground {
		cancel(bgprocess.WithCauseReason(ErrProgramInterrupted, reason))
	}
	for _, job := range jobs {
		job.end(ErrProgramStopped, reason)
	}
}

func (s *ProgramSupervisor) end(sessionID string, cause error, reason bgprocess.TerminationReason) []string {
	if s == nil {
		return nil
	}
	if reason == "" {
		reason = bgprocess.TerminationStoppedByAgent
	}
	s.mu.Lock()
	var ids []string
	var cancels []context.CancelCauseFunc
	var jobs []*supervisedJob
	for id, program := range s.programs {
		if program.sessionID != sessionID || program.closed {
			continue
		}
		program.closed = true
		ids = append(ids, id)
		cancels = append(cancels, program.cancel)
		for _, job := range program.jobs {
			jobs = append(jobs, job)
		}
	}
	s.mu.Unlock()
	typedCause := bgprocess.WithCauseReason(cause, reason)
	for _, cancel := range cancels {
		cancel(typedCause)
	}
	for _, job := range jobs {
		job.end(cause, reason)
	}
	return ids
}

// supervisedJob is one held & job: its context and the registry stop that
// marks the job's handle stopped when supervision ends it.
type supervisedJob struct {
	mu        sync.Mutex
	cancel    context.CancelCauseFunc
	stop      func(bgprocess.TerminationReason)
	stopped   bool
	reason    bgprocess.TerminationReason
	delivered bool
}

func (j *supervisedJob) end(cause error, reason bgprocess.TerminationReason) {
	if reason == "" {
		reason = bgprocess.TerminationReasonOf(cause)
	}
	if reason == "" {
		reason = bgprocess.TerminationStoppedByAgent
	}
	var stop func(bgprocess.TerminationReason)
	j.mu.Lock()
	if !j.stopped {
		j.stopped = true
		j.reason = reason
	}
	winningReason := j.reason
	if j.stop != nil && !j.delivered {
		j.delivered = true
		stop = j.stop
	}
	j.mu.Unlock()
	if stop != nil {
		stop(winningReason)
	}
	j.cancel(bgprocess.WithCauseReason(cause, winningReason))
}

// Hold keeps a program supervised for one & job beyond its foreground. The
// job context keeps the program's identity, survives the launching call and
// ends on Stop or loss, which also calls the stop registered with setStop.
// release ends the hold exactly once.
func (s *ProgramSupervisor) Hold(ctx context.Context) (jobCtx context.Context, setStop func(func(bgprocess.TerminationReason)), release func(), err error) {
	id, _ := ctx.Value(supervisedKey{}).(string)
	if s == nil || id == "" {
		return nil, nil, nil, fmt.Errorf("program job is outside supervision")
	}
	jobCtx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	job := &supervisedJob{cancel: cancel}
	s.mu.Lock()
	program, ok := s.programs[id]
	if !ok || program.closed {
		s.mu.Unlock()
		cancel(ErrProgramStopped)
		return nil, nil, nil, toolrejection.RejectInvalidArguments(policycode.ToolOwnerInterrupted, map[string]any{"program_id": id, "reason": "program admission closed"})
	}
	if program.jobs == nil {
		program.jobs = map[int]*supervisedJob{}
	}
	program.nextJob++
	key := program.nextJob
	program.jobs[key] = job
	s.mu.Unlock()
	var once sync.Once
	setStop = func(stop func(bgprocess.TerminationReason)) {
		if stop == nil {
			return
		}
		var deliver bool
		var winningReason bgprocess.TerminationReason
		job.mu.Lock()
		if job.stop == nil {
			job.stop = stop
		}
		if job.stopped && !job.delivered && job.stop != nil {
			job.delivered = true
			deliver = true
			winningReason = job.reason
		}
		job.mu.Unlock()
		if deliver {
			stop(winningReason)
		}
	}
	return jobCtx, setStop, func() {
		once.Do(func() {
			cancel(nil)
			s.mu.Lock()
			delete(program.jobs, key)
			s.mu.Unlock()
			s.finishIfIdle(id)
		})
	}, nil
}

// AfterJobs runs settle once the program's foreground and every held job end;
// stopped reports whether a stop or loss closed the program first.
func (s *ProgramSupervisor) AfterJobs(programID string, settle func(stopped bool)) {
	s.mu.Lock()
	program, ok := s.programs[programID]
	if ok {
		program.settle = settle
	}
	s.mu.Unlock()
	if !ok {
		settle(false)
		return
	}
	s.finishIfIdle(programID)
}

func (s *ProgramSupervisor) foregroundDone(programID string) {
	s.mu.Lock()
	if program, ok := s.programs[programID]; ok {
		program.foreground = true
	}
	s.mu.Unlock()
	s.finishIfIdle(programID)
}

func (s *ProgramSupervisor) finishIfIdle(programID string) {
	s.mu.Lock()
	program, ok := s.programs[programID]
	if !ok || !program.foreground || len(program.jobs) > 0 || program.settle == nil {
		s.mu.Unlock()
		return
	}
	delete(s.programs, programID)
	settle, stopped := program.settle, program.closed || program.interrupted
	s.mu.Unlock()
	settle(stopped)
}

// DisposeSession closes the retained owner before draining registered jobs. A
// failed drain keeps that owner closed for retry; no tombstone outlives it.
func (s *ProgramSupervisor) DisposeSession(ctx context.Context, sessionID string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	jobs := s.sessions[sessionID]
	s.mu.Unlock()
	if jobs != nil {
		jobs.mu.Lock()
		jobs.closed.Store(true)
		jobs.mu.Unlock()
	}
	reason := bgprocess.TerminationReasonFromContext(ctx, bgprocess.TerminationChatDeleted)
	s.end(sessionID, ErrProgramStopped, reason)
	if s.Background != nil {
		if err := s.Background.Lifecycle.DrainSession(ctx, sessionID, reason); err != nil {
			return err
		}
	}
	s.mu.Lock()
	if s.sessions[sessionID] == jobs {
		delete(s.sessions, sessionID)
	}
	s.mu.Unlock()
	return nil
}

// Missing or malformed effect reports cannot prove whether an effect happened.
func reportedEffectCertainty(observed toolcontract.EffectCertainty) toolcontract.EffectCertainty {
	switch observed {
	case toolcontract.EffectNone, toolcontract.EffectAttempted, toolcontract.EffectCompleted, toolcontract.EffectUnknown:
		return observed
	}
	return toolcontract.EffectUnknown
}
