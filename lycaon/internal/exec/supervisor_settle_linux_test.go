//go:build linux

package exec

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A supervisor ends its command's programs whatever makes it end, and tells an
// engine that still listens that none is left.
func TestSupervisorSettlesItsTree(t *testing.T) {
	t.Parallel()
	type started struct {
		cmd     *exec.Cmd
		stdin   io.Closer
		cleanup func()
	}
	send := func(t *testing.T, run started, sig syscall.Signal) {
		testutil.FailErr(t, "signal the supervisor", run.cmd.Process.Signal(sig))
	}
	const ignoresTerm = `sh -c 'trap "" TERM; echo $$; exec sleep 30' & `
	for name, test := range map[string]struct {
		rest string
		end  func(*testing.T, started)
		// deaf marks an engine that is gone.
		deaf bool
	}{
		"its command finishes": {rest: "read -r _", end: func(t *testing.T, run started) {
			testutil.FailErr(t, "let the command finish", run.stdin.Close())
		}},
		"it is asked to end":        {rest: "wait", end: func(t *testing.T, run started) { send(t, run, syscall.SIGTERM) }},
		"it is told to end at once": {rest: "wait", end: func(t *testing.T, run started) { send(t, run, syscall.SIGUSR2) }},
		"it is asked, then told": {rest: "wait", end: func(t *testing.T, run started) {
			send(t, run, syscall.SIGTERM)
			send(t, run, syscall.SIGUSR2)
		}},
		"the engine disappears": {rest: "wait", end: func(_ *testing.T, run started) { run.cleanup() }, deaf: true},
		"the engine disappears after it asked": {rest: "wait", end: func(t *testing.T, run started) {
			send(t, run, syscall.SIGTERM)
			run.cleanup()
		}, deaf: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cmd, cleanup, err := superviseCommand(exec.Command("sh", "-c", ignoresTerm+test.rest), func() {}, ProcessPriorityNormal)
			testutil.FailErr(t, "supervise", err)
			defer cleanup()
			stdin, err := cmd.StdinPipe()
			testutil.FailErr(t, "pipe the command's input", err)
			out, err := cmd.StdoutPipe()
			testutil.FailErr(t, "pipe the command's output", err)
			testutil.FailErr(t, "start supervisor", cmd.Start())
			_, end, err := supervisorLaunch(cmd)
			testutil.FailErr(t, "launch", err)
			lines := bufio.NewScanner(out)
			if !lines.Scan() {
				t.Fatal("the command started no program")
			}
			pid, err := strconv.Atoi(lines.Text())
			testutil.FailErr(t, "read the program's pid", err)
			test.end(t, started{cmd: cmd, stdin: stdin, cleanup: cleanup})
			if !test.deaf {
				_, left := end(nil)
				testutil.FailErr(t, "the supervisor's last report", left)
			}
			_ = cmd.Wait()
			waitForProcessGone(t, pid)
		})
	}
}

func TestSupervisorExitPreservesThePrimaryStatus(t *testing.T) {
	exited := exec.Command("sh", "-c", "exit 3").Run()
	killed := exec.Command("sh", "-c", "kill -KILL $$").Run()
	cases := []struct {
		name   string
		result error
		code   int
		sig    syscall.Signal
	}{
		{"success", nil, 0, 0},
		{"exit status", exited, 3, 0},
		{"killed by a signal", killed, 128 + int(syscall.SIGKILL), syscall.SIGKILL},
		{"wait failure", errors.New("wait failed"), 125, 0},
	}
	for _, tc := range cases {
		if code, sig := supervisorExit(tc.result); code != tc.code || sig != tc.sig {
			t.Errorf("%s: exit = %d/%v, want %d/%v", tc.name, code, sig, tc.code, tc.sig)
		}
	}
}

func TestParseSupervisorTargetRequiresDescriptorLayoutAndCommand(t *testing.T) {
	target, ok := parseSupervisorTarget([]string{"11", string(ProcessPriorityBelowNormal), "/bin/sh", "sh", "-c", "true"})
	if !ok || target.descriptors != "11" || target.priority != ProcessPriorityBelowNormal || target.path != "/bin/sh" ||
		strings.Join(target.args, " ") != "sh -c true" {
		t.Fatalf("target = %+v/%v", target, ok)
	}
	for _, args := range [][]string{{"0", "", "/bin/sh"}, {"x", "", "/bin/sh", "sh"}, {"-1", "", "/bin/sh", "sh"}} {
		if _, ok := parseSupervisorTarget(args); ok {
			t.Errorf("accepted malformed supervisor arguments %q", args)
		}
	}
	read, write, err := os.Pipe()
	testutil.FailErr(t, "open non-terminal pipe", err)
	defer func() { _ = read.Close(); _ = write.Close() }()
	if attr := foregroundTerminal(int(read.Fd()), 0); attr != nil {
		t.Fatalf("non-terminal fd produced %+v", attr)
	}
	holder := exec.Command("sleep", "30")
	main, err := startWithPTY(holder, WinSize{Cols: 80, Rows: 24})
	testutil.FailErr(t, "start pty session leader", err)
	defer func() { _ = main.Close(); _ = holder.Process.Kill(); _ = holder.Wait() }()
	fd := int(main.Fd())
	if attr := foregroundTerminal(fd, os.Getpid()); attr != nil {
		t.Fatalf("foreign session terminal produced %+v", attr)
	}
	attr := foregroundTerminal(fd, holder.Process.Pid)
	if attr == nil || !attr.Foreground || attr.Ctty != fd {
		t.Fatalf("controlling session terminal attr = %+v, want Foreground with Ctty %d", attr, fd)
	}
}

