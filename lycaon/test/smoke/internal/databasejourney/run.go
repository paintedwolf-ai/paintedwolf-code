//go:build darwin || linux

// Package databasejourney owns the smoke probe's process lifetime.
package databasejourney

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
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
	cmd := exec.CommandContext(ctx, "python3", append([]string{"-B", path}, args...)...)
	cmd.Dir = filepath.Dir(module)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var result bytes.Buffer
	cmd.Stdout, cmd.Stderr = &result, &result
	// The group is signalled through its leader's recorded incarnation, so a
	// reused PID is never signalled. WaitDelay bounds a member that keeps
	// the output open after its leader is gone.
	var leader atomic.Pointer[osprocess.Incarnation]
	cmd.Cancel = func() error {
		if inc := leader.Load(); inc != nil {
			return osprocess.SignalGroup(*inc, syscall.SIGKILL)
		}
		return cmd.Process.Kill()
	}
	cmd.WaitDelay = time.Minute
	if err := cmd.Start(); err != nil {
		t.Fatalf("database journey: %v", err)
	}
	if inc, ok := osprocess.IncarnationOf(cmd.Process.Pid); ok {
		leader.Store(&inc)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("database journey: %v\n%s", err, result.Bytes())
	}
	t.Log(result.String())
}
