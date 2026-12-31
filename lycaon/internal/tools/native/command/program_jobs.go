package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command/programstages"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// SessionJobs puts a program's & jobs in the session's process registry, so
// jobs, wait, kill and command_output share one set of handles.
// A native job has a session numeric identifier; its stop cancels its context.
type SessionJobs struct {
	Registry       *bgprocess.Registry
	Supervisor     *ProgramSupervisor
	DerivedWatches DerivedWatchRegistrar
	SessionID      string
	ProjectID      string

	mu            sync.Mutex
	closed        atomic.Bool
	started       map[string]*shellJob
	waiters       map[string]map[*jobWaiter]bool
	nextNativeID  int
	beforeSetStop func(handle string)
}

func jobActivityState(result toolcontract.ProducerResult, err error) api.CommandActivityState {
	switch result.Terminal {
	case toolcontract.ProducerCompleted:
	case toolcontract.ProducerInterrupted:
		return api.CommandActivityStateInterrupted
	case toolcontract.ProducerRefused:
		return api.CommandActivityStateRefused
	case toolcontract.ProducerFailed:
		return api.CommandActivityStateFailed
	}
	if err == nil && (result.Status == 0 || (result.PublicationEligible && result.PublicationBasis == toolcontract.NativeComparisonPublication)) {
		return api.CommandActivityStateCompleted
	}
	return api.CommandActivityStateFailed
}

type jobWaiter struct{ unblock func() }

// ProgramJobOrigin binds a job to the call that started its program.
type ProgramJobOrigin struct {
	Tool, ToolCallID, RootSessionID string
	ToolContext                     tools.ToolContext
	reviewPathRefusals              PathRefusalReviewer
}

type programJobsBinding struct {
	owner  *SessionJobs
	origin ProgramJobOrigin
}

// sessionJobsKey binds program provenance to its retained session owner.
type sessionJobsKey struct{}

// The registry owns liveness. An ampersand launch adds shell metadata.
// The launching call retains its entries even if the registry evicts an exit.
type shellJob struct {
	handle   string
	number   int
	publicID int
	process  jobProcess
	signal   int
	outcome  *jobOutcome
	starts   *commandprogram.StatementStarts
	joined   bool
}

type programJobs struct{ launches []*shellJob }
type programJobsKey struct{}

type jobOutcome struct {
	result toolcontract.ProducerResult
	err    error
}

type jobProcess struct {
	Identity    hostprocess.Process
	PID         int
	Name        string
	CommandLine string
}

type jobStatus struct {
	Number      int
	PublicID    int
	Process     hostprocess.Process
	Name        string
	Handle      string
	PID         int
	CommandLine string
}

type jobProcessKey struct{}

type jobProcessTracker struct {
	once     sync.Once
	ready    chan struct{}
	onRecord func(jobProcess)
}

func noteJobProcess(ctx context.Context, pid int, args []string) {
	t, _ := ctx.Value(jobProcessKey{}).(*jobProcessTracker)
	if t == nil {
		return
	}
	t.once.Do(func() {
		if t.onRecord != nil {
			p := jobProcess{CommandLine: strings.Join(args, " "), PID: pid}
			if len(args) > 0 {
				p.Name = filepath.Base(args[0])
			}
			if pid > 0 {
				p.Identity, _ = hostprocess.Observe(pid)
			}
			t.onRecord(p)
		}
		close(t.ready)
	})
}

func noteJobNative(ctx context.Context, args []string) {
	noteJobProcess(ctx, 0, args)
}

