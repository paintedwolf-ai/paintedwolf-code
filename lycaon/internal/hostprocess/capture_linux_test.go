//go:build linux

package hostprocess

import (
	"fmt"
	"os"
	"os/exec"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/testutil"
)

const unreadableFixtureEnv = "PW_TEST_UNREADABLE_PROCESS"

func TestUnreadableProcessFixture(t *testing.T) {
	if os.Getenv(unreadableFixtureEnv) == "" {
		return
	}
	testutil.FailErr(t, "become unreadable", unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0))
	fmt.Println("ready")
	_, _ = os.Stdin.Read(make([]byte, 1))
}

// A program of this user that shuts itself off, as a key agent does, may be the
// session's, so it is a gap. The same process is none once the launch named it
// as the sandbox's own.
func TestUnreadableProgramOfThisUserIsAGapUnlessTheSandboxRunsIt(t *testing.T) {
	line, err := lineage.Open("command:call_1", "session")
	testutil.FailErr(t, "open lineage", err)
	t.Cleanup(func() { _ = line.Close() })
	self, err := os.Executable()
	testutil.FailErr(t, "find test executable", err)
	shell := exec.Command("/bin/sh", "-c", `"$0" -test.run='^TestUnreadableProcessFixture$'; exit 0`, self)
	shell.Env = append(os.Environ(), unreadableFixtureEnv+"=1")
	shell.ExtraFiles = []*os.File{line.ChildFile()}
	input, err := shell.StdinPipe()
	testutil.FailErr(t, "open fixture input", err)
	output, err := shell.StdoutPipe()
	testutil.FailErr(t, "open fixture output", err)
	testutil.FailErr(t, "start shell", shell.Start())
	line.Started()
	t.Cleanup(func() { _ = input.Close(); _ = shell.Wait() })
	_, err = output.Read(make([]byte, 1))
	testutil.FailErr(t, "wait for the program", err)

	got, err := CaptureHost(t.Context(), "session")
	testutil.FailErr(t, "capture", err)
	program := 0
	for _, process := range got.Processes {
		if process.ParentPID == shell.Process.Pid && process.DescentUnknown {
			program = process.PID
		}
	}
	if program == 0 || got.OwnUnread != 1 || got.OwnListenersComplete {
		t.Fatalf("program %d, %d own unread, own listeners complete %t", program, got.OwnUnread, got.OwnListenersComplete)
	}
	line.RecordHelpers([]int{program})
	got, err = CaptureHost(t.Context(), "session")
	testutil.FailErr(t, "capture", err)
	if got.OwnUnread != 0 || !got.OwnListenersComplete {
		t.Fatalf("a helper left a gap: %d own unread, own listeners complete %t", got.OwnUnread, got.OwnListenersComplete)
	}
}
