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

	mu        sync.Mutex
	closed    atomic.Bool
	results   map[string]jobOutcome
	waiters   map[string]map[*jobWaiter]bool
	signals   map[string]int
	processes map[string]jobProcess
	// order is the job table in start order. A job takes one more than the
	// highest number in the table and leaves it once waited, so numbers are
	// reused as a shell reuses them.
	order         []string
	numbers       map[string]int
	publicIDs     map[string]int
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

// programJobs holds one program's bare-wait and same-call join sets under SessionJobs.mu.
type programJobs struct {
	handles []string
	joined  map[string]bool
	starts  map[string]*commandprogram.StatementStarts
}
type programJobsKey struct{}

type jobOutcome struct {
	result toolcontract.ProducerResult
	err    error
}

// jobStatus is the registry's observation; a stop request is not an exit.
type jobProcess struct {
	Identity    hostprocess.Process
	PID         int
	Name        string
	CommandLine string
}

type jobStatus struct {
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

// BeginProgram prunes finished jobs from prior programs before a new program
// runs so %1 names the first active or newly started job.
func (j *SessionJobs) BeginProgram(ctx context.Context, origin ProgramJobOrigin) (context.Context, error) {
	if j == nil || j.Registry == nil {
		return ctx, nil
	}
	active := map[string]bool{}
	for _, job := range j.Registry.ActiveJobs(j.SessionID) {
		active[job.Handle] = true
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed.Load() {
		return ctx, ErrProgramStopped
	}
	// Completed raw handles remain waitable until the registry evicts them
	// under its bounded MaxRecent history policy. Only %N order is live-only.
	for handle := range j.results {
		if _, err := j.Registry.CommandLine(j.SessionID, handle); err != nil {
			delete(j.results, handle)
			delete(j.processes, handle)
			delete(j.publicIDs, handle)
		}
	}
	for handle := range j.signals {
		if _, err := j.Registry.CommandLine(j.SessionID, handle); err != nil {
			delete(j.signals, handle)
		}
	}
	kept := j.order[:0]
	for _, handle := range j.order {
		if active[handle] {
			kept = append(kept, handle)
		} else {
			delete(j.numbers, handle)
		}
	}
	j.order = kept
	ctx = context.WithValue(ctx, programJobsKey{}, &programJobs{starts: map[string]*commandprogram.StatementStarts{}})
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
	var stages *stageTracker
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
			ctx = withStageTracker(ctx, stages)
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
	if j.numbers == nil {
		j.numbers = map[string]int{}
	}
	number := 1
	for _, current := range j.order {
		number = max(number, j.numbers[current]+1)
	}
	j.numbers[handle] = number
	j.order = append(j.order, handle)
	if own, ok := ctx.Value(programJobsKey{}).(*programJobs); ok {
		own.handles = append(own.handles, handle)
		if rest != nil {
			own.starts[handle] = rest.starts
		}
	}
	beforeSetStop := j.beforeSetStop
	j.mu.Unlock()
	tracker.onRecord = func(process jobProcess) {
		j.recordProcess(handle, process)
	}
	stages = boundStageTracker(func(stage bgprocess.ProgramStage) stageSettler {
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
	return commandprogram.StartedJob{ID: strconv.Itoa(j.publicID(handle)), Handle: handle, Accepted: true}, nil
}

// publicID exposes the real process PID when one started. Native jobs use a
// session-unique positive integer above the platform process ID range.
func (j *SessionJobs) publicID(handle string) int {
	j.mu.Lock()
	defer j.mu.Unlock()
	if id := j.publicIDs[handle]; id > 0 {
		return id
	}
	if pid := j.processes[handle].PID; pid > 0 {
		if j.publicIDs == nil {
			j.publicIDs = map[string]int{}
		}
		j.publicIDs[handle] = pid
		return pid
	}
	if j.nextNativeID == 0 {
		j.nextNativeID = 1 << 22
	}
	j.nextNativeID++
	if j.publicIDs == nil {
		j.publicIDs = map[string]int{}
	}
	j.publicIDs[handle] = j.nextNativeID
	return j.nextNativeID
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
	out := make([]commandprogram.JobStarts, 0, len(own.handles))
	for _, handle := range own.handles {
		_, ended := j.results[handle]
		out = append(out, commandprogram.JobStarts{Starts: own.starts[handle], Joined: own.joined[handle], Ended: ended})
	}
	return out
}

func (j *SessionJobs) recordProcess(handle string, process jobProcess) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.processes == nil {
		j.processes = map[string]jobProcess{}
	}
	j.processes[handle] = process
}

func (j *SessionJobs) process(handle string) jobProcess {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.processes[handle]
}

func (j *SessionJobs) pid(handle string) int { return j.process(handle).PID }

func (j *SessionJobs) signalStatus(handle string) int {
	j.mu.Lock()
	defer j.mu.Unlock()
	if status := j.signals[handle]; status != 0 {
		return status
	}
	return 130
}

func (j *SessionJobs) record(handle string, result toolcontract.ProducerResult, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.results == nil {
		j.results = map[string]jobOutcome{}
	}
	j.results[handle] = jobOutcome{result: result, err: err}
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
	index := -1
	switch {
	case reference == "%%" || reference == "%+" || reference == "%":
		index = len(j.order) - 1
	case reference == "%-":
		index = len(j.order) - 2
	case strings.HasPrefix(reference, "%"):
		if n, err := strconv.Atoi(reference[1:]); err == nil && n > 0 {
			index = slices.IndexFunc(j.order, func(handle string) bool { return j.numbers[handle] == n })
		}
	default:
		if pid, err := strconv.Atoi(reference); err == nil && pid > 0 {
			for handle, id := range j.publicIDs {
				if id == pid {
					return handle, true
				}
			}
			for handle, process := range j.processes {
				if process.PID != pid {
					continue
				}
				if hostprocess.IsCurrent(process.Identity) || !hostprocess.ProcessExists(pid) {
					return handle, true
				}
			}
		}
		if slices.Contains(j.order, reference) {
			return reference, true
		}
		if _, ok := j.results[reference]; ok {
			return reference, true
		}
	}
	if index < 0 || index >= len(j.order) {
		return "", false
	}
	return j.order[index], true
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

// Unwaited returns the handles bare `wait` should wait on: jobs started by the
// current program if any, otherwise all active session jobs.
func (j *SessionJobs) Unwaited(ctx context.Context) ([]string, error) {
	j.mu.Lock()
	var programHandles []string
	if own, ok := ctx.Value(programJobsKey{}).(*programJobs); ok {
		programHandles = slices.Clone(own.handles)
	}
	j.mu.Unlock()
	if len(programHandles) > 0 {
		return programHandles, nil
	}
	statuses, err := j.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(statuses))
	for _, job := range statuses {
		out = append(out, job.Handle)
	}
	return out, nil
}

// startedHere reports whether the current program started the job.
func (j *SessionJobs) startedHere(ctx context.Context, handle string) bool {
	own, ok := ctx.Value(programJobsKey{}).(*programJobs)
	if !ok {
		return false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Contains(own.handles, handle)
}

// UnjoinedFromCall returns handles actually started by & during this call and not joined by wait in the same call.
func (j *SessionJobs) UnjoinedFromCall(ctx context.Context) []string {
	if j == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	own, ok := ctx.Value(programJobsKey{}).(*programJobs)
	if !ok || len(own.handles) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, h := range own.handles {
		if h == "" || seen[h] || own.joined[h] {
			continue
		}
		seen[h] = true
		out = append(out, h)
	}
	return out
}

// Number is a handle's %N job number in this session, or 0.
func (j *SessionJobs) Number(handle string) int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.numbers[handle]
}

// reap removes a waited job from the job table; its outcome stays for a
// later wait on its PID or handle.
func (j *SessionJobs) reap(handle string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.order = slices.DeleteFunc(j.order, func(current string) bool { return current == handle })
	delete(j.numbers, handle)
}

// Wait returns the job's own settled outcome; waiting does not stop it.
func (j *SessionJobs) Wait(ctx context.Context, reference string, activity *commandprogram.ExecutionWait, statement string) (toolcontract.ProducerResult, error) {
	handle, err := j.Resolve(reference)
	if err != nil {
		return toolcontract.ProducerResult{}, err
	}
	if own := j.Supervisor.continuedHandle(ctx); own != "" && handle == own {
		return toolcontract.ProducerResult{}, toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{"job": reference, "word": reference, "reason": "a program can't wait for itself"})
	}
	j.mu.Lock()
	var waiter *jobWaiter
	if _, complete := j.results[handle]; !complete && activity != nil {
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
	if waitErr == nil {
		j.Registry.Observe(j.SessionID, handle)
	}
	j.mu.Lock()
	outcome, ok := j.results[handle]
	if ok {
		if own, hasOwn := ctx.Value(programJobsKey{}).(*programJobs); hasOwn {
			if own.joined == nil {
				own.joined = map[string]bool{}
			}
			own.joined[handle] = true
		}
	}
	registrar := j.DerivedWatches
	j.mu.Unlock()
	// The registry keeps few finished jobs; this table keeps every outcome.
	if waitErr != nil && !(ok && errors.Is(waitErr, bgprocess.ErrProcessNotFound)) {
		return toolcontract.ProducerResult{}, j.jobLookupError(waitErr, handle)
	}
	if !ok {
		return heldJobResult(exitCode, stopped), nil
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
		_ = registrar.ReconcileShellJoin(context.WithoutCancel(ctx), tc, handle)
	}
	j.reap(handle)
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
	if j.signals == nil {
		j.signals = map[string]int{}
	}
	j.signals[handle] = status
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
		// A foreground program past its budget is a live handle but no job: it never joins
		// this table, so a bare wait must not reach it, its own included.
		j.mu.Lock()
		started := slices.Contains(j.order, job.Handle)
		j.mu.Unlock()
		if !started {
			continue
		}
		line := ""
		if len(job.Stages) > 0 {
			line = job.Stages[0].Command
		}
		process := j.process(job.Handle)
		if process.CommandLine != "" {
			line = process.CommandLine
		}
		out = append(out, jobStatus{Handle: job.Handle, PID: process.PID,
			Process: process.Identity, Name: process.Name, CommandLine: line})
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
	return toolrejection.RejectInvalidArguments(policycode.CommandJobUnknown, map[string]any{"job": reference, "word": reference, "reason": "not a job of this session; use jobs to list this session's background jobs, then pass %N, %% or $!"})
}

func processNotOwned(command, target string) error {
	return toolrejection.RejectInvalidArguments(policycode.ProcessNotOwned, map[string]any{
		"command": command,
		"job":     target,
		"word":    target,
		"reason":  "process is not owned by this session; signal only jobs and processes this session started",
	})
}
