//go:build darwin || linux

// Package databasejourney owns the smoke probe's process lifetime.
package databasejourney

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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

func runScript(ctx context.Context, workDir, scriptPath string, args ...string) (string, error) {
	regR, regW, err := os.Pipe()
	if err != nil {
		return "", err
	}
	ackR, ackW, err := os.Pipe()
	if err != nil {
		_ = regR.Close()
		_ = regW.Close()
		return "", err
	}
	defer func() {
		_ = regR.Close()
		_ = ackW.Close()
	}()

	cmd := exec.CommandContext(ctx, "python3", append([]string{"-B", scriptPath}, args...)...)
	cmd.Dir = workDir
	cmd.Env = append(os.Environ(), "PW_JOURNEY_SIDECAR_FD=3", "PW_JOURNEY_SIDECAR_ACK_FD=4")
	cmd.ExtraFiles = []*os.File{regW, ackR}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var result bytes.Buffer
	cmd.Stdout, cmd.Stderr = &result, &result

	var (
		leader      atomic.Pointer[osprocess.Incarnation]
		sidecarsMu  sync.Mutex
		sidecarIncs []osprocess.Incarnation
	)
	signalSidecars := func() {
		sidecarsMu.Lock()
		incs := append([]osprocess.Incarnation(nil), sidecarIncs...)
		sidecarsMu.Unlock()
		for _, inc := range incs {
			_ = osprocess.SignalGroup(inc, syscall.SIGKILL)
		}
	}

	// Each process group (the script and every detached sidecar it starts) is
	// signalled through its leader's recorded incarnation, so a reused PID is
	// never signalled. Sidecar groups are killed first so outer cancellation
	// cleans up detached sidecars and their descendants even when SIGKILL
	// bypasses Python's finally blocks.
	cmd.Cancel = func() error {
		signalSidecars()
		if inc := leader.Load(); inc != nil {
			return osprocess.SignalGroup(*inc, syscall.SIGKILL)
		}
		return cmd.Process.Kill()
	}
	cmd.WaitDelay = time.Minute

	if err := cmd.Start(); err != nil {
		_ = regW.Close()
		_ = ackR.Close()
		return "", err
	}
	_ = regW.Close()
	_ = ackR.Close()

	if inc, ok := osprocess.IncarnationOf(cmd.Process.Pid); ok {
		leader.Store(&inc)
	}

	regDone := make(chan struct{})
	go func() {
		defer close(regDone)
		scanner := bufio.NewScanner(regR)
		for scanner.Scan() {
			pid, convErr := strconv.Atoi(strings.TrimSpace(scanner.Text()))
			if convErr == nil && pid > 0 {
				if inc, ok := osprocess.IncarnationOf(pid); ok {
					sidecarsMu.Lock()
					sidecarIncs = append(sidecarIncs, inc)
					sidecarsMu.Unlock()
				}
			}
			_, _ = ackW.Write([]byte{'\n'})
		}
	}()

	waitErr := cmd.Wait()
	_ = ackW.Close()
	<-regDone
	// Final incarnation-safe sweep in case the script exited abruptly without
	// reaching its own cleanup. Already-exited sidecars return ESRCH.
	signalSidecars()
	if waitErr != nil && !errors.Is(waitErr, os.ErrProcessDone) {
		return result.String(), waitErr
	}
	return result.String(), nil
}
