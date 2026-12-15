//go:build darwin || linux

// Package databasejourney owns the smoke probe's process lifetime.
package databasejourney

import (
	"context"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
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
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	result, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("database journey: %v\n%s", err, result)
	}
	t.Log(string(result))
}
