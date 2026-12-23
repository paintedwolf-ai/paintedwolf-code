package bgprocess

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/pkg/api"
)

// Default PTY read settle values balance idle quiescence and per-call timeout.
const (
	DefaultPTYIdle        = 200 * time.Millisecond
	DefaultPTYReadTimeout = 5 * time.Second
	ptyReadPoll           = 20 * time.Millisecond
)

// ErrNotPTY reports a process without a terminal.
var ErrNotPTY = errors.New("process is not a pty")

// PTYReadOpts bounds an incremental terminal_read.
type PTYReadOpts struct {
	Idle          time.Duration
	Timeout       time.Duration
	MaxBytes      int
	WaitForOutput bool // wait for first main byte (or exit) before idle settle
}

// PTYReadResult is incremental main output since the last read cursor.
type PTYReadResult struct {
	Text                   string
	BytesReturned          int
	Truncated              bool
	PageContinuation       bool
	EvictedBytes           int64
	StartCursor            int64
	NextCursor             int64
	AvailableThroughCursor int64
	Running                bool
	Liveness               api.JobLiveness
	ExitCode               *int
	Boundary               confine.Boundary
	Report                 confine.Report
	Network                []confine.EgressHost
	Refusals               confine.SandboxRefusals
}

// MaxPTYChildReceipts bounds retained child receipts per native PTY handle.
const MaxPTYChildReceipts = 32

