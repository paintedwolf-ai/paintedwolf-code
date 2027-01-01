//go:build darwin || linux

package exec

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

const shortWait = 50 * time.Millisecond

// floodingCommand leaves a program behind that writes without pause.
func floodingCommand(t *testing.T) (Stage, ExecOpts) {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(func() { _ = syscall.Kill(waitForPIDFile(t, filepath.Join(dir, "pid")), syscall.SIGKILL) })
	box := &confine.Confinement{Roots: []string{dir}, HostExecution: true, Network: confine.NetworkDirectIP}
	launch := AgentLaunch(LaunchAgentCommand, "flood fixture", box).WithPathAuthority(confine.NativeLaunchPaths(dir))
	script := `(while :; do echo line; done) & echo $! > pid.new; mv pid.new pid`
	return Stage{Name: "/bin/sh", Args: []string{"-c", script}}, ExecOpts{Launch: launch, Dir: dir, NoTimeout: true}
}

func waitWithOutput(t *testing.T, out io.Writer) {
	t.Helper()
	stage, opts := floodingCommand(t)
	cmd, cleanup, err := PrepareCommand(context.WithoutCancel(t.Context()), stage.Name, stage.Args, opts)
	testutil.FailErr(t, "prepare", err)
	defer cleanup()
	cmd.Stdout, cmd.WaitDelay = out, shortWait
	group, err := StartInOwnGroup(context.WithoutCancel(t.Context()), cmd)
	testutil.FailErr(t, "start", err)
	_ = group.Wait() // the output is still open
}

// slowWriter takes longer over each write than a command is waited for.
type slowWriter struct {
	returned <-chan struct{}
	late     atomic.Bool
}

func (w *slowWriter) Write(p []byte) (int, error) {
	select {
	case <-w.returned:
		w.late.Store(true)
	case <-time.After(6 * shortWait):
	}
	return len(p), nil
}

// A wait returns only after the last write to the command's writers, although a
// program that the command left keeps writing. The race detector judges the
// plain buffer.
func TestNothingIsWrittenOnceAWaitHasReturned(t *testing.T) {
	t.Run("a plain buffer", func(t *testing.T) {
		var out bytes.Buffer
		waitWithOutput(t, &out)
		if held := out.Len(); held == 0 {
			t.Error("no output was kept")
		}
		out.Reset()
	})
	t.Run("a slow writer", func(t *testing.T) {
		returned := make(chan struct{})
		out := &slowWriter{returned: returned}
		waitWithOutput(t, out)
		close(returned)
		time.Sleep(shortWait) // for a write that should not be there
		if out.late.Load() {
			t.Error("a write was under way when the wait returned")
		}
	})
}

// A later stage that reads nothing holds up the writes to it only while it runs.
func TestAStageThatReadsNothingDoesNotKeepAWait(t *testing.T) {
	stage, opts := floodingCommand(t)
	done := make(chan error, 1)
	go func() {
		_, err := RunPipeline(t.Context(), []Stage{stage, {Name: "sleep", Args: []string{"1"}}}, opts)
		done <- err
	}()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("the pipeline did not return after its last stage")
	}
}
