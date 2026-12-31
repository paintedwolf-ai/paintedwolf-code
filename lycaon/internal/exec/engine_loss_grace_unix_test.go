//go:build unix

package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/exec/internal/procsignal"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

const engineLossRoleEnv = "PW_TEST_ENGINE_LOSS_ROLE"

// TestEngineLossHelperProcess plays either the engine or the supervised/tracked
// child program for engine-loss termination tests.
func TestEngineLossHelperProcess(t *testing.T) {
	role, dir, _ := strings.Cut(os.Getenv(engineLossRoleEnv), ":")
	switch role {
	case "engine-lock", "engine-ignore-term":
		runEngineLossAppHelper(t.Context(), role, dir)
	case "child-lock":
		runLockHolderChild(dir)
	case "child-ignore-term":
		runIgnoreTermChild(dir)
	default:
		return
	}
}

func runEngineLossAppHelper(ctx context.Context, role, dir string) {
	self, err := os.Executable()
	if err == nil {
		err = StartReaper(self, ReaperCommand)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "start reaper: %v\n", err)
		os.Exit(1)
	}
	childRole := "child-lock"
	if role == "engine-ignore-term" {
		childRole = "child-ignore-term"
	}
	cmd, cleanup, err := PrepareCommand(ctx, self, []string{"-test.run=^TestEngineLossHelperProcess$", "-test.v=false"}, ExecOpts{
		Launch: HostLaunch("engine loss grace fixture"),
		Env:    []string{engineLossRoleEnv + "=" + childRole + ":" + dir},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "prepare child: %v\n", err)
		os.Exit(1)
	}
	group, err := StartInOwnGroup(ctx, cmd)
	if err != nil {
		cleanup()
		fmt.Fprintf(os.Stderr, "start child: %v\n", err)
		os.Exit(1)
	}
	go func() { _ = group.Wait(); cleanup() }()
	time.Sleep(90 * time.Second)
	os.Exit(0)
}

func writeReadyPID(dir string) {
	tmp := filepath.Join(dir, "ready.pid.tmp")
	final := filepath.Join(dir, "ready.pid")
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
		os.Exit(1)
	}
	if err := os.Rename(tmp, final); err != nil {
		os.Exit(1)
	}
}

func runLockHolderChild(dir string) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM)
	lockPath := filepath.Join(dir, "held.lock")
	if err := os.WriteFile(lockPath, []byte("locked"), 0o600); err != nil {
		os.Exit(1)
	}
	writeReadyPID(dir)
	select {
	case <-sig:
		_ = os.Remove(lockPath)
		os.Exit(0)
	case <-time.After(60 * time.Second):
		os.Exit(1)
	}
}

func runIgnoreTermChild(dir string) {
	requests, err := os.Create(filepath.Join(dir, "requests"))
	if err != nil {
		os.Exit(1)
	}
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGTERM)
	writeReadyPID(dir)
	for range sig {
		if _, err := requests.WriteString("T"); err != nil {
			os.Exit(1)
		}
	}
}

func startEngineLossFixture(t *testing.T, role string) (*exec.Cmd, string, osprocess.Incarnation) {
	t.Helper()
	dir := t.TempDir()
	self, err := os.Executable()
	testutil.FailErr(t, "locate test binary", err)
	engine := exec.Command(self, "-test.run=^TestEngineLossHelperProcess$", "-test.v=false")
	engine.Env = append(os.Environ(), engineLossRoleEnv+"="+role+":"+dir)
	engine.Stdout, engine.Stderr = io.Discard, io.Discard
	testutil.FailErr(t, "start engine helper", engine.Start())
	t.Cleanup(func() {
		if engine.ProcessState == nil {
			_ = engine.Process.Kill()
			_ = engine.Wait()
		}
	})
	childPID := waitForPIDFile(t, filepath.Join(dir, "ready.pid"))
	child, ok := osprocess.IncarnationOf(childPID)
	if !ok {
		t.Fatal("engine child exited before the stop")
	}
	t.Cleanup(func() { _ = procsignal.Signal(child, syscall.SIGKILL) })
	return engine, dir, child
}

// When the app is ended by force, a program that cleans up its lock file on
// SIGTERM gets the chance to do so before the process tree finishes.
func TestEngineLossEndsLockHolderGently(t *testing.T) {
	engine, dir, child := startEngineLossFixture(t, "engine-lock")
	lockPath := filepath.Join(dir, "held.lock")
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("lock file missing before engine end: %v", err)
	}

	testutil.FailErr(t, "SIGKILL engine helper", engine.Process.Kill())
	_ = engine.Wait()

	testutil.WaitFor(t, "engine child ended", child.Ended)
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock file survived forced app end (program did not receive SIGTERM before SIGKILL): stat err=%v", err)
	}
}

// A program that ignores SIGTERM still ends after TerminateGrace when the app
// is ended by force, and is not killed before the grace window.
func TestEngineLossEscalatesAfterTerminateGrace(t *testing.T) {
	engine, dir, child := startEngineLossFixture(t, "engine-ignore-term")

	killedAt := time.Now()
	testutil.FailErr(t, "SIGKILL engine helper", engine.Process.Kill())
	_ = engine.Wait()

	testutil.WaitFor(t, "engine child ended", child.Ended)
	elapsed := time.Since(killedAt)
	// Allow slight scheduling tolerance while still proving TerminateGrace elapsed.
	if minGrace := TerminateGrace - 200*time.Millisecond; elapsed < minGrace {
		t.Fatalf("SIGTERM-ignoring child ended in %v, want at least %v (TerminateGrace=%v)", elapsed, minGrace, TerminateGrace)
	}
	requests, err := os.ReadFile(filepath.Join(dir, "requests"))
	testutil.FailErr(t, "read termination requests", err)
	if len(requests) != 1 {
		t.Fatalf("child received %d termination requests before escalation, want one", len(requests))
	}
}
