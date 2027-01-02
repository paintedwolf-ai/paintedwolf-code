package bgprocess

import (
	"context"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/pkg/api"
)

// Snapshot captures an await job's current result.
type Snapshot struct {
	TerminationReason TerminationReason
	HasExit           bool
	ExitCode          int
	// SettledProcesses counts live processes the host ended when the launch
	// settled after the command's own process exited.
	SettledProcesses osprocess.Ended
	// OutputLeftOpen is exec.PipelineResult.OutputLeftOpen.
	OutputLeftOpen bool
	// Failure is the run error the exit status does not carry.
	Failure *hostcmd.ExecFailure
	Stages  []hostcmd.StageResult
	// Tail is the last tailBytes of Output, rune-aligned.
	Tail string
	// Output is every retained byte of the screened rendering the tail was cut
	// from, so a caller can keep the whole body when the tail dropped some of it.
	Output string
	// OutputScreened is true when Output crossed the durable secret screen and
	// may therefore leave the process (be spilled, recorded, or shown).
	OutputScreened bool
	// OutputEvicted is true when the ring buffer had already dropped earlier
	// bytes, so Output is itself a suffix of what the process wrote.
	OutputEvicted bool
}

// Await blocks until exit, budget expiry, or cancellation.
func (r *ProcessLifecycle) Await(ctx context.Context, sessionID, handle string, budget time.Duration) (bool, error) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return false, err
	}
	var timerC <-chan time.Time
	if budget > 0 {
		t := time.NewTimer(budget)
		defer t.Stop()
		timerC = t.C
	}
	select {
	case <-proc.done:
		return true, nil
	case <-timerC:
		return false, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// Snapshot screens the full tail before applying its byte limit.
func (r *Registry) Snapshot(ctx context.Context, sessionID, handle string, tailBytes int) (Snapshot, error) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return Snapshot{}, err
	}
	r.jobs.mu.Lock()
	var terminationReason TerminationReason
	if proc.hasExit {
		terminationReason = proc.reason
	}
	snap := Snapshot{
		TerminationReason: terminationReason,
		HasExit:           proc.hasExit,
		ExitCode:          proc.exitCode,
		SettledProcesses:  proc.settledProcesses,
		OutputLeftOpen:    proc.outputLeftOpen,
		Failure:           proc.failure,
		Stages:            append([]hostcmd.StageResult(nil), proc.Stages...),
	}
	r.jobs.mu.Unlock()
	body, evicted, screening := r.Output.safeOutput(ctx, proc)
	snap.Output = screenedOrSuppressed(body, screening)
	snap.Tail = screenedOrSuppressed(CutTail(body, tailBytes), screening)
	snap.OutputScreened = screening == tailScreened
	snap.OutputEvicted = evicted
	return snap, nil
}

// CommandLine renders the recorded pipeline; the handle remains its control identity.
func (r *Registry) CommandLine(sessionID, handle string) (string, error) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return "", err
	}
	r.jobs.mu.Lock()
	stages := append([]hostcmd.StageResult(nil), proc.Stages...)
	r.jobs.mu.Unlock()
	return hostcmd.CommandLine(stages), nil
}

// RequireRunning reports nil when handle is a live process in sessionID.
func (r *Registry) RequireRunning(sessionID, handle string) error {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return err
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	if !proc.running {
		return ErrProcessNotRunning
	}
	return nil
}

// ProcessOwnership identifies the launches and direct PIDs belonging to one
// running background process handle.
type ProcessOwnership struct {
	Lineages []string
	PIDs     []int
}

// RunningOwnership reports the launch lineages and direct PIDs of a running
// process in sessionID.
func (r *Registry) RunningOwnership(sessionID, handle string) (ProcessOwnership, error) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return ProcessOwnership{}, err
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	if !proc.running {
		return ProcessOwnership{}, ErrProcessNotRunning
	}
	var out ProcessOwnership
	if proc.facts.Action != nil {
		if id := strings.TrimSpace(proc.facts.Action.LineageID()); id != "" {
			out.Lineages = append(out.Lineages, id)
		}
	}
	for _, id := range proc.program.lineages {
		if id = strings.TrimSpace(id); id != "" {
			out.Lineages = append(out.Lineages, id)
		}
	}
	for _, lease := range proc.program.live {
		if id := strings.TrimSpace(lease.LineageID()); id != "" {
			out.Lineages = append(out.Lineages, id)
		}
	}
	for _, pid := range r.jobs.pids[proc.Handle] {
		if pid > 0 {
			out.PIDs = append(out.PIDs, pid)
		}
	}
	if proc.pty != nil {
		if pid := proc.pty.Pid(); pid > 0 {
			out.PIDs = append(out.PIDs, pid)
		}
	}
	if len(out.Lineages) > 0 {
		slices.Sort(out.Lineages)
		out.Lineages = slices.Compact(out.Lineages)
	}
	if len(out.PIDs) > 0 {
		slices.Sort(out.PIDs)
		out.PIDs = slices.Compact(out.PIDs)
	}
	return out, nil
}

