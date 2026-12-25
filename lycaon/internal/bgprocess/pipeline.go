package bgprocess

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
)

// StartPipeline admits and launches one command job.
func (r *Registry) StartPipeline(ctx context.Context, spec PipelineSpec) (string, error) {
	if r == nil {
		return "", fmt.Errorf("background registry not configured")
	}
	sessionID := strings.TrimSpace(spec.SessionID)
	if sessionID == "" {
		return "", fmt.Errorf("session id required")
	}
	if spec.Runner == nil {
		return "", fmt.Errorf("host command runner not configured")
	}
	if spec.Mode != JobModeAwaited && spec.Mode != JobModeBackground {
		return "", fmt.Errorf("command job mode must be %q or %q", JobModeAwaited, JobModeBackground)
	}
	req := spec.Request
	if err := spec.Runner.ValidateStages(ctx, req.Stages); err != nil {
		return "", err
	}
	if strings.TrimSpace(req.ProjectDir) == "" {
		return "", fmt.Errorf("project dir is required")
	}
	projectDir, err := filepath.Abs(req.ProjectDir)
	if err != nil {
		return "", err
	}
	req.ProjectDir = projectDir
	spec.Request = req

	runKey := hostcmd.ExecutionKey(req)
	handle := uuid.NewString()
	// Detached jobs keep context values without request cancellation.
	baseCtx := context.WithoutCancel(ctx)
	var runCtx context.Context
	var cancel context.CancelFunc
	if spec.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(baseCtx, spec.Timeout)
	} else {
		runCtx, cancel = context.WithCancel(baseCtx)
	}

	proc := &Process{
		Handle:        handle,
		SessionID:     sessionID,
		ProjectID:     strings.TrimSpace(spec.ProjectID),
		RootSessionID: strings.TrimSpace(spec.RootSessionID),
		mode:          spec.Mode,
		running:       true,
		silent:        spec.Mode == JobModeAwaited,
		processRuntimeState: processRuntimeState{
			startedAt: time.Now().UTC(),
			timeout:   spec.Timeout,
			done:      make(chan struct{}),
			cancel:    cancel,
		},
		processIOState: processIOState{
			buffer:     NewRingBuffer(r.ringBufferBytes),
			originTool: strings.TrimSpace(spec.OriginTool),
			toolCallID: strings.TrimSpace(spec.ToolCallID),
		},
		processConfinementState: processConfinementState{
			isCheck:       spec.IsCheck,
			cwd:           spec.Cwd,
			runID:         strings.TrimSpace(spec.RunID),
			userIntentID:  strings.TrimSpace(spec.UserIntentID),
			workflowRunID: strings.TrimSpace(spec.WorkflowRunID),
			runKey:        runKey,
			boundary:      confine.BoundaryOf(req.Launch.Confinement),
			facts:         spec.Facts,
		},
	}
	if proc.RootSessionID == "" {
		proc.RootSessionID = sessionID
	}
	proc.Stages = hostcmd.StagePlaceholders(req.Stages)

	workDir := projectDir
	if c := strings.TrimSpace(spec.Cwd); filepath.IsAbs(c) {
		workDir = filepath.Clean(c)
	}

	r.jobs.mu.Lock()
	if r.jobs.closed || r.jobs.drains[sessionID] != nil {
		r.jobs.mu.Unlock()
		cancel()
		return "", ErrRegistryClosed
	}
	if _, ok := r.jobs.checkAdmissionLocked(proc.ProjectID, sessionID, proc.RootSessionID, workDir); !ok {
		r.jobs.mu.Unlock()
		cancel()
		return "", ErrTeardownInProgress
	}
	r.jobs.pruneCompletedLocked(sessionID) //nolint:contextcheck // eviction notices run under table lifetime
	duplicates, awaited := r.jobs.runningConflictsLocked(sessionID, runKey)
	if len(duplicates) > 0 {
		r.jobs.mu.Unlock()
		cancel()
		return "", &StartConflict{Kind: ErrDuplicateRunning, Handles: duplicates}
	}
	if spec.Mode == JobModeAwaited && !spec.AllowConcurrent && len(awaited) > 0 {
		r.jobs.mu.Unlock()
		cancel()
		return "", &StartConflict{Kind: ErrCommandInFlight, Handles: awaited}
	}
	// Awaited jobs begin invisible so a quick command does not flash a process card.
	if proc.silent {
		if r.jobs.countRunningAwaitedLocked(sessionID) >= r.jobs.maxAwaited {
			err := r.jobs.awaitedCapacityErrorLocked(sessionID)
			r.jobs.mu.Unlock()
			cancel()
			return "", err
		}
	} else if r.jobs.countRunningBackgroundLocked(sessionID) >= r.jobs.maxBackground {
		err := r.jobs.backgroundCapacityErrorLocked(sessionID)
		r.jobs.mu.Unlock()
		cancel()
		return "", err
	}
	if r.jobs.sessions[sessionID] == nil {
		r.jobs.sessions[sessionID] = make(map[string]*Process)
	}
	r.jobs.sessions[sessionID][handle] = proc
	r.jobs.workDirs[handle] = workDir
	r.jobs.mu.Unlock()

	return r.launchAdmittedPipeline(ctx, runCtx, proc, spec, workDir)
}