// PTYChildReceipt records structured outcome provenance for one child command
// execution or refusal spawned inside a native terminal session. Raw expanded
// commands and arbitrary error prose are omitted to prevent secret leakage.
type PTYChildReceipt struct {
	Kind        string `json:"kind"`
	ExitCode    int    `json:"exit_code"`
	StdoutBytes int    `json:"stdout_bytes"`
	StderrBytes int    `json:"stderr_bytes,omitempty"`
	DurationMS  int64  `json:"duration_ms,omitempty"`
	Refused     bool   `json:"refused,omitempty"`
	RefusalCode string `json:"refusal_code,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// PTYCloseResult reports termination without observing output.
type PTYCloseResult struct {
	Running  bool
	Liveness api.JobLiveness
	ExitCode *int
	Boundary confine.Boundary
	Report   confine.Report
	Network  []confine.EgressHost
	Refusals confine.SandboxRefusals
}

// StartPTY registers a terminal and its spawn facts.
func (r *Terminal) StartPTY(
	ctx context.Context,
	sessionID, rootSessionID, projectID string,
	req hostcmd.Request,
	runner *hostcmd.Runner,
	winsize lycexec.WinSize,
	facts confine.SpawnFacts,
) (string, error) {
	return r.startPTY(ctx, sessionID, rootSessionID, projectID, req, runner, winsize, facts, false, nil)
}

// StartNativePTY registers an in-process native PTY (such as native fzf) on the
// exact same terminal lifecycle, ring buffer, VT screen, and admission path as
// subprocess PTYs without spawning an external binary.
func (r *Terminal) StartNativePTY(
	ctx context.Context,
	sessionID, rootSessionID, projectID string,
	req hostcmd.Request,
	runner *hostcmd.Runner,
	winsize lycexec.WinSize,
	facts confine.SpawnFacts,
	starter func(ctx context.Context, size lycexec.WinSize) (lycexec.PTY, error),
) (string, error) {
	if starter == nil {
		return "", fmt.Errorf("native pty starter is required")
	}
	return r.startPTY(ctx, sessionID, rootSessionID, projectID, req, runner, winsize, facts, false, starter)
}

func (r *Terminal) startPTY(
	ctx context.Context,
	sessionID, rootSessionID, projectID string,
	req hostcmd.Request,
	runner *hostcmd.Runner,
	winsize lycexec.WinSize,
	facts confine.SpawnFacts,
	silent bool,
	nativeStarter func(ctx context.Context, size lycexec.WinSize) (lycexec.PTY, error),
) (string, error) {
	if r == nil {
		return "", fmt.Errorf("background registry not configured")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return "", fmt.Errorf("session id required")
	}
	if runner == nil {
		return "", fmt.Errorf("host command runner not configured")
	}
	if len(req.Stages) != 1 {
		return "", fmt.Errorf("pty requires exactly one command stage")
	}
	if err := runner.ValidateStages(ctx, req.Stages); err != nil {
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

	handle := uuid.NewString()
	detached := context.WithoutCancel(ctx)
	runCtx, cancel := context.WithCancel(detached)

	size := winsize
	if size.Cols == 0 {
		size.Cols = lycexec.DefaultPTYCols
	}
	if size.Rows == 0 {
		size.Rows = lycexec.DefaultPTYRows
	}

	mode := JobModeBackground
	if silent {
		mode = JobModeAwaited
	}
	proc := &Process{
		Handle:        handle,
		SessionID:     sessionID,
		ProjectID:     strings.TrimSpace(projectID),
		RootSessionID: strings.TrimSpace(rootSessionID),
		kind:          processKindPTY,
		mode:          mode,
		running:       true,
		silent:        silent,
		processRuntimeState: processRuntimeState{
			startedAt: time.Now().UTC(),
			done:      make(chan struct{}),
			cancel:    cancel,
		},
		processIOState: processIOState{
			buffer:        NewRingBuffer(r.ringBufferBytes),
			ptyOutputDone: make(chan struct{}),
			eventCtx:      detached,
			screen:        newPTYScreen(int(size.Cols), int(size.Rows)),
		},
		processConfinementState: processConfinementState{
			boundary: confine.BoundaryOf(req.Launch.Confinement),
			facts:    facts,
		},
	}
	if proc.RootSessionID == "" {
		proc.RootSessionID = sessionID
	}
	proc.Stages = hostcmd.StagePlaceholders(req.Stages)

	r.jobs.mu.Lock()
	if r.jobs.closed || r.jobs.drains[sessionID] != nil {
		r.jobs.mu.Unlock()
		cancel()
		proc.screen.Close()
		return "", ErrRegistryClosed
	}
	if _, admitted := r.jobs.checkAdmissionLocked(proc.ProjectID, sessionID, proc.RootSessionID, projectDir); !admitted {
		r.jobs.mu.Unlock()
		cancel()
		proc.screen.Close()
		return "", ErrTeardownInProgress
	}
	r.jobs.pruneCompletedLocked(sessionID)
	if silent && r.jobs.countRunningAwaitedLocked(sessionID) >= r.jobs.maxAwaited {
		err := r.jobs.awaitedCapacityErrorLocked(sessionID)
		r.jobs.mu.Unlock()
		cancel()
		proc.screen.Close()
		return "", err
	}
	if !silent && r.jobs.countRunningBackgroundLocked(sessionID) >= r.jobs.maxBackground {
		err := r.jobs.backgroundCapacityErrorLocked(sessionID)
		r.jobs.mu.Unlock()
		cancel()
		proc.screen.Close()
		return "", err
	}
	if r.jobs.sessions[sessionID] == nil {
		r.jobs.sessions[sessionID] = make(map[string]*Process)
	}
	r.jobs.sessions[sessionID][handle] = proc
	r.jobs.workDirs[handle] = projectDir
	r.jobs.mu.Unlock()

	session, err := r.launchPTY(ctx, runCtx, req, size, projectDir, nativeStarter)
	if err != nil {
		cancel()
		return "", r.jobs.failStart(proc, err)
	}
	r.jobs.mu.Lock()
	proc.pty = session
	stopped := r.jobs.revalidateStartedProcessLocked(proc, projectDir)
	startEvent, publish := r.jobs.indexProjectProcessLocked(proc)
	r.jobs.mu.Unlock()
	if stopped {
		r.Output.closePTY(context.WithoutCancel(ctx), proc, session)
	}
	if publish && r.Output.publishProject != nil {
		r.Output.publishProject(context.WithoutCancel(ctx), startEvent)
	}
	if !silent && !stopped {
		r.sweeper.onJobStarted() //nolint:contextcheck // The sweeper loop outlives this call and holds its own context.
	}
	// Forward terminal replies so interactive commands do not stall.
	if proc.screen != nil {
		pty := session
		proc.screen.setOnReply(func(b []byte) {
			_, _ = pty.Write(b)
		})
	}

	go r.pumpPTY(detached, proc)
	go r.waitPTY(detached, proc)
	return handle, nil
}

// launchPTY admits the start and opens the terminal: in process for a native
// starter, otherwise as the request's single subprocess stage.
func (r *Terminal) launchPTY(
	ctx, runCtx context.Context,
	req hostcmd.Request,
	size lycexec.WinSize,
	projectDir string,
	nativeStarter func(ctx context.Context, size lycexec.WinSize) (lycexec.PTY, error),
) (lycexec.PTY, error) {
	if nativeStarter != nil {
		if check := req.Launch.CurrentAuthority; check != nil {
			if err := check(ctx); err != nil {
				return nil, err
			}
		}
		if req.BeforeStart != nil {
			if _, err := req.BeforeStart(ctx); err != nil {
				return nil, err
			}
		}
		return nativeStarter(runCtx, size)
	}
	if _, err := prepareJobStart(ctx, runCtx, req); err != nil {
		return nil, err
	}
	stage := req.Stages[0]
	return lycexec.StartPTY(runCtx, stage.Name, stage.Args, lycexec.PTYOpts{
		Dir:            projectDir,
		NoTimeout:      true,
		InlineEnv:      lycexec.MergeInlineEnv(req.InlineEnv, stage.Env),
		PathExtra:      req.PathExtra,
		ServiceEnv:     req.ServiceEnv,
		Launch:         req.Launch,
		WinSize:        size,
		MaxOutputBytes: r.ringBufferBytes,
	})
}

// ResizePTY resizes a live terminal and its VT screen emulator.
func (r *Terminal) ResizePTY(sessionID, handle string, size lycexec.WinSize) error {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return err
	}
	r.jobs.mu.Lock()
	running := proc.running
	pty := proc.pty
	screen := proc.screen
	kind := proc.kind
	r.jobs.mu.Unlock()
	if kind != processKindPTY || pty == nil {
		return fmt.Errorf("%w: handle %s", ErrNotPTY, handle)
	}
	if !running {
		return ErrProcessNotRunning
	}
	if size.Cols == 0 {
		size.Cols = lycexec.DefaultPTYCols
	}
	if size.Rows == 0 {
		size.Rows = lycexec.DefaultPTYRows
	}
	if screen != nil {
		screen.Resize(int(size.Cols), int(size.Rows))
	}
	return pty.Resize(size)
}

// PTYReport returns the terminal's spawn report.
func (r *Terminal) PTYReport(sessionID, handle string) (confine.Report, error) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return confine.Report{}, err
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	if proc.kind != processKindPTY {
		return confine.Report{}, fmt.Errorf("%w: handle %s", ErrNotPTY, handle)
	}
	return proc.facts.Report, nil
}

// RecordPTYChildReceipt appends a structured child receipt into the handle's
// bounded ring buffer (capped at MaxPTYChildReceipts).
func (r *Terminal) RecordPTYChildReceipt(sessionID, handle string, rec PTYChildReceipt) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return
	}
	r.jobs.mu.Lock()
	if proc.kind == processKindPTY {
		proc.ptyChildReceiptsTotal++
		if len(proc.ptyChildReceipts) >= MaxPTYChildReceipts {
			copy(proc.ptyChildReceipts, proc.ptyChildReceipts[1:])
			proc.ptyChildReceipts[len(proc.ptyChildReceipts)-1] = rec
			proc.ptyChildReceiptsTruncated = true
		} else {
			proc.ptyChildReceipts = append(proc.ptyChildReceipts, rec)
		}
	}
	r.jobs.mu.Unlock()
}

// DrainPTYChildReceipts returns only child receipts recorded since the last
// read cursor, advancing the cursor so repeated terminal_read calls do not
// re-emit prior history. It also returns total count and truncation state.
func (r *Terminal) DrainPTYChildReceipts(sessionID, handle string) ([]PTYChildReceipt, int, bool) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return nil, 0, false
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	if proc.kind != processKindPTY || proc.ptyChildReceiptsTotal == 0 {
		return nil, 0, false
	}
	total := proc.ptyChildReceiptsTotal
	windowStart := total - len(proc.ptyChildReceipts)
	unreadStart := proc.ptyChildReceiptsCursor
	evictedUnread := unreadStart < windowStart
	if unreadStart < windowStart {
		unreadStart = windowStart
	}
	var out []PTYChildReceipt
	if unreadStart < total {
		offset := unreadStart - windowStart
		out = make([]PTYChildReceipt, len(proc.ptyChildReceipts)-offset)
		copy(out, proc.ptyChildReceipts[offset:])
	}
	proc.ptyChildReceiptsCursor = total
	return out, total, proc.ptyChildReceiptsTruncated || evictedUnread
}

// PTYChildReceipts returns a non-advancing snapshot of retained child receipts,
// total count, and truncation state.
func (r *Terminal) PTYChildReceipts(sessionID, handle string) ([]PTYChildReceipt, int, bool) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return nil, 0, false
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	if proc.kind != processKindPTY || proc.ptyChildReceiptsTotal == 0 {
		return nil, 0, false
	}
	out := make([]PTYChildReceipt, len(proc.ptyChildReceipts))
	copy(out, proc.ptyChildReceipts)
	return out, proc.ptyChildReceiptsTotal, proc.ptyChildReceiptsTruncated
}

// LookupPTY accepts registered terminal handles, including exited processes.
func (r *Terminal) LookupPTY(sessionID, handle string) error {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return err
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	if proc.kind != processKindPTY || proc.pty == nil {
		return fmt.Errorf("%w: handle %s", ErrNotPTY, handle)
	}
	return nil
}