// State reports ownership and liveness without reading command output.
func (r *Registry) State(sessionID, handle string) (known, running bool) {
	if r == nil {
		return false, false
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	proc := r.jobs.sessions[strings.TrimSpace(sessionID)][strings.TrimSpace(handle)]
	if proc == nil {
		return false, false
	}
	return true, proc.running
}

// HasRunning includes awaited jobs as well as visible background jobs.
func (r *Registry) HasRunning(sessionID string) bool {
	return r.HasRunningHandles(sessionID, nil)
}

// HasRunningHandles checks selected handles, or all handles when none are given.
func (r *Registry) HasRunningHandles(sessionID string, handles []string) bool {
	if r == nil {
		return false
	}
	wanted := make(map[string]struct{}, len(handles))
	for _, handle := range handles {
		if handle = strings.TrimSpace(handle); handle != "" {
			wanted[handle] = struct{}{}
		}
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	for handle, proc := range r.jobs.ownedProcessesLocked(strings.TrimSpace(sessionID)) {
		if len(wanted) > 0 {
			if _, ok := wanted[handle]; !ok {
				continue
			}
		}
		if proc.running || proc.pendingDrainLocked() {
			return true
		}
	}
	return false
}

// DeliverableFinishedHandles returns ended handles whose completion delivers to the session.
func DeliverableFinishedHandles(r *Registry, sessionID string, handles []string) []string {
	if r == nil {
		return nil
	}
	wanted := make(map[string]struct{}, len(handles))
	for _, handle := range handles {
		if handle = strings.TrimSpace(handle); handle != "" {
			wanted[handle] = struct{}{}
		}
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	var out []string
	for handle, proc := range r.jobs.ownedProcessesLocked(strings.TrimSpace(sessionID)) {
		if len(wanted) > 0 {
			if _, ok := wanted[handle]; !ok {
				continue
			}
		}
		if !proc.running && !proc.discarded && proc.hasExit && proc.reason.DeliversToSession() {
			out = append(out, handle)
		}
	}
	return out
}

// RawOutput is unscreened retained output read from a byte offset.
type RawOutput struct {
	Handle string
	// From is the requested offset; Next is the offset just past the last
	// retained byte.
	From    int64
	Next    int64
	Chunks  []OutputChunk
	Running bool
	// AwaitingPerson reports a running job blocked on a person's decision.
	AwaitingPerson bool
	Liveness       api.JobLiveness
	Truncated      bool
	ExitCode       *int
}

// OutputSnapshot combines process output with its confinement.
type OutputSnapshot struct {
	ProgramStopCode   string
	Unstarted         UnstartedStatements
	Activity          *api.BackgroundProcessActivity
	TerminationReason TerminationReason
	Output            RawOutput
	Confinement       JobConfinement
	SettledProcesses  osprocess.Ended
	// Failure is the run error the exit status does not carry.
	Failure *hostcmd.ExecFailure
}

// ReadRawOutput returns buffered output for internal tool observation.
func (r *Output) ReadRawOutput(sessionID, handle string, cursor int64) (OutputSnapshot, error) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return OutputSnapshot{}, err
	}
	chunks, next, truncated := proc.buffer.ReadSince(cursor)
	r.jobs.mu.Lock()
	running, hasExit, exitCode, failure := proc.running, proc.hasExit, proc.exitCode, proc.failure
	liveness := proc.livenessLocked()
	var settledProcesses osprocess.Ended
	if hasExit {
		settledProcesses = proc.settledProcesses
	}
	confinement := proc.confinementLocked()
	awaiting := running && proc.personWaits > 0
	stopCode, unstarted := proc.programStopCode, proc.unstarted
	activity := proc.settledActivityLocked()
	var terminationReason TerminationReason
	if hasExit {
		terminationReason = proc.reason
	}
	r.jobs.mu.Unlock()
	out := RawOutput{
		Handle:         handle,
		From:           cursor,
		Next:           next,
		Chunks:         chunks,
		Running:        running,
		AwaitingPerson: awaiting,
		Liveness:       liveness,
		Truncated:      truncated,
	}
	if hasExit {
		out.ExitCode = &exitCode
	}
	return OutputSnapshot{Output: out, Confinement: confinement, SettledProcesses: settledProcesses, Failure: failure, TerminationReason: terminationReason, ProgramStopCode: stopCode, Unstarted: unstarted, Activity: activity}, nil
}

// ReadOutput returns the safe Den-facing projection of the whole retained window.
func (r *Output) ReadOutput(ctx context.Context, sessionID, handle string) (api.BackgroundProcessOutput, error) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return api.BackgroundProcessOutput{}, err
	}
	snapshot, err := r.ReadRawOutput(sessionID, handle, 0)
	if err != nil {
		return api.BackgroundProcessOutput{}, err
	}
	raw := snapshot.Output
	out := api.BackgroundProcessOutput{
		ProcessID:         raw.Handle,
		Running:           raw.Running,
		Liveness:          raw.Liveness,
		Truncated:         raw.Truncated,
		ExitCode:          raw.ExitCode,
		Activity:          snapshot.Activity,
		TerminationReason: api.BackgroundProcessTerminationReason(snapshot.TerminationReason),
	}
	proc.publishMu.Lock()
	projection := r.projectWindow(ctx, proc, 0)
	proc.publishMu.Unlock()
	if projection.Empty {
		out.Chunks = []api.BackgroundProcessChunk{}
		return out, nil
	}
	text := projection.Text
	if !projection.Screened {
		text = captureUnavailableText
	}
	out.Chunks = []api.BackgroundProcessChunk{{
		Offset: projection.Head, Stream: "combined", Text: text,
	}}
	return out, nil
}

