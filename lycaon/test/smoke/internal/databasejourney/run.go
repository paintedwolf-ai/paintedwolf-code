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
	OK       bool   `json:"ok"`
	ID       int    `json:"id,omitempty"`
	PID      int    `json:"pid,omitempty"`
	Exited   bool   `json:"exited,omitempty"`
	ExitCode int    `json:"exit_code,omitempty"`
	TimedOut bool   `json:"timed_out,omitempty"`
	Error    string `json:"error,omitempty"`
}

type managedSidecar struct {
	id       int
	inc      osprocess.Incarnation
	done     chan struct{}
	exitCode int
}

type sidecarSupervisor struct {
	mu       sync.Mutex
	canceled bool
	nextID   int
	procs    map[int]*managedSidecar
}

func newSidecarSupervisor() *sidecarSupervisor {
	return &sidecarSupervisor{procs: make(map[int]*managedSidecar)}
}

func signalGroupIgnoreDone(inc osprocess.Incarnation, sig syscall.Signal) error {
	err := osprocess.SignalGroup(inc, sig)
	if err == nil || errors.Is(err, syscall.ESRCH) || errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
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
		return sidecarResponse{Error: fmt.Sprintf("unknown op %q", req.Op)}
	}
}

func (s *sidecarSupervisor) start(req sidecarRequest) sidecarResponse {
	if len(req.Argv) == 0 {
		return sidecarResponse{Error: "empty argv"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.canceled {
		return sidecarResponse{Error: "runner canceled"}
	}
	logFile, err := os.OpenFile(req.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return sidecarResponse{Error: fmt.Sprintf("open log: %v", err)}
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
		return sidecarResponse{Error: fmt.Sprintf("start sidecar: %v", err)}
	}
	_ = logFile.Close()
	pid := cmd.Process.Pid
	inc, ok := osprocess.IncarnationOf(pid)
	if !ok {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return sidecarResponse{Error: fmt.Sprintf("failed to capture incarnation for pid %d", pid)}
	}
	s.nextID++
	sc := &managedSidecar{id: s.nextID, inc: inc, done: make(chan struct{})}
	s.procs[sc.id] = sc
	go func() {
		waitErr := cmd.Wait()
		if cmd.ProcessState != nil {
			sc.exitCode = cmd.ProcessState.ExitCode()
		} else if waitErr != nil {
			sc.exitCode = -1
		}
		close(sc.done)
	}()
	return sidecarResponse{OK: true, ID: sc.id, PID: pid}
}

func (s *sidecarSupervisor) status(id int) sidecarResponse {
	s.mu.Lock()
	sc := s.procs[id]
	s.mu.Unlock()
	if sc == nil {
		return sidecarResponse{Error: fmt.Sprintf("unknown sidecar %d", id)}
	}
	select {
	case <-sc.done:
		return sidecarResponse{OK: true, ID: id, Exited: true, ExitCode: sc.exitCode}
	default:
		return sidecarResponse{OK: true, ID: id, Exited: false}
	}
}

func (s *sidecarSupervisor) stop(id int, sigName string, timeoutMS int) sidecarResponse {
	s.mu.Lock()
	sc := s.procs[id]
	s.mu.Unlock()
	if sc == nil {
		return sidecarResponse{Error: fmt.Sprintf("unknown sidecar %d", id)}
	}
	sig := syscall.SIGTERM
	if sigName == "KILL" {
		sig = syscall.SIGKILL
	}
	if err := signalGroupIgnoreDone(sc.inc, sig); err != nil {
		return sidecarResponse{Error: fmt.Sprintf("signal sidecar %d: %v", id, err)}
	}
	timedOut := false
	if sig == syscall.SIGTERM && timeoutMS > 0 {
		timer := time.NewTimer(time.Duration(timeoutMS) * time.Millisecond)
		select {
		case <-sc.done:
			timer.Stop()
		case <-timer.C:
			timedOut = true
			if err := signalGroupIgnoreDone(sc.inc, syscall.SIGKILL); err != nil {
				return sidecarResponse{Error: fmt.Sprintf("kill sidecar %d after timeout: %v", id, err)}
			}
			<-sc.done
		}
	} else {
		<-sc.done
	}
	return sidecarResponse{OK: true, ID: id, Exited: true, ExitCode: sc.exitCode, TimedOut: timedOut}
}

func (s *sidecarSupervisor) killAll() error {
	s.mu.Lock()
	s.canceled = true
	list := make([]*managedSidecar, 0, len(s.procs))
	for _, sc := range s.procs {
		list = append(list, sc)
	}
	s.mu.Unlock()

	var errs []error
	for _, sc := range list {
		if err := signalGroupIgnoreDone(sc.inc, syscall.SIGKILL); err != nil {
			errs = append(errs, fmt.Errorf("kill sidecar %d: %w", sc.id, err))
			continue
		}
		select {
		case <-sc.done:
		case <-time.After(10 * time.Second):
			errs = append(errs, fmt.Errorf("sidecar %d (pid %d) did not exit after SIGKILL", sc.id, sc.inc.PID))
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
	// start returns, so there is no unowned startup interval. Outer cancellation
	// marks the supervisor canceled and kills every owned sidecar group before
	// killing the script's process group, surfacing any cleanup failure.
	cmd.Cancel = func() error {
		addCleanupEr(sup.killAll())
		if inc := leader.Load(); inc != nil {
			return osprocess.SignalGroup(*inc, syscall.SIGKILL)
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
				resp = sidecarResponse{Error: fmt.Sprintf("decode request: %v", err)}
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
