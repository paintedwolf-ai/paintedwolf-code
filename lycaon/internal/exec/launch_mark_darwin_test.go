//go:build darwin

package exec

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/exec/internal/procsignal"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/sandboxmark"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestConfinedLaunchSettlesOnlyItsOwnDetachedServer(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	background, backgroundPID := prepareConfinedDaemon(t, ctx, true)
	job, err := StartInOwnGroup(ctx, background)
	testutil.FailErr(t, "start background server", err)
	defer func() { job.Stop(); _ = job.Wait() }()
	peer := resolvedDaemonPID(t, backgroundPID)
	owned := launchMarkMembers(t, background)
	if !addressesPID(owned, peer) {
		t.Fatalf("background server %d is absent from its launch mark: %v", peer, owned)
	}

	foreground, foregroundPID := prepareConfinedDaemon(t, ctx, false)
	testutil.FailErr(t, "run self-daemonized foreground launch", RunInOwnGroup(ctx, foreground))
	finished := resolvedDaemonPID(t, foregroundPID)
	testutil.WaitFor(t, "the foreground server process exits", func() bool { return !osprocess.Alive(finished) })
	if addressesPID(launchMarkMembers(t, foreground), peer) || !addressesPID(launchMarkMembers(t, background), peer) {
		t.Fatalf("foreground settlement disturbed the background server %d", peer)
	}
	job.Stop()
	_ = job.Wait()
	testutil.WaitFor(t, "the server process exits after its job stops", func() bool { return !osprocess.Alive(peer) })
}

func prepareConfinedDaemon(t *testing.T, ctx context.Context, stay bool) (*exec.Cmd, string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	testutil.FailErr(t, "find the server fixture runtime", err)
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "server.pid")
	c := &confine.Confinement{Roots: []string{dir}, Network: confine.NetworkDeny}
	plan := AgentLaunch(LaunchAgentCommand, "local server lifecycle", c).WithPathAuthority(confine.NativeLaunchPaths(dir))
	cmd, cleanup, err := PrepareCommand(ctx, python, []string{"-c", testutil.DetachedDaemonScript(pidPath, stay)}, ExecOpts{Launch: plan, Dir: dir})
	testutil.FailErr(t, "prepare local server", err)
	t.Cleanup(cleanup)
	cmd.Stderr = &bytes.Buffer{}
	return cmd, pidPath
}

func resolvedDaemonPID(t *testing.T, pidPath string) int {
	t.Helper()
	var pid int
	testutil.WaitFor(t, "server writes its own fixture PID", func() bool {
		raw, err := os.ReadFile(pidPath) // #nosec G304 -- path inside the fixture directory
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(raw)))
		return err == nil && pid > 1
	})
	if incarnation, ok := osprocess.IncarnationOf(pid); ok {
		t.Cleanup(func() { _ = procsignal.Signal(incarnation, syscall.SIGKILL) })
	}
	return pid
}

func launchMarkMembers(t *testing.T, cmd *exec.Cmd) []osprocess.Incarnation {
	t.Helper()
	value, _ := preparedLifecycles.Load(cmd)
	members, err := sandboxmark.Processes(value.(*preparedLifecycle).launchMark)
	testutil.FailErr(t, "search under the launch mark", err)
	return members
}

func addressesPID(members []osprocess.Incarnation, pid int) bool {
	return slices.ContainsFunc(members, func(inc osprocess.Incarnation) bool { return inc.PID == pid })
}

// endByMark ends a program that has left the session of its sandboxed command.
func endByMark(t *testing.T, want answer) (int, error) {
	testutil.RequireConfinement(t, confine.Available())
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	cmd, reported := prepareConfinedDaemon(t, t.Context(), false)
	mark, program := launchMark(cmd), 0
	if want != nobody {
		group, err := StartInOwnGroup(t.Context(), cmd)
		testutil.FailErr(t, "start the command", err)
		group.guard.(*unixGuard).mark = sandboxmark.Launch{} // so that this end is the only one
		testutil.FailErr(t, "run the command", group.Wait())
		program = waitForPIDFile(t, reported)
	}
	if want == couldNotLook {
		mark = sandboxmark.At(mark.Path())
	}
	_, left := defaultReaperOps().endMarked(mark, func(osprocess.Incarnation) bool { return false })
	return program, left
}
