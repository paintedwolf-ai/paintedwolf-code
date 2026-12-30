//go:build scanstress

package scanstress

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	lycaonexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// envVictim marks the child invocation that owns a long-running scan and is
// then interrupted by its parent.
const envVictim = "SCANSTRESS_VICTIM"

// envVictimHandler makes the victim install the sidecar's signal handler.
const envVictimHandler = "SCANSTRESS_VICTIM_HANDLER"

// startVictimReaper starts the companion as the sidecar does before serving.
func startVictimReaper(t *testing.T) {
	t.Helper()
	self, err := os.Executable()
	testutil.FailErr(t, "locate test binary", err)
	testutil.FailErr(t, "start reaper", lycaonexec.StartReaper(self, lycaonexec.ReaperCommand))
}

// TestShutdownVictimScan is the host under test in the shutdown cases. It runs
// only when its parent asks for it, and it never asserts anything itself. Like
// the sidecar (cmd/lycaon/main.go), it starts the process reaper before any
// scan. When asked, it also installs the sidecar's signal handling, which
// notifies a context on SIGINT and SIGTERM, so the graceful case exercises the
// shipped shutdown path rather than Go's default terminate-on-signal.
func TestShutdownVictimScan(t *testing.T) {
	if os.Getenv(envVictim) == "" {
		t.Skip("victim runs only when a shutdown case starts it")
	}
	startVictimReaper(t)
	ctx := t.Context()
	if os.Getenv(envVictimHandler) != "" {
		signalled, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(context.Background())
		defer cancel()
		go func() {
			<-signalled.Done()
			fmt.Fprintf(os.Stderr, "victim-signal received\n")
			cancel()
		}()
	}
	scanner := newScanner(t, "stress-victim", scancatalog.RuntimePolicy{})
	project := writeCorpus(t, corpusSpec{Files: corpusFiles(), VulnPerFile: 3})
	fmt.Fprintf(os.Stderr, "victim-ready pid=%d\n", os.Getpid())
	_, err := scanner.Run(ctx, scan.ScanRequest{
		ProjectDir: project,
		Categories: []api.ScanCategory{api.ScanCategorySAST},
	})
	fmt.Fprintf(os.Stderr, "victim-done err=%v\n", err)
}

// pidAlive reports whether a pid is still in the process table. Observation
// only: nothing outside this test's own victim tree is ever signalled.
func pidAlive(t *testing.T, pid int) bool {
	t.Helper()
	_, ok := processTable(t)[pid]
	return ok
}

// runShutdownCase starts a victim process, waits until it owns live engine
// processes, sends it exactly one signal, and reports what survived.
func runShutdownCase(t *testing.T, sig syscall.Signal, handler bool) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test binary: %v", err)
	}
	cmd := exec.Command(self, "-test.run", "^TestShutdownVictimScan$", "-test.v", "-test.timeout", "20m")
	cmd.Env = append(os.Environ(), envVictim+"=1")
	if handler {
		cmd.Env = append(cmd.Env, envVictimHandler+"=1")
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	cmd.Stdout = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start victim: %v", err)
	}
	victim := cmd.Process.Pid
	waitErr := make(chan error, 1)
	go func() { waitErr <- cmd.Wait() }()
	reaped := false
	t.Cleanup(func() {
		// Only ever this test's own victim pid.
		if pidAlive(t, victim) {
			_ = cmd.Process.Kill()
		}
		if !reaped {
			<-waitErr
		}
	})

	var engine []procRow
	testutil.WaitFor(t, fmt.Sprintf("victim %d starts an engine", victim), func() bool {
		engine = engineProcesses(descendants(processTable(t), victim))
		return len(engine) > 0
	})
	awaitEngineWorking(t, victim)
	engine = engineProcesses(descendants(processTable(t), victim))
	runDirs := runDirsFromRows(descendants(processTable(t), victim))
	if len(runDirs) == 0 {
		t.Fatalf("observer never attributed a run directory to victim %d before %s", victim, sig)
	}
	enginePIDs := make([]int, 0, len(engine))
	for _, row := range engine {
		enginePIDs = append(enginePIDs, row.PID)
	}

	unrelatedAction, err := confine.NewActionWorkspace()
	testutil.FailErr(t, "create unrelated sibling action workspace", err)
	t.Cleanup(func() { _ = os.RemoveAll(unrelatedAction.Path()) })
	unrelatedDir := t.TempDir()

	killAt := time.Now()
	if err := syscall.Kill(victim, sig); err != nil {
		t.Fatalf("signal victim %d: %v", victim, err)
	}
	var exitErr error
	select {
	case exitErr = <-waitErr:
		reaped = true
	case <-t.Context().Done():
		t.Fatalf("victim %d did not exit before test deadline after %s", victim, sig)
	}
	hostGone := time.Since(killAt)
	if handler {
		if exitErr != nil {
			t.Fatalf("graceful victim %d exited with %v, want exit 0 (output=%s)", victim, exitErr, stderr.String())
		}
		output := stderr.String()
		if !strings.Contains(output, "victim-signal received") {
			t.Fatalf("graceful victim %d output missing %q: %s", victim, "victim-signal received", output)
		}
		if !strings.Contains(output, "victim-done") {
			t.Fatalf("graceful victim %d output missing %q: %s", victim, "victim-done", output)
		}
	}

	// Poll only the engine pids and run directories this victim owned. After an
	// abrupt exit the reaper removes the directories once the engine is gone.
	// An orphan left by the host keeps this wait open; the backstop names it.
	testutil.WaitFor(t, fmt.Sprintf("the engines and run directories of victim %d go", victim), func() bool {
		table := processTable(t)
		for _, pid := range enginePIDs {
			if row, ok := table[pid]; ok && strings.Contains(row.Command, "opengrep") {
				return false
			}
		}
		return len(survivingDirs(t, runDirs)) == 0
	})
	for label, path := range map[string]string{
		"unrelated sibling action workspace": unrelatedAction.Path(),
		"unrelated directory":                unrelatedDir,
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s (%s) did not survive %s: %v", label, path, sig, err)
		}
	}
	drain := time.Since(killAt) - hostGone
	reportf(t, "signal=%s handler=%t victim=%d engine_pids=%v host_exit=%s engine_drain=%s",
		sig, handler, victim, enginePIDs, hostGone.Round(time.Millisecond), drain.Round(time.Millisecond))
}

// TestGracefulShutdownReapsEngine models the sidecar receiving SIGTERM while a
// scan is executing: the shipped handler cancels the scan context and the exec
// layer tears the engine process group down.
func TestGracefulShutdownReapsEngine(t *testing.T) {
	runShutdownCase(t, syscall.SIGTERM, true)
}

// TestUnhandledTerminationReapsEngine models a host that dies without running
// its handler — a crash, an OOM kill, or SIGTERM to a build with no handler.
// Only the reaper companion, woken when the kernel closes the host's end of its
// pipe, can kill the engine and remove its run directory here.
func TestUnhandledTerminationReapsEngine(t *testing.T) {
	runShutdownCase(t, syscall.SIGKILL, false)
}
