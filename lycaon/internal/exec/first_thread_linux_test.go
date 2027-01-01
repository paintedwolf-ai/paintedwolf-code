//go:build linux

package exec

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/exec/internal/procsignal"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

const firstThreadEndsEnv = "PW_TEST_FIRST_THREAD_ENDS"

// Variables are initialized on the program's first thread.
var _ = endFirstThread()

// endFirstThread turns a re-executed test binary into a program that ignores the
// request to exit and works on after its first thread has ended.
func endFirstThread() bool {
	if os.Getenv(firstThreadEndsEnv) == "" {
		return false
	}
	signal.Ignore(syscall.SIGTERM)
	go func() {
		for {
			time.Sleep(time.Millisecond)
		}
	}()
	_, _, _ = syscall.Syscall(syscall.SYS_EXIT, 0, 0, 0)
	return true
}

func firstThreadEnded(pid int) bool {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	record, err := osprocess.ParseLinuxStat(raw)
	return err == nil && record.State == 'Z' && record.Threads > 1
}

// The kernel shows a program by its first thread. One that has only lost that
// thread is still at work, and every end has to reach it.
func TestAProgramIsEndedAfterItsFirstThread(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	testutil.FailErr(t, "find the program", err)
	for name, end := range map[string]func(t *testing.T, supervisor *exec.Cmd, loseEngine func()){
		"a stop": func(t *testing.T, supervisor *exec.Cmd, _ func()) {
			testutil.FailErr(t, "ask the supervisor", supervisor.Process.Signal(syscall.SIGTERM))
		},
		"a hard stop": func(t *testing.T, supervisor *exec.Cmd, _ func()) {
			testutil.FailErr(t, "tell the supervisor", supervisor.Process.Signal(syscall.SIGUSR2))
		},
		"the loss of the engine": func(_ *testing.T, _ *exec.Cmd, loseEngine func()) { loseEngine() },
		"its record":             nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command("sh", "-c", firstThreadEndsEnv+`=1 "$PROGRAM" & echo $!; wait`)
			cmd.Env = append(os.Environ(), "PROGRAM="+self)
			cleanup := func() {}
			if end != nil {
				supervised, release, err := superviseCommand(cmd, func() {}, ProcessPriorityNormal)
				testutil.FailErr(t, "supervise", err)
				cmd, cleanup = supervised, release
			}
			t.Cleanup(cleanup)
			out, err := cmd.StdoutPipe()
			testutil.FailErr(t, "pipe the command's output", err)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			testutil.FailErr(t, "start", cmd.Start())
			if end != nil {
				_, _, err := supervisorLaunch(cmd)
				testutil.FailErr(t, "launch", err)
			}
			first, known := osprocess.IncarnationOf(cmd.Process.Pid)
			lines := bufio.NewScanner(out)
			if !known || !lines.Scan() {
				t.Fatal("the command started no program")
			}
			pid, err := strconv.Atoi(lines.Text())
			testutil.FailErr(t, "read the program's pid", err)
			testutil.WaitFor(t, "the program's first thread ends", func() bool { return firstThreadEnded(pid) })
			program, known := osprocess.IncarnationOf(pid)
			if !known {
				t.Fatal("the program ended with its first thread")
			}
			waited := make(chan struct{})
			go func() { _ = cmd.Wait(); close(waited) }()
			t.Cleanup(func() { _ = procsignal.Signal(program, syscall.SIGKILL); <-waited })

			if end != nil {
				end(t, cmd, cleanup)
			} else {
				testutil.FailErr(t, "end by the record", EndRecorded(first))
			}
			waitForProcessGone(t, pid)
		})
	}
}