func (r *Registry) launchAdmittedPipeline(ctx, runCtx context.Context, proc *Process, spec PipelineSpec, workDir string) (string, error) {
	req := spec.Request
	source, err := prepareJobStart(ctx, runCtx, req)
	if err != nil {
		proc.cancel()
		return "", r.jobs.failStart(proc, err)
	}
	stdout := streamWriter{proc: proc, stream: "stdout", publish: r.Output.publishStream}
	stderr := streamWriter{proc: proc, stream: "stderr", publish: r.Output.publishStream}

	async, err := exec.StartPipelineAsync(runCtx, req.Stages, exec.ExecOpts{
		Launch:         req.Launch,
		Dir:            req.ProjectDir,
		Timeout:        spec.Timeout,
		NoTimeout:      spec.Timeout <= 0,
		MaxOutputBytes: r.ringBufferBytes,
		InlineEnv:      req.InlineEnv,
		PathExtra:      req.PathExtra,
		ServiceEnv:     req.ServiceEnv,
		Stdin:          req.Stdin,
		Redirect:       req.Redirect,
		Started: func(pid int) {
			r.jobs.recordStagePID(proc.Handle, pid)
		},
	}, stdout, stderr)
	if err != nil {
		proc.cancel()
		return "", r.jobs.failStart(proc, err)
	}
	r.jobs.mu.Lock()
	proc.async = async
	proc.sourceRevision, proc.sourceRootDigest = source.Revision, source.RootDigest
	stopped := r.jobs.revalidateStartedProcessLocked(proc, workDir)
	startEv, emitStart := r.jobs.indexProjectProcessLocked(proc)
	publishProject := r.Output.publishProject
	r.jobs.mu.Unlock()
	if stopped {
		async.Kill()
	}
	if emitStart && publishProject != nil {
		publishProject(context.WithoutCancel(ctx), startEv)
	}
	if !proc.silent && !stopped {
		r.sweeper.onJobStarted() //nolint:contextcheck // The sweeper loop outlives this call and holds its own context.
	}

	r.Output.watchRefusals(context.WithoutCancel(ctx), proc)
	go r.waitProcess(context.WithoutCancel(ctx), proc, req.Stages)
	return proc.Handle, nil
}

type streamWriter struct {
	proc    *Process
	stream  string
	publish func(context.Context, *Process, string, int64)
}

func (w streamWriter) Write(p []byte) (int, error) {
	cursor := w.proc.buffer.Append(w.stream, p)
	if w.publish != nil && len(p) > 0 {
		w.publish(context.Background(), w.proc, w.stream, cursor)
	}
	return len(p), nil
}

func (w streamWriter) WriteHost(p []byte) (int, error) {
	cursor := w.proc.buffer.AppendWithOrigin(w.stream, p, true)
	if w.publish != nil && len(p) > 0 {
		w.publish(context.Background(), w.proc, w.stream, cursor)
	}
	return len(p), nil
}

func (r *Registry) waitProcess(ctx context.Context, proc *Process, stages []exec.Stage) {
	if proc == nil || proc.async == nil {
		return
	}
	res, runErr := proc.async.Wait()
	failure := hostcmd.ExecFailureOf(runErr)
	exitCode := -1
	settledProcesses := 0
	finalStages := hostcmd.StagePlaceholders(stages)
	if res != nil {
		exitCode = res.ExitCode
		settledProcesses = res.SettledProcesses
		finalStages = hostcmd.StageResultsFromRun(res.Stages)
	}

	// Publish exit fields atomically for readers.
	finishedAt := time.Now().UTC()
	r.jobs.mu.Lock()
	proc.Stages = finalStages
	proc.running = false
	proc.hasExit = true
	proc.exitCode = exitCode
	proc.settledProcesses = settledProcesses
	proc.failure = failure
	proc.finishedAt = finishedAt
	if res != nil && res.TimedOut {
		proc.reason = TerminationTimedOut
	} else if !proc.stopped || proc.reason == "" {
		proc.reason = TerminationExited
	}
	r.jobs.pruneCompletedLocked(proc.SessionID) //nolint:contextcheck // eviction notices run under table lifetime
	delete(r.jobs.ports, proc.Handle)
	delete(r.jobs.pids, proc.Handle)
	r.jobs.pruneProjectCompletedLocked(proc.ProjectID)
	r.jobs.mu.Unlock()
	r.Output.publishTerminal(ctx, proc)
	r.sweeper.onJobEnded()
	close(proc.done)
}

var _ io.Writer = streamWriter{}