func toAPIStages(stages []hostcmd.StageResult) []api.BackgroundProcessStage {
	if len(stages) == 0 {
		return nil
	}
	out := make([]api.BackgroundProcessStage, len(stages))
	for i, s := range stages {
		out[i] = api.BackgroundProcessStage{
			Command:   s.Command,
			ExitCode:  s.ExitCode,
			Skipped:   s.Skipped,
			Connector: s.Connector,
		}
	}
	return out
}

// List returns running and recent handles for a session.
func (r *Output) List(ctx context.Context, sessionID string) []api.BackgroundProcess {
	if r == nil {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	r.jobs.mu.Lock()
	procs := r.jobs.sessions[sessionID]
	if len(procs) == 0 {
		r.jobs.mu.Unlock()
		return nil
	}
	out := make([]api.BackgroundProcess, 0, len(procs))
	scopes := make([]captureprojection.Scope, 0, len(procs))
	for _, proc := range procs {
		if proc.silent {
			continue
		}
		item := api.BackgroundProcess{
			ProcessID: proc.Handle,
			Running:   proc.running,
			Liveness:  proc.livenessLocked(),
			Stages:    toAPIStages(proc.Stages),
		}
		if proc.hasExit {
			code := proc.exitCode
			item.ExitCode = &code
			item.Activity = proc.settledActivityLocked()
			item.TerminationReason = api.BackgroundProcessTerminationReason(proc.reason)
		}
		out = append(out, item)
		scopes = append(scopes, processCaptureScope(proc))
	}
	projector := r.projector
	r.jobs.mu.Unlock()
	for i := range out {
		for j := range out[i].Stages {
			if projector == nil {
				out[i].Stages[j].Command = "[Capture screening unavailable]"
				continue
			}
			projected, err := projector.Text(
				ctx, scopes[i], "capture.process.command", out[i].Stages[j].Command,
			)
			if err != nil {
				out[i].Stages[j].Command = "[Capture screening unavailable]"
				continue
			}
			out[i].Stages[j].Command = projected.Value
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ProcessID < out[j].ProcessID })
	return out
}

// HasPipelineHandles reports whether the session still holds a command-job handle.
func (r *Registry) HasPipelineHandles(sessionID string) bool {
	if r == nil {
		return false
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	for _, proc := range r.jobs.sessions[strings.TrimSpace(sessionID)] {
		if (proc.kind == processKindPipeline || proc.kind == processKindProgram) && !proc.silent {
			return true
		}
	}
	return false
}

// HasPTYHandles reports whether the session still holds a terminal handle.
func (r *Registry) HasPTYHandles(sessionID string) bool {
	if r == nil {
		return false
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	for _, proc := range r.jobs.sessions[strings.TrimSpace(sessionID)] {
		if proc.kind == processKindPTY && proc.pty != nil && !proc.silent {
			return true
		}
	}
	return false
}

// ActiveJobs returns host-authoritative state for every live command job in a session.
func (r *Registry) ActiveJobs(sessionID string) []JobSnapshot {
	if r == nil {
		return nil
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	var out []JobSnapshot
	for _, proc := range r.jobs.sessions[strings.TrimSpace(sessionID)] {
		if !proc.running || (proc.kind != processKindPipeline && proc.kind != processKindProgram) || proc.silent {
			continue
		}
		out = append(out, JobSnapshot{
			Handle: proc.Handle, Mode: proc.mode, OriginTool: proc.originTool,
			StartedAt: proc.startedAt, Timeout: proc.timeout,
			Stages: append([]hostcmd.StageResult(nil), proc.Stages...),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.Before(out[j].StartedAt) })
	return out
}

// LineageJob is the process metadata recorded for an action lineage.
type LineageJob struct {
	Handle        string
	SessionID     string
	RootSessionID string
	ProjectID     string
	Command       string
	Background    bool
	Running       bool
}

// LookupByLineage returns the command job whose action lease owns lineageID.
func (r *Registry) LookupByLineage(lineageID string) (LineageJob, bool) {
	if r == nil || r.jobs == nil {
		return LineageJob{}, false
	}
	lineageID = strings.TrimSpace(lineageID)
	if lineageID == "" {
		return LineageJob{}, false
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	for _, procs := range r.jobs.sessions {
		for _, proc := range procs {
			if proc == nil || proc.facts.Action == nil || proc.facts.Action.LineageID() != lineageID {
				continue
			}
			handle := ""
			if !proc.silent {
				handle = proc.Handle
			}
			stages := append([]hostcmd.StageResult(nil), proc.Stages...)
			return LineageJob{
				Handle:        handle,
				SessionID:     proc.SessionID,
				RootSessionID: proc.RootSessionID,
				ProjectID:     proc.ProjectID,
				Command:       hostcmd.CommandLine(stages),
				Background:    !proc.silent,
				Running:       proc.running,
			}, true
		}
	}
	return LineageJob{}, false
}

// RunsByLineage maps each launch of the session to the handle of the recorded
// run it belongs to. A program's stage belongs to the program. Terminals have
// no recorded run.
func (r *Registry) RunsByLineage(sessionID string) map[string]string {
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	out := map[string]string{}
	for _, proc := range r.jobs.sessions[sessionID] {
		if proc.facts.Action == nil || proc.run.Handle == "" {
			continue
		}
		if id := proc.facts.Action.LineageID(); id != "" {
			out[id] = proc.run.Handle
		}
	}
	for _, proc := range r.jobs.sessions[sessionID] {
		for _, id := range proc.program.lineages {
			out[id] = proc.run.Handle
		}
	}
	return out
}

// CountLivePTYs returns the number of running pty-backed handles in a session.
func (r *Registry) CountLivePTYs(sessionID string) int {
	return len(r.LivePTYs(sessionID))
}

// LivePTYs returns a session's running pty-backed handles, sorted.
func (r *Registry) LivePTYs(sessionID string) []string {
	if r == nil {
		return nil
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	var handles []string
	for _, proc := range r.jobs.ownedProcessesLocked(strings.TrimSpace(sessionID)) {
		if (proc.running || proc.pendingDrainLocked()) && proc.kind == processKindPTY {
			handles = append(handles, proc.Handle)
		}
	}
	sort.Strings(handles)
	return handles
}

// exitState reads the wait goroutine's exit fields under r.jobs.mu.
func (r *processTable) exitState(proc *Process) (running, hasExit bool, exitCode int, reason TerminationReason, liveness api.JobLiveness) {
	if r == nil || proc == nil {
		return false, false, 0, "", ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return proc.running, proc.hasExit, proc.exitCode, proc.reason, proc.livenessLocked()
}
