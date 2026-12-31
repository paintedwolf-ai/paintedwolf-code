package bgprocess

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/confine"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStartPTYDriveSendReadClose(t *testing.T) {
	if runtime.GOOS == "windows" {
		reg := newTestRegistry(t, DefaultConfig(), Hooks{})
		runner := hostcmd.NewRunner()
		_, err := reg.Terminal.StartPTY(context.Background(), "s1", "", "p1", hostcmd.Request{Launch: lycexec.HostLaunch("bgprocess pty test"),
			ProjectDir: t.TempDir(),
			Stages:     []lycexec.Stage{{Name: "echo", Args: []string{"hi"}}},
		}, runner, lycexec.WinSize{}, confine.SpawnFacts{})
		if !errors.Is(err, lycexec.ErrPTYUnsupported) {
			t.Fatalf("err = %v, want ErrPTYUnsupported", err)
		}
		return
	}

	reg := newTestRegistry(t, DefaultConfig(), Hooks{})
	dir := t.TempDir()
	runner := hostcmd.NewRunner()
	// Script: print prompt, read a line, echo it back. Keep shell metacharacters
	// in the file body so hostcmd ValidateStages sees clean argv.
	scriptPath := filepath.Join(dir, "drive.sh")
	body := "#!/bin/sh\nprintf 'PROMPT> '\nIFS= read -r line\nprintf 'GOT:%s\\n' \"$line\"\n"
	if err := os.WriteFile(scriptPath, []byte(body), 0o755); err != nil {
		testutil.FailErr(t, "write drive.sh", err)
	}
	handle, err := reg.Terminal.StartPTY(context.Background(), "s1", "", "p1", hostcmd.Request{Launch: lycexec.HostLaunch("bgprocess pty test"),
		ProjectDir: dir,
		Stages:     []lycexec.Stage{{Name: scriptPath}},
	}, runner, lycexec.WinSize{}, confine.SpawnFacts{})
	testutil.FailErr(t, "StartPTY", err)
	defer func() { _, _ = reg.Terminal.ClosePTY("s1", handle) }()

	// Polling accumulates output from ReadPTY's persistent cursor.
	readUntil := func(step, marker string) {
		t.Helper()
		var buf strings.Builder
		testutil.WaitFor(t, "the terminal echoes the input", func() bool {
			res, err := reg.Terminal.ReadPTY(t.Context(), "s1", handle, PTYReadOpts{Idle: 50 * time.Millisecond, Timeout: 250 * time.Millisecond})
			if err != nil {
				return false
			}
			buf.WriteString(res.Text)
			return strings.Contains(buf.String(), marker)
		})
	}
	readUntil("prompt", "PROMPT>")
	testutil.FailErr(t, "WritePTY", reg.Terminal.WritePTY("s1", handle, []byte("yes\r")))
	readUntil("answer", "GOT:yes")

	_, err = reg.Terminal.ClosePTY("s1", handle)
	testutil.FailErr(t, "ClosePTY", err)
	if err := reg.RequireRunning("s1", handle); !errors.Is(err, ErrProcessNotFound) {
		t.Fatalf("after close RequireRunning = %v, want not found", err)
	}
}

func TestDisposeSessionReapsPTY(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix openpty")
	}
	reg := newTestRegistry(t, DefaultConfig(), Hooks{})
	runner := hostcmd.NewRunner()
	handle, err := reg.Terminal.StartPTY(context.Background(), "s1", "", "p1", hostcmd.Request{Launch: lycexec.HostLaunch("bgprocess pty test"),
		ProjectDir: t.TempDir(),
		Stages:     []lycexec.Stage{{Name: "sh", Args: []string{"-c", "while true; do sleep 1; done"}}},
	}, runner, lycexec.WinSize{}, confine.SpawnFacts{})
	testutil.FailErr(t, "StartPTY", err)

	testutil.FailErr(t, "dispose session PTYs", reg.Lifecycle.DisposeSession(context.Background(), "s1", TerminationChatDeleted))
	if err := reg.RequireRunning("s1", handle); !errors.Is(err, ErrProcessNotFound) {
		t.Fatalf("after DisposeSession RequireRunning = %v, want not found", err)
	}
}