func TestSupervisorLaunchReportReachesTheParent(t *testing.T) {
	const missing = "/nonexistent/supervised-target"
	launch := func(t *testing.T, started error, report bool) error {
		t.Helper()
		read, status, err := os.Pipe()
		testutil.FailErr(t, "open startup status pipe", err)
		cmd := &exec.Cmd{Args: []string{"engine", supervisorCommand, "", "", missing}, ExtraFiles: []*os.File{status}}
		supervisorStarts.Store(cmd, supervisorStart{read: read, write: status, target: missing})
		if report {
			testutil.FailErr(t, "report launch", reportLaunch(json.NewEncoder(status), started))
		}
		_, _, err = supervisorLaunch(cmd)
		_ = read.Close()
		if reportLaunch(json.NewEncoder(status), started) == nil {
			t.Fatal("a report that nobody can read claimed delivery")
		}
		return err
	}
	notFound := startSupervisorTarget(&exec.Cmd{Path: missing, Args: []string{"target"}}, ProcessPriorityNormal)
	var pathErr *os.PathError
	if err := launch(t, notFound, true); !errors.As(err, &pathErr) || pathErr.Path != missing || !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("missing target startup = %v, want the exec ENOENT for %s", err, missing)
	}
	if err := launch(t, errors.New("no errno"), true); !errors.Is(err, syscall.EIO) {
		t.Fatalf("errno-less startup failure = %v, want EIO", err)
	}
	if err := launch(t, nil, true); err != nil {
		t.Fatalf("started target reported %v", err)
	}
	if err := launch(t, nil, false); err == nil {
		t.Fatal("a supervisor that never reported was treated as started")
	}
}

// A supervisor's report may name only some of the programs that it left, so the
// companion goes on looking after every incomplete one.
func TestTheCompanionForgetsASupervisorOnlyWithACompleteReport(t *testing.T) {
	for name, left := range map[string]error{
		"it left nobody":         nil,
		"it named a program":     &unended{cause: syscall.EPERM, programs: []osprocess.Incarnation{{PID: os.Getpid(), Start: 1}}},
		"it could not name them": &unended{cause: syscall.EMFILE},
		"it sent no report":      io.EOF,
	} {
		t.Run(name, func(t *testing.T) {
			raw, err := newRunGuard(ProcessPriorityNormal)
			testutil.FailErr(t, "newRunGuard", err)
			guard, forgotten := raw.(*unixGuard), false
			guard.supervised, guard.reaped, guard.launchLeft = true, true, left
			guard.untrack = func() { forgotten = true }
			if err := guard.release(); errors.Is(err, ErrStopIncomplete) != (left != nil) || forgotten != (left == nil) {
				t.Errorf("the release returned %v and the companion forgot the supervisor: %t", err, forgotten)
			}
		})
	}
}

func TestTheLifetimePipeTellsAnAnswerFromALoss(t *testing.T) {
	for _, answers := range []bool{true, false} {
		read, write, err := os.Pipe()
		testutil.FailErr(t, "open lifetime pipe", err)
		taken, gone := watchEngine(read)
		runtime.Gosched()
		select {
		case <-taken:
			t.Fatal("reported an answer that the engine did not give")
		case <-gone:
			t.Fatal("reported engine loss while the engine held the pipe")
		default:
		}
		if answers {
			_, err := write.Write([]byte{1})
			testutil.FailErr(t, "answer", err)
		}
		_ = write.Close()
		select {
		case <-taken:
			if !answers {
				t.Error("an engine that is gone reads as an answer")
			}
		case <-gone:
			if answers {
				t.Error("an answer reads as an engine that is gone")
			}
		case <-t.Context().Done():
			t.Fatal("the supervisor learned nothing")
		}
	}
}

func TestStartSupervisorTargetAppliesTheRequestedPriority(t *testing.T) {
	inherited, err := osprocess.Nice(os.Getpid())
	testutil.FailErr(t, "read inherited priority", err)
	for priority, want := range map[ProcessPriority]int{
		ProcessPriorityNormal:      inherited,
		ProcessPriorityBelowNormal: max(inherited, DefaultBelowNormalNice),
	} {
		cmd := exec.Command("sleep", "30")
		started := make(chan error, 1)
		go func() {
			// The renice applies to this thread, which exits with the goroutine.
			runtime.LockOSThread()
			started <- startSupervisorTarget(cmd, priority)
		}()
		testutil.FailErr(t, "start supervised target", <-started)
		nice, err := osprocess.Nice(cmd.Process.Pid)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		testutil.FailErr(t, "read target priority", err)
		if nice != want {
			t.Errorf("%q target nice = %d, want %d", priority, nice, want)
		}
	}
}

func TestSignalSupervisorRefusesAReplacedProcess(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	testutil.FailErr(t, "start signal target", cmd.Start())
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	start, alive := osprocess.StartTime(cmd.Process.Pid)
	if !alive {
		t.Fatal("signal target exited early")
	}
	if signalSupervisor(cmd.Process.Pid, start+1, false) {
		t.Fatal("signalled a process whose start time no longer matches")
	}
	if !signalSupervisor(cmd.Process.Pid, start, false) {
		t.Fatal("did not signal the recorded supervisor")
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("terminated supervisor exited cleanly")
	}
}
