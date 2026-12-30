package exec

import (
	"bufio"
	"context"
	"errors"
	"os"
	os_exec "os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPTYIsattyDifferential(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix openpty")
	}
	if _, err := os.Stat("/bin/test"); err != nil {
		t.Skip("/bin/test not available")
	}

	_, pipeCode, pipeErr := Run(context.Background(), "/bin/test", []string{"-t", "1"}, ExecOpts{Launch: HostLaunch("exec test"),
		Timeout:        5 * time.Second,
		MaxOutputBytes: 1024,
	})
	if pipeErr != nil && pipeCode == 0 {
		testutil.FailErr(t, "pipe test -t 1", pipeErr)
	}
	if pipeCode == 0 {
		t.Fatal("pipe path: test -t 1 unexpectedly saw a tty")
	}

	_, ptyCode, ptyErr := RunPTY(context.Background(), "/bin/test", []string{"-t", "1"}, PTYOpts{Launch: HostLaunch("pty test"),
		Timeout:        5 * time.Second,
		MaxOutputBytes: 1024,
	})
	testutil.FailErr(t, "pty test -t 1", ptyErr)
	if ptyCode != 0 {
		t.Fatalf("pty path: test -t 1 exit = %d, want 0 (tty)", ptyCode)
	}
}

func TestRunPTYCaptureCap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix openpty")
	}
	maxOut := 256
	out, code, err := RunPTY(context.Background(), "python3", []string{"-c", "import sys; sys.stdout.write('x' * 10000); sys.stdout.flush()"}, PTYOpts{Launch: HostLaunch("pty test"),
		Timeout:        10 * time.Second,
		MaxOutputBytes: maxOut,
	})
	if !errors.Is(err, ErrOutputTruncated) {
		t.Fatalf("err = %v, want ErrOutputTruncated (exit=%d outLen=%d)", err, code, len(out))
	}
	if len(out) > maxOut {
		t.Fatalf("captured %d bytes, cap %d", len(out), maxOut)
	}
}

func TestRunPTYTimeoutKillsProcessGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix openpty")
	}
	other := os_exec.Command("/bin/sh", "-c", "sleep 60")
	other.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	testutil.FailErr(t, "start unrelated process", other.Start())
	otherInc, ok := osprocess.IncarnationOf(other.Process.Pid)
	if !ok {
		t.Fatal("unrelated process incarnation unreadable")
	}
	t.Cleanup(func() {
		_ = osprocess.Signal(otherInc, syscall.SIGKILL)
		_ = other.Wait()
	})

	session, err := StartPTY(t.Context(), "/bin/sh", []string{
		"-c",
		`sleep 120 & child=$!; printf 'READY %s %s\n' "$$" "$child"; wait`,
	}, PTYOpts{
		Launch:         HostLaunch("pty test"),
		NoTimeout:      true,
		MaxOutputBytes: 4096,
	})
	testutil.FailErr(t, "StartPTY", err)

	type readyPIDs struct {
		leader int
		child  int
		err    error
	}
	readyCh := make(chan readyPIDs, 1)
	go func() {
		scanner := bufio.NewScanner(session)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			fields := strings.Fields(line)
			if len(fields) == 3 && fields[0] == "READY" {
				lpid, err1 := strconv.Atoi(fields[1])
				cpid, err2 := strconv.Atoi(fields[2])
				if err1 == nil && err2 == nil {
					readyCh <- readyPIDs{leader: lpid, child: cpid}
					return
				}
			}
		}
		readyCh <- readyPIDs{err: errors.New("pty closed before READY line")}
	}()

	var pids readyPIDs
	select {
	case pids = <-readyCh:
		testutil.FailErr(t, "read PTY readiness", pids.err)
	case <-time.After(10 * time.Second):
		_ = session.Close()
		t.Fatal("timed out waiting for PTY child readiness")
	}

	leaderInc, ok := osprocess.IncarnationOf(pids.leader)
	if !ok {
		_ = session.Close()
		t.Fatalf("leader incarnation %d unreadable", pids.leader)
	}
	childInc, ok := osprocess.IncarnationOf(pids.child)
	if !ok {
		_ = session.Close()
		t.Fatalf("descendant incarnation %d unreadable", pids.child)
	}
	t.Cleanup(func() {
		_ = osprocess.Signal(childInc, syscall.SIGKILL)
		_ = osprocess.Signal(leaderInc, syscall.SIGKILL)
	})
	if leaderInc.Ended() || childInc.Ended() {
		t.Fatalf("expected both leader (%d) and descendant (%d) alive before Kill", pids.leader, pids.child)
	}

	session.Kill()
	_ = session.Wait()
	_ = session.Close()

	waitEnded := func(inc osprocess.Incarnation) bool {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if inc.Ended() {
				return true
			}
			time.Sleep(20 * time.Millisecond)
		}
		return inc.Ended()
	}
	if !waitEnded(leaderInc) {
		t.Fatalf("PTY session leader %d still alive after Kill", pids.leader)
	}
	if !waitEnded(childInc) {
		t.Fatalf("PTY session descendant %d still alive after Kill", pids.child)
	}
	if otherInc.Ended() {
		t.Fatalf("unrelated process %d was killed by PTY Kill", other.Process.Pid)
	}
}

func TestRunPTYSanitizesEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix openpty")
	}
	script := filepath.Join(t.TempDir(), "env.sh")
	body := "#!/bin/sh\nprintf '%s' \"${LD_PRELOAD:-}|${GIT_TRACE:-}|${NODE_OPTIONS:-}|ok\"\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		testutil.FailErr(t, "write env.sh", err)
	}
	out, code, err := RunPTY(context.Background(), script, nil, PTYOpts{Launch: HostLaunch("pty test"),
		Timeout: 5 * time.Second,
		Env: []string{
			"PATH=" + os.Getenv("PATH"),
			"LD_PRELOAD=/tmp/evil.so",
			"GIT_TRACE=1",
			"NODE_OPTIONS=--require evil",
			"HOME=/tmp",
		},
		MaxOutputBytes: 4096,
	})
	testutil.FailErr(t, "RunPTY env sanitize", err)
	if code != 0 {
		t.Fatalf("exit = %d out=%q", code, out)
	}
	got := strings.TrimSpace(string(out))
	// Script prints empty slots for stripped keys, then ok.
	if got != "|||ok" && got != "|||ok\r" {
		t.Fatalf("env not sanitized under pty: %q", got)
	}
}

func TestRunPTYPipePathUntouched(t *testing.T) {
	// Non-interactive execution uses pipes.
	_, code, err := Run(context.Background(), "echo", []string{"pipe-path"}, ExecOpts{Launch: HostLaunch("exec test"),
		Timeout:        5 * time.Second,
		MaxOutputBytes: 1024,
	})
	testutil.FailErr(t, "Run echo", err)
	if code != 0 {
		t.Fatalf("exit = %d", code)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if _, err := os.Stat("/bin/test"); err != nil {
		return
	}
	_, code, _ = Run(context.Background(), "/bin/test", []string{"-t", "1"}, ExecOpts{Launch: HostLaunch("exec test"),
		Timeout: 5 * time.Second,
	})
	if code == 0 {
		t.Fatal("pipe Run unexpectedly has a tty after pty mode landed")
	}
}