func TestReadPTYIdleNoHang(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix openpty")
	}
	reg := newTestRegistry(t, DefaultConfig(), Hooks{})
	runner := hostcmd.NewRunner()
	handle, err := reg.Terminal.StartPTY(context.Background(), "s1", "", "p1", hostcmd.Request{Launch: lycexec.HostLaunch("bgprocess pty test"),
		ProjectDir: t.TempDir(),
		Stages:     []lycexec.Stage{{Name: "sh", Args: []string{"-c", "printf 'hi'; sleep 30"}}},
	}, runner, lycexec.WinSize{}, confine.SpawnFacts{})
	testutil.FailErr(t, "StartPTY", err)
	defer func() { _, _ = reg.Terminal.ClosePTY("s1", handle) }()

	res, err := reg.Terminal.ReadPTY(t.Context(), "s1", handle, PTYReadOpts{Idle: 100 * time.Millisecond, Timeout: 2 * time.Second})
	testutil.FailErr(t, "ReadPTY", err)
	if !strings.Contains(res.Text, "hi") {
		t.Fatalf("text = %q", res.Text)
	}
	if !res.Running {
		t.Fatal("expected still running after idle read")
	}
}

func TestRunPTYCaptureReturnsSettledScreenWithoutHandle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix openpty")
	}
	reg := newTestRegistry(t, DefaultConfig(), Hooks{})
	configurePTYCaptureProjection(reg)
	result, err := reg.Terminal.RunPTYCapture(t.Context(), "s1", "", "p1", hostcmd.Request{
		Launch: lycexec.HostLaunch("sealed pty capture test"), ProjectDir: t.TempDir(),
		Stages: []lycexec.Stage{{Name: "sh", Args: []string{"-c", "printf 'READY\\n'"}}},
	}, hostcmd.NewRunner(), lycexec.WinSize{Cols: 80, Rows: 24}, confine.SpawnFacts{})
	testutil.FailErr(t, "RunPTYCapture", err)
	if result.ExitCode != 0 || result.TimedOut || !strings.Contains(strings.Join(result.Screen.Lines, "\n"), "READY") {
		t.Fatalf("capture = %+v", result)
	}
	if got := reg.Output.List(context.Background(), "s1"); len(got) != 0 {
		t.Fatalf("sealed capture leaked handles: %+v", got)
	}
	next := runCompletedProgramChunk(t, reg, "s1", "p1", "after capture")
	last := reg.jobs.lastOutput()["s1"]
	window := reg.Output.Window("s1", map[string]bool{next: true}, last)
	rows, err := reg.Output.Rows(t.Context(), "s1", window)
	testutil.FailErr(t, "read output after capture", err)
	if len(rows.Rows) != 1 || rows.Rows[0].TaskID != next || rows.Rows[0].Text != "after capture" {
		t.Fatalf("terminal held back unrelated output: %+v", rows)
	}
}

func TestSilentPTYCaptureUsesAwaitedCapOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix openpty")
	}
	cfg := DefaultConfig()
	cfg.MaxAwaited = 1
	cfg.MaxBackground = 1
	reg := newTestRegistry(t, cfg, Hooks{})
	runner := hostcmd.NewRunner()
	req := hostcmd.Request{
		Launch:     lycexec.HostLaunch("sealed pty admission test"),
		ProjectDir: t.TempDir(),
		Stages:     []lycexec.Stage{{Name: "sh", Args: []string{"-c", "sleep 30"}}},
	}

	sealed, err := reg.Terminal.startPTY(t.Context(), "s1", "", "p1", req, runner, lycexec.WinSize{}, confine.SpawnFacts{}, true)
	testutil.FailErr(t, "start sealed PTY", err)
	defer func() { _, _ = reg.Terminal.ClosePTY("s1", sealed) }()

	if _, err := reg.Terminal.startPTY(t.Context(), "s1", "", "p1", req, runner, lycexec.WinSize{}, confine.SpawnFacts{}, true); !errors.Is(err, ErrAwaitedCapReached) {
		t.Fatalf("second sealed PTY error = %v want %v", err, ErrAwaitedCapReached)
	}
	visible, err := reg.Terminal.StartPTY(t.Context(), "s1", "", "p1", req, runner, lycexec.WinSize{}, confine.SpawnFacts{})
	testutil.FailErr(t, "start visible PTY", err)
	defer func() { _, _ = reg.Terminal.ClosePTY("s1", visible) }()

	reg.jobs.mu.Lock()
	awaited := reg.jobs.countRunningAwaitedLocked("s1")
	background := reg.jobs.countRunningBackgroundLocked("s1")
	reg.jobs.mu.Unlock()
	if got := awaited; got != 1 {
		t.Fatalf("awaited count = %d want 1", got)
	}
	if got := background; got != 1 {
		t.Fatalf("background count = %d want 1", got)
	}
}
