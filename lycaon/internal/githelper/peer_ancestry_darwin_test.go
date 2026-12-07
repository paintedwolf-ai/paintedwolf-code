package githelper

import (
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPeerKernelFactsAndAncestry(t *testing.T) {
	parent, err := parentProcess(os.Getpid())
	testutil.FailErr(t, "parent process", err)
	if parent != os.Getppid() {
		t.Fatalf("parent process = %d, want %d", parent, os.Getppid())
	}
	exe, err := processExecutable(os.Getpid())
	testutil.FailErr(t, "process executable", err)
	self, err := os.Executable()
	testutil.FailErr(t, "resolve test binary", err)
	if !sameFile(exe, self) {
		t.Fatalf("executable = %q, want %q", exe, self)
	}
	if _, err := parentProcess(1 << 22); err == nil {
		t.Fatal("absent process had a parent")
	}

	// PID reuse changes start time and must refuse ancestry match.
	parentStart, ok := osprocess.StartTime(parent)
	if !ok {
		t.Fatal("missing parent start time")
	}
	parentExe, err := processExecutable(parent)
	testutil.FailErr(t, "parent executable", err)
	if err := descendsFromServedGit(os.Getpid(), parentExe, ServedProcess{PID: parent, Start: parentStart}); err != nil {
		t.Fatalf("matching parent ancestry failed: %v", err)
	}
	if err := descendsFromServedGit(os.Getpid(), parentExe, ServedProcess{PID: parent, Start: parentStart + 1}); err == nil {
		t.Fatal("mismatched start time was accepted as the served process")
	}
}
