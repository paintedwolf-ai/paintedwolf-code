//go:build darwin || linux

// Package databasejourney owns the smoke probe's process lifetime.
package databasejourney

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/osprocess"
)

// Run cancels the script and its sidecar together. The outer guard covers
// deadlock in a build or transport even when the runner disables -timeout.
func Run(t *testing.T, probe string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()
	module := configlayout.FindModuleRoot()
	path := filepath.Join(module, "test", "smoke", "testdata", "database", probe)
	out, err := runScript(ctx, filepath.Dir(module), path, args...)
	if err != nil {
		t.Fatalf("database journey: %v\n%s", err, out)
	}
	t.Log(out)
}

const (
	codeRunnerCanceled    = "runner_canceled"
	codeEmptyArgv         = "empty_argv"
	codeOpenLogFailed     = "open_log_failed"
	codeStartFailed       = "start_failed"
	codeIncarnationFailed = "incarnation_failed"
	codeUnknownSidecar    = "unknown_sidecar"
	codeUnknownOp         = "unknown_op"
	codeDecodeFailed      = "decode_failed"
	codeObserveFailed     = "observe_failed"
	codeCleanupFailed     = "cleanup_failed"

	defaultReapTimeout = 10 * time.Second
)

type sidecarRequest struct {
	Op        string            `json:"op"`
	ID        int               `json:"id,omitempty"`
	Argv      []string          `json:"argv,omitempty"`
	Cwd       string            `json:"cwd,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	LogPath   string            `json:"log_path,omitempty"`
	Signal    string            `json:"signal,omitempty"`
	TimeoutMS int               `json:"timeout_ms,omitempty"`
}

type sidecarResponse struct {
	OK     bool   `json:"ok"`
	Code   string `json:"code,omitempty"`
	ID     int    `json:"id,omitempty"`
	PID    int    `json:"pid,omitempty"`
	Exited bool   `json:"exited,omitempty"`
	// ExitCode is present whenever Exited is set, so a clean exit reads as 0.
	ExitCode *int   `json:"exit_code,omitempty"`
	TimedOut bool   `json:"timed_out,omitempty"`
	Error    string `json:"error,omitempty"`
}

type managedSidecar struct {
	id            int
	cmd           *exec.Cmd
	leaderExited  chan struct{}
	observeFailed chan struct{}
	observeErr    atomic.Pointer[error]

	reapMu      sync.Mutex
	reapStarted bool
	reapDone    chan struct{}
	exitCode    int
	reapErr     error
}

// signalOwnedGroupIgnoreDone delivers sig to the process group led by proc
// while cmd is an unreaped direct child started with Setpgid: true. POSIX
// guarantees the PID and PGID cannot be reused until Wait reaps the leader, so
// this reaches surviving descendants even after leader exit or when external
// incarnation observation fails.
func signalOwnedGroupIgnoreDone(proc *os.Process, sig syscall.Signal) error {
	if proc == nil || proc.Pid <= 0 {
		return nil
	}
	err := syscall.Kill(-proc.Pid, sig) //nolint:forbidigo // Direct unreaped Setpgid child; POSIX forbids PID/PGID reuse before Wait.
	if err == nil || errors.Is(err, syscall.ESRCH) || errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	if errors.Is(err, syscall.EPERM) && groupHasNoLiveMembers(proc.Pid) {
		return nil
	}
	return err
}

// waitCmdProcess reports death by a signal as its negative number, as Python's
// subprocess does.
func waitCmdProcess(cmd *exec.Cmd) (int, error) {
	waitErr := cmd.Wait()
	exitCode := -1
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
		if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			exitCode = -int(status.Signal())
		}
	}
	return exitCode, ignoreExitError(waitErr)
}

func (sc *managedSidecar) awaitReap(done <-chan struct{}, timeout time.Duration) (int, error) {
	select {
	case <-done:
		return sc.exitCode, sc.reapErr
	default:
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return sc.exitCode, sc.reapErr
	case <-timer.C:
		return -1, fmt.Errorf("timed out waiting to reap pid %d", sc.cmd.Process.Pid)
	}
}

// killGroupAndReap signals the owned process group once, then publishes a
// single wait state before releasing reapMu. Subsequent callers never signal
// the PID/PGID again and never start a second Wait; they share the single
// waiter's eventual result.
func (sc *managedSidecar) killGroupAndReap(
	signalFn func(*os.Process, syscall.Signal) error,
	waitFn func(*exec.Cmd) (int, error),
	waitTimeout time.Duration,
) (int, error) {
	sc.reapMu.Lock()
	if sc.reapStarted {
		done := sc.reapDone
		sc.reapMu.Unlock()
		return sc.awaitReap(done, waitTimeout)
	}
	// Do not start reaping or block on cmd.Wait() if signaling failed;
	// tracking stays intact so a later cleanup attempt can retry signaling.
	if sigErr := signalFn(sc.cmd.Process, syscall.SIGKILL); sigErr != nil {
		sc.reapMu.Unlock()
		return -1, sigErr
	}
	done := make(chan struct{})
	sc.reapStarted = true
	sc.reapDone = done
	sc.reapMu.Unlock()

	go func() {
		code, err := waitFn(sc.cmd)
		sc.exitCode = code
		sc.reapErr = err
		close(done)
	}()
	return sc.awaitReap(done, waitTimeout)
}

type sidecarSupervisor struct {
	mu            sync.Mutex
	canceled      bool
	nextID        int
	procs         map[int]*managedSidecar
	incarnationOf func(int) (osprocess.Incarnation, bool)
	awaitExit     func(int) error
	signalGroup   func(*os.Process, syscall.Signal) error
	waitProcess   func(*exec.Cmd) (int, error)
	waitTimeout   time.Duration
}

func newSidecarSupervisor() *sidecarSupervisor {
	return &sidecarSupervisor{
		procs:         make(map[int]*managedSidecar),
		incarnationOf: osprocess.IncarnationOf,
		awaitExit:     awaitLeaderExit,
		signalGroup:   signalOwnedGroupIgnoreDone,
		waitProcess:   waitCmdProcess,
		waitTimeout:   defaultReapTimeout,
	}
}

func (s *sidecarSupervisor) handle(req sidecarRequest) sidecarResponse {
	switch req.Op {
	case "start":
		return s.start(req)
	case "status":
		return s.status(req.ID)
	case "stop":
		return s.stop(req.ID, req.Signal, req.TimeoutMS)
	default:
		return sidecarResponse{Code: codeUnknownOp, Error: fmt.Sprintf("unknown op %q", req.Op)}
	}
}

func (s *sidecarSupervisor) start(req sidecarRequest) sidecarResponse {
	if len(req.Argv) == 0 {
		return sidecarResponse{Code: codeEmptyArgv, Error: "empty argv"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.canceled {
		return sidecarResponse{Code: codeRunnerCanceled, Error: "runner canceled"}
	}
	logFile, err := os.OpenFile(req.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return sidecarResponse{Code: codeOpenLogFailed, Error: fmt.Sprintf("open log: %v", err)}
	}
	cmd := exec.Command(req.Argv[0], req.Argv[1:]...) // #nosec G204 -- controlled test harness sidecar command
	cmd.Dir = req.Cwd
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if len(req.Env) > 0 {
		env := make([]string, 0, len(req.Env))
		for k, v := range req.Env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return sidecarResponse{Code: codeStartFailed, Error: fmt.Sprintf("start sidecar: %v", err)}
	}
	_ = logFile.Close()
	pid := cmd.Process.Pid
	if _, ok := s.incarnationOf(pid); !ok {
		// Kill the entire owned process group before reaping so no descendant
		// escapes even on persistent incarnation-observation failure. If cleanup
		// fails (e.g. signal error or reap timeout), retain tracking in s.procs
		// so a subsequent killAll() completes cleanup.
		s.nextID++
		sc := &managedSidecar{
			id:            s.nextID,
			cmd:           cmd,
			leaderExited:  make(chan struct{}),
			observeFailed: make(chan struct{}),
		}
		_, cleanupErr := sc.killGroupAndReap(s.signalGroup, s.waitProcess, s.waitTimeout)
		detail := fmt.Sprintf("failed to capture incarnation for pid %d", pid)
		if cleanupErr != nil {
			s.procs[sc.id] = sc
			detail = fmt.Sprintf("%s (cleanup: %v)", detail, cleanupErr)
		}
		return sidecarResponse{Code: codeIncarnationFailed, Error: detail}
	}
	s.nextID++
	sc := &managedSidecar{
		id:            s.nextID,
		cmd:           cmd,
		leaderExited:  make(chan struct{}),
		observeFailed: make(chan struct{}),
	}
	s.procs[sc.id] = sc
	// Observe leader exit without reaping so the leader's PID and process group
	// remain reserved until killGroupAndReap has killed any surviving descendants.
	// Observation errors are recorded separately and never close leaderExited.
	awaitFn := s.awaitExit
	go func() {
		if err := awaitFn(pid); err != nil {
			sc.observeErr.Store(&err)
			close(sc.observeFailed)
			return
		}
		close(sc.leaderExited)
	}()
	return sidecarResponse{OK: true, ID: sc.id, PID: pid}
}

func ignoreExitError(err error) error {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return nil
	}
	return err
}

func (s *sidecarSupervisor) status(id int) sidecarResponse {
	s.mu.Lock()
	sc := s.procs[id]
	signalFn, waitFn, waitTimeout := s.signalGroup, s.waitProcess, s.waitTimeout
	s.mu.Unlock()
	if sc == nil {
		return sidecarResponse{Code: codeUnknownSidecar, Error: fmt.Sprintf("unknown sidecar %d", id)}
	}
	sc.reapMu.Lock()
	if sc.reapStarted {
		done := sc.reapDone
		sc.reapMu.Unlock()
		select {
		case <-done:
			if sc.reapErr != nil {
				return sidecarResponse{Code: codeCleanupFailed, ID: id, Error: fmt.Sprintf("cleanup sidecar %d: %v", id, sc.reapErr)}
			}
			return sidecarResponse{OK: true, ID: id, Exited: true, ExitCode: &sc.exitCode}
		default:
			return sidecarResponse{Code: codeCleanupFailed, ID: id, Error: fmt.Sprintf("sidecar %d reap still in progress", id)}
		}
	}
	sc.reapMu.Unlock()

	select {
	case <-sc.observeFailed:
		return sidecarResponse{Code: codeObserveFailed, ID: id, Error: fmt.Sprintf("observe sidecar %d: %v", id, *sc.observeErr.Load())}
	case <-sc.leaderExited:
		exitCode, err := sc.killGroupAndReap(signalFn, waitFn, waitTimeout)
		if err != nil {
			return sidecarResponse{Code: codeCleanupFailed, ID: id, Error: fmt.Sprintf("cleanup sidecar %d: %v", id, err)}
		}
		return sidecarResponse{OK: true, ID: id, Exited: true, ExitCode: &exitCode}
	default:
		return sidecarResponse{OK: true, ID: id, Exited: false}
	}
}

func (s *sidecarSupervisor) stop(id int, sigName string, timeoutMS int) sidecarResponse {
	s.mu.Lock()
	sc := s.procs[id]
	signalFn, waitFn, waitTimeout := s.signalGroup, s.waitProcess, s.waitTimeout
	s.mu.Unlock()
	if sc == nil {
		return sidecarResponse{Code: codeUnknownSidecar, Error: fmt.Sprintf("unknown sidecar %d", id)}
	}
	timedOut := false
	var observeErr error
	if sigName != "KILL" {
		sc.reapMu.Lock()
		reapStarted := sc.reapStarted
		var termErr error
		if !reapStarted {
			termErr = signalFn(sc.cmd.Process, syscall.SIGTERM)
		}
		sc.reapMu.Unlock()
		if termErr != nil {
			return sidecarResponse{Code: codeCleanupFailed, ID: id, Error: fmt.Sprintf("signal sidecar %d: %v", id, termErr)}
		}
		if !reapStarted && timeoutMS > 0 {
			timer := time.NewTimer(time.Duration(timeoutMS) * time.Millisecond)
			select {
			case <-sc.leaderExited:
				timer.Stop()
			case <-sc.observeFailed:
				timer.Stop()
				observeErr = *sc.observeErr.Load()
			case <-timer.C:
				timedOut = true
			}
		} else if !reapStarted {
			select {
			case <-sc.leaderExited:
			case <-sc.observeFailed:
				observeErr = *sc.observeErr.Load()
			}
		}
	}
	// Always SIGKILL the still-owned process group before reaping so any
	// TERM-ignoring descendant is terminated even if the leader exited cleanly.
	exitCode, err := sc.killGroupAndReap(signalFn, waitFn, waitTimeout)
	if err != nil {
		return sidecarResponse{Code: codeCleanupFailed, ID: id, Error: fmt.Sprintf("kill sidecar %d: %v", id, errors.Join(observeErr, err))}
	}
	if observeErr != nil {
		return sidecarResponse{Code: codeObserveFailed, ID: id, Error: fmt.Sprintf("observe sidecar %d: %v", id, observeErr)}
	}
	return sidecarResponse{OK: true, ID: id, Exited: true, ExitCode: &exitCode, TimedOut: timedOut}
}

func (s *sidecarSupervisor) killAll() error {
	s.mu.Lock()
	s.canceled = true
	signalFn, waitFn, waitTimeout := s.signalGroup, s.waitProcess, s.waitTimeout
	list := make([]*managedSidecar, 0, len(s.procs))
	for _, sc := range s.procs {
		list = append(list, sc)
	}
	s.mu.Unlock()

	var errs []error
	for _, sc := range list {
		if _, err := sc.killGroupAndReap(signalFn, waitFn, waitTimeout); err != nil {
			errs = append(errs, fmt.Errorf("kill sidecar %d: %w", sc.id, err))
		}
	}
	return errors.Join(errs...)
}

func runScript(ctx context.Context, workDir, scriptPath string, args ...string) (string, error) {
	reqR, reqW, err := os.Pipe()
	if err != nil {
		return "", err
	}
	respR, respW, err := os.Pipe()
	if err != nil {
		_ = reqR.Close()
		_ = reqW.Close()
		return "", err
	}
	defer func() {
		_ = reqR.Close()
		_ = respW.Close()
	}()

	cmd := exec.CommandContext(ctx, "python3", append([]string{"-B", scriptPath}, args...)...)
	cmd.Dir = workDir
	cmd.Env = append(os.Environ(), "PW_JOURNEY_CONTROL_REQ_FD=3", "PW_JOURNEY_CONTROL_RESP_FD=4")
	cmd.ExtraFiles = []*os.File{reqW, respR}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var result bytes.Buffer
	cmd.Stdout, cmd.Stderr = &result, &result

	var (
		leader       atomic.Pointer[osprocess.Incarnation]
		sup          = newSidecarSupervisor()
		cleanupMu    sync.Mutex
		cleanupErrs  []error
		addCleanupEr = func(err error) {
			if err == nil {
				return
			}
			cleanupMu.Lock()
			cleanupErrs = append(cleanupErrs, err)
			cleanupMu.Unlock()
		}
	)

	// Go directly owns every sidecar process group (Setpgid: true) from before
	// start returns and holds the leader unreaped until group cleanup completes.
	cmd.Cancel = func() error {
		addCleanupEr(sup.killAll())
		if inc := leader.Load(); inc != nil && inc.Phase().Reserves() {
			_ = syscall.Kill(-inc.PID, syscall.SIGKILL) //nolint:forbidigo // The leader is unreaped, so its group number is not reused.
		}
		return cmd.Process.Kill()
	}
	cmd.WaitDelay = time.Minute

	if err := cmd.Start(); err != nil {
		_ = reqW.Close()
		_ = respR.Close()
		return "", err
	}
	_ = reqW.Close()
	_ = respR.Close()

	if inc, ok := osprocess.IncarnationOf(cmd.Process.Pid); ok {
		leader.Store(&inc)
	}

	ctrlDone := make(chan struct{})
	go func() {
		defer close(ctrlDone)
		scanner := bufio.NewScanner(reqR)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		enc := json.NewEncoder(respW)
		for scanner.Scan() {
			var req sidecarRequest
			var resp sidecarResponse
			if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
				resp = sidecarResponse{Code: codeDecodeFailed, Error: fmt.Sprintf("decode request: %v", err)}
			} else {
				resp = sup.handle(req)
			}
			if err := enc.Encode(resp); err != nil {
				return
			}
		}
	}()

	waitErr := cmd.Wait()
	_ = respW.Close()
	<-ctrlDone
	addCleanupEr(sup.killAll())

	if errors.Is(waitErr, os.ErrProcessDone) {
		waitErr = nil
	}
	cleanupMu.Lock()
	allErrs := append([]error{waitErr}, cleanupErrs...)
	cleanupMu.Unlock()
	if err := errors.Join(allErrs...); err != nil {
		return result.String(), err
	}
	return result.String(), nil
}