// BeginProgram releases finished job numbers without renumbering live jobs.
// Retain finished entries while the registry can still supply their results.
func (j *SessionJobs) BeginProgram(ctx context.Context, origin ProgramJobOrigin) (context.Context, error) {
	if j == nil || j.Registry == nil {
		return ctx, nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed.Load() {
		return ctx, ErrProgramStopped
	}
	for handle, job := range j.started {
		known, running := j.Registry.State(j.SessionID, handle)
		if !known {
			delete(j.started, handle)
		} else if !running {
			job.number = 0
		}
	}
	ctx = context.WithValue(ctx, programJobsKey{}, &programJobs{})
	return context.WithValue(ctx, sessionJobsKey{}, programJobsBinding{owner: j, origin: origin}), nil
}

// start runs the job body detached from the launching statement's context.
func (j *SessionJobs) start(ctx context.Context, commandLine string, rest *jobRest, run func(context.Context, string, commandprogram.Streams) (toolcontract.ProducerResult, error)) (commandprogram.StartedJob, error) {
	if j == nil || j.Registry == nil || run == nil {
		return commandprogram.StartedJob{}, fmt.Errorf("program jobs require a session registry and body")
	}
	binding, ok := ctx.Value(sessionJobsKey{}).(programJobsBinding)
	if !ok || binding.owner != j || binding.origin.Tool == "" || binding.origin.ToolCallID == "" || binding.origin.RootSessionID == "" {
		return commandprogram.StartedJob{}, fmt.Errorf("program job requires its initiating call")
	}
	// Serialize registration against closing this retained session owner.
	j.mu.Lock()
	if j.closed.Load() {
		j.mu.Unlock()
		return commandprogram.StartedJob{}, ErrProgramStopped
	}
	jobCtx, setStop, release, err := j.Supervisor.Hold(ctx)
	if err != nil {
		j.mu.Unlock()
		return commandprogram.StartedJob{}, err
	}
	var handle string
	ready := make(chan struct{})
	done := make(chan struct{})
	tracker := &jobProcessTracker{ready: make(chan struct{})}
	var stages *programstages.Tracker
	handle, err = j.Registry.StartProgram(ctx, bgprocess.ProgramJobSpec{
		SessionID: j.SessionID, RootSessionID: binding.origin.RootSessionID, ProjectID: j.ProjectID,
		CommandLine: commandLine, OriginTool: binding.origin.Tool, ToolCallID: binding.origin.ToolCallID,
		OnSettlement: func(ctx context.Context, handle string, observation confine.Observation) {
			review := binding.origin.reviewPathRefusals
			reviewSettledPathRefusals(ctx, review, binding.origin.ToolContext, binding.origin.Tool, commandLine, handle, observation)
		},
		Run: func(stopCtx context.Context, stdout, stderr io.Writer) (bgprocess.ProgramJobResult, error) {
			defer close(done)
			defer release()
			<-ready
			ctx, cancel := context.WithCancelCause(jobCtx)
			defer cancel(nil)
			ctx = context.WithValue(ctx, jobProcessKey{}, tracker)
			ctx = programstages.WithTracker(ctx, stages)
			stopAfter := context.AfterFunc(stopCtx, func() { cancel(context.Cause(stopCtx)) })
			defer stopAfter()
			if stopCtx.Err() != nil {
				cancel(context.Cause(stopCtx))
			}
			stoppedBefore := ctx.Err() != nil
			result, err := run(ctx, handle, commandprogram.Streams{Input: commandprogram.NullInput(), Output: stdout, Error: stderr})
			if ctx.Err() != nil && (stoppedBefore || result.Terminal == "" || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
				status := j.signalStatus(handle)
				result = toolcontract.ProducerResult{Status: status, Terminal: toolcontract.ProducerInterrupted, StopCode: policycode.ToolOwnerInterrupted, EffectCertainty: reportedEffectCertainty(result.EffectCertainty)}
				if err == nil {
					err = ctx.Err()
				}
			}
			j.record(handle, result, err)
			settled := bgprocess.ProgramJobResult{ExitCode: result.Status, ActivityState: jobActivityState(result, err)}
			settled.ProgramStop.Unstarted = rest.unstarted()
			return settled, err
		},
	})
	if err != nil {
		j.mu.Unlock()
		release()
		close(ready)
		return commandprogram.StartedJob{}, commandStartError(err)
	}
	if j.started == nil {
		j.started = make(map[string]*shellJob)
	}
	job := &shellJob{handle: handle, number: 1}
	for _, current := range j.started {
		job.number = max(job.number, current.number+1)
	}
	if rest != nil {
		job.starts = rest.starts
	}
	j.started[handle] = job
	if own, ok := ctx.Value(programJobsKey{}).(*programJobs); ok {
		own.launches = append(own.launches, job)
	}
	beforeSetStop := j.beforeSetStop
	j.mu.Unlock()
	tracker.onRecord = func(process jobProcess) {
		j.mu.Lock()
		job.process = process
		j.mu.Unlock()
	}
	stages = programstages.Bound(func(stage bgprocess.ProgramStage) programstages.Settler {
		return j.Registry.AttachProgramStage(context.WithoutCancel(jobCtx), j.SessionID, handle, stage)
	})
	if beforeSetStop != nil {
		beforeSetStop(handle)
	}
	setStop(func(reason bgprocess.TerminationReason) {
		_, _ = j.Registry.Lifecycle.Stop(j.SessionID, handle, reason)
	})
	close(ready)
	select {
	case <-tracker.ready:
	case <-done:
	case <-ctx.Done():
		return commandprogram.StartedJob{Handle: handle, Accepted: true}, ctx.Err()
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	job.publicID = job.process.PID
	if job.publicID == 0 {
		// Native jobs need a numeric $! above the platform PID range.
		j.nextNativeID = max(j.nextNativeID, 1<<22) + 1
		job.publicID = j.nextNativeID
	}
	return commandprogram.StartedJob{ID: strconv.Itoa(job.publicID), Handle: handle, Accepted: true}, nil
}

// startedJobs are the records of every job this call started, for what its
// refusal can say was not started.
func (j *SessionJobs) startedJobs(ctx context.Context) []commandprogram.JobStarts {
	own, ok := ctx.Value(programJobsKey{}).(*programJobs)
	if j == nil || !ok {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]commandprogram.JobStarts, 0, len(own.launches))
	for _, job := range own.launches {
		out = append(out, commandprogram.JobStarts{Starts: job.starts, Joined: job.joined, Ended: job.outcome != nil})
	}
	return out
}

func (j *SessionJobs) signalStatus(handle string) int {
	j.mu.Lock()
	defer j.mu.Unlock()
	if job := j.started[handle]; job != nil && job.signal != 0 {
		return job.signal
	}
	return 130
}

func (j *SessionJobs) record(handle string, result toolcontract.ProducerResult, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.started[handle].outcome = &jobOutcome{result: result, err: err}
	for waiter := range j.waiters[handle] {
		waiter.unblock()
		delete(j.waiters[handle], waiter)
	}
	delete(j.waiters, handle)
}

// Resolve maps a job reference to its handle: %N (the Nth job this session
// started), %% or %+ (the latest), %- (the one before), a PID, or the handle of
// any job the session holds, one its program started with & or not. Nothing
// outside this session's jobs is addressable.
func (j *SessionJobs) Resolve(reference string) (string, error) {
	if handle, ok := j.resolveStarted(reference); ok {
		return handle, nil
	}
	if known, _ := j.Registry.State(j.SessionID, reference); known {
		return reference, nil
	}
	return "", j.unknownReference(reference)
}

// resolveStarted resolves the references only the & job table knows.
func (j *SessionJobs) resolveStarted(reference string) (string, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if strings.HasPrefix(reference, "%") {
		n, _ := strconv.Atoi(reference[1:])
		var latest, previous *shellJob
		for _, job := range j.started {
			if job.number == 0 {
				continue
			}
			if job.number == n {
				return job.handle, true
			}
			if latest == nil || job.number > latest.number {
				previous, latest = latest, job
			} else if previous == nil || job.number > previous.number {
				previous = job
			}
		}
		switch reference {
		case "%%", "%+", "%":
			if latest != nil {
				return latest.handle, true
			}
		case "%-":
			if previous != nil {
				return previous.handle, true
			}
		}
	} else if pid, err := strconv.Atoi(reference); err == nil && pid > 0 {
		var ended *shellJob
		for _, job := range j.started {
			if job.publicID != pid {
				continue
			}
			// Another process can have the number only after the job's end.
			if job.outcome == nil {
				return job.handle, true
			}
			ended = job
		}
		if ended != nil && (ended.process.PID == 0 || !hostprocess.ProcessExists(pid)) {
			return ended.handle, true
		}
	}
	return "", false
}

// ResolveChild is Resolve for a program that waits: the number of a job the
// program started names that job, whichever process has the number now.
func (j *SessionJobs) ResolveChild(ctx context.Context, reference string) (string, error) {
	if own, ok := ctx.Value(programJobsKey{}).(*programJobs); ok {
		j.mu.Lock()
		for _, job := range slices.Backward(own.launches) {
			if job.publicID != 0 && strconv.Itoa(job.publicID) == reference {
				j.mu.Unlock()
				return job.handle, nil
			}
		}
		j.mu.Unlock()
	}
	return j.Resolve(reference)
}

// unknownReference refuses a reference no job of this session answers to. A
// handle is named exactly, so its refusal says whether the session has any
// running job; %N and a PID refer to the & job table.
func (j *SessionJobs) unknownReference(reference string) error {
	if _, err := strconv.Atoi(reference); err == nil || strings.HasPrefix(reference, "%") {
		return unknownJob(reference)
	}
	return missingCommandHandleReject(j.Registry, j.SessionID, reference)
}

func launchedHere(ctx context.Context, handle string) *shellJob {
	if own, ok := ctx.Value(programJobsKey{}).(*programJobs); ok {
		for _, job := range own.launches {
			if job.handle == handle {
				return job
			}
		}
	}
	return nil
}

func (j *SessionJobs) startedHere(ctx context.Context, handle string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return launchedHere(ctx, handle) != nil
}

// UnjoinedFromCall is the bare wait set, in launch order.
func (j *SessionJobs) UnjoinedFromCall(ctx context.Context) []string {
	own, ok := ctx.Value(programJobsKey{}).(*programJobs)
	if j == nil || !ok {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []string
	for _, job := range own.launches {
		if !job.joined {
			out = append(out, job.handle)
		}
	}
	return out
}

// Wait returns the job's own settled outcome; waiting does not stop it.
func (j *SessionJobs) Wait(ctx context.Context, reference string, activity *commandprogram.ExecutionWait, statement string) (toolcontract.ProducerResult, error) {
	j.mu.Lock()
	job := launchedHere(ctx, reference)
	j.mu.Unlock()
	handle := reference
	if job == nil {
		var err error
		handle, err = j.Resolve(reference)
		if err != nil {
			return toolcontract.ProducerResult{}, err
		}
	}
	if own := j.Supervisor.continuedHandle(ctx); own != "" && handle == own {
		return toolcontract.ProducerResult{}, toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{"job": reference, "word": reference, "reason": "a program can't wait for itself"})
	}
	j.mu.Lock()
	var waiter *jobWaiter
	if job == nil {
		job = j.started[handle]
	}
	if (job == nil || job.outcome == nil) && activity != nil {
		unblock, err := activity.Block(ctx, commandprogram.WaitState{Statement: statement, Jobs: []string{handle}})
		if err != nil {
			j.mu.Unlock()
			return toolcontract.ProducerResult{}, err
		}
		waiter = &jobWaiter{unblock: unblock}
		if j.waiters == nil {
			j.waiters = map[string]map[*jobWaiter]bool{}
		}
		if j.waiters[handle] == nil {
			j.waiters[handle] = map[*jobWaiter]bool{}
		}
		j.waiters[handle][waiter] = true
	}
	j.mu.Unlock()
	if waiter != nil {
		defer func() {
			j.mu.Lock()
			defer j.mu.Unlock()
			if j.waiters[handle][waiter] {
				waiter.unblock()
				delete(j.waiters[handle], waiter)
				if len(j.waiters[handle]) == 0 {
					delete(j.waiters, handle)
				}
			}
		}()
	}
	exitCode, stopped, waitErr := j.Registry.Lifecycle.Wait(ctx, j.SessionID, handle)
	j.mu.Lock()
	var outcome *jobOutcome
	if job != nil {
		outcome = job.outcome
	}
	registrar := j.DerivedWatches
	j.mu.Unlock()
	if waitErr != nil && !(outcome != nil && errors.Is(waitErr, bgprocess.ErrProcessNotFound)) {
		return toolcontract.ProducerResult{}, j.jobLookupError(waitErr, handle)
	}
	if registrar != nil {
		var tc tools.ToolContext
		if binding, hasBinding := ctx.Value(sessionJobsKey{}).(programJobsBinding); hasBinding {
			tc = binding.origin.ToolContext
		}
		if tc.Identity.SessionID == "" {
			tc.Identity.SessionID = j.SessionID
		}
		if tc.Identity.ProjectID == "" {
			tc.Identity.ProjectID = j.ProjectID
		}
		if err := registrar.ReconcileShellJoin(context.WithoutCancel(ctx), tc, handle); err != nil {
			return toolcontract.ProducerResult{}, err
		}
	}
	j.Registry.Observe(j.SessionID, handle)
	if outcome == nil {
		return heldJobResult(exitCode, stopped), nil
	}
	j.mu.Lock()
	job.joined = true
	job.number = 0
	j.mu.Unlock()
	if outcome.result.Terminal == toolcontract.ProducerInterrupted && errors.Is(outcome.err, context.Canceled) {
		// A stopped job's own cancellation is its status, not the waiter's failure.
		return outcome.result, nil
	}
	return outcome.result, outcome.err
}

// heldJobResult is the outcome of a job the & table did not start, such as a
// call continued past its budget: its exit status as the registry settled it.
func heldJobResult(exitCode int, stopped bool) toolcontract.ProducerResult {
	result := toolcontract.ProducerResult{Status: exitCode, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: exitCode == 0, EffectCertainty: toolcontract.EffectNone}
	if stopped {
		result.Terminal, result.Complete, result.PublicationEligible = toolcontract.ProducerInterrupted, false, false
	}
	return result
}

// jobSignal maps the catalog's TERM/INT/KILL, by name or number, to the
// status a stopped job settles with and the signal's name.
func jobSignal(signal string) (status int, name string, ok bool) {
	switch signal {
	case "TERM", "15":
		return 143, "TERM", true
	case "INT", "2":
		return 130, "INT", true
	case "KILL", "9":
		return 137, "KILL", true
	}
	return 0, "", false
}

// refuseSignal refuses a signal that a job does not take.
func refuseSignal(command, form, signal string) error {
	return projectpaths.RefuseOperandEarly(command, form, signal, "TERM, INT or KILL")
}

// Signal accepts the catalog's TERM/INT/KILL. A job's signal requests the
// job's stop; a process descended from a job is signaled itself, by its
// kernel instance. Acknowledgement is not proof of exit.
func (j *SessionJobs) Signal(ctx context.Context, reference, signal string) error {
	status, name, ok := jobSignal(signal)
	if !ok {
		return refuseSignal("kill", "", signal)
	}
	handle, err := j.Resolve(reference)
	if err != nil {
		if pid, convErr := strconv.Atoi(reference); convErr == nil && pid > 0 && (pid == os.Getpid() || hostprocess.ProcessExists(pid)) {
			if err := j.signalDescendant(ctx, pid, name); !errors.Is(err, errDescendantGone) {
				return err
			}
			return unknownJob(reference)
		}
		return err
	}
	j.mu.Lock()
	if job := j.started[handle]; job != nil {
		job.signal = status
	}
	j.mu.Unlock()
	if _, err := j.Registry.Lifecycle.Stop(j.SessionID, handle, bgprocess.TerminationStoppedByAgent); err != nil {
		return j.jobLookupError(err, handle)
	}
	return nil
}

// errDescendantGone is a descendant that exited before its signal arrived.
var errDescendantGone = errors.New("the process exited before it was signaled")

// signalDescendant signals a process this session's launches started; any
// other process is not the session's to signal.
func (j *SessionJobs) signalDescendant(ctx context.Context, pid int, signal string) error {
	members, err := lineage.SessionMembers(j.SessionID)
	if err != nil {
		return err
	}
	reference := strconv.Itoa(pid)
	if _, ok := members[pid]; !ok || pid == os.Getpid() {
		return processNotOwned("kill", reference)
	}
	process, err := hostprocess.Observe(pid)
	if err == nil {
		err = hostprocess.New().Signal(ctx, j.SessionID, process, signal)
	}
	switch {
	case err == nil:
		return nil
	case !hostprocess.ProcessExists(pid):
		return errDescendantGone
	case errors.Is(err, hostprocess.ErrNotOwned), errors.Is(err, hostprocess.ErrStale):
		return processNotOwned("kill", reference)
	}
	return err
}

// List reports this session's live jobs, never host-global processes.
func (j *SessionJobs) List(context.Context) ([]jobStatus, error) {
	var out []jobStatus
	for _, job := range j.Registry.ActiveJobs(j.SessionID) {
		line := ""
		if len(job.Stages) > 0 {
			line = job.Stages[0].Command
		}
		status := jobStatus{Handle: job.Handle}
		j.mu.Lock()
		var process jobProcess
		if entry := j.started[job.Handle]; entry != nil {
			process = entry.process
			status.Number, status.PublicID = entry.number, entry.publicID
		}
		j.mu.Unlock()
		if process.CommandLine != "" {
			line = process.CommandLine
		}
		status.PID, status.Process = process.PID, process.Identity
		status.Name, status.CommandLine = process.Name, line
		out = append(out, status)
	}
	return out, nil
}

func (j *SessionJobs) jobLookupError(err error, handle string) error {
	if errors.Is(err, bgprocess.ErrProcessNotFound) {
		return j.unknownReference(handle)
	}
	return err
}

// unknownJob refuses a %N or PID that names no job of this session; kill,
// wait and jobs never address host processes.
func unknownJob(reference string) error {
	return toolrejection.RejectInvalidArguments(policycode.CommandJobUnknown, map[string]any{"job": reference, "word": reference})
}

func processNotOwned(command, target string) error {
	return toolrejection.RejectInvalidArguments(policycode.ProcessNotOwned, map[string]any{
		"command": command,
		"job":     target,
		"word":    target,
	})
}
