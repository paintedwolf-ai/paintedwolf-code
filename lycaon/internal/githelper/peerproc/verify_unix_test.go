//go:build linux || darwin

package peerproc

import (
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/osprocess"
)

func TestVerifyPositiveAndNegativeControls(t *testing.T) {
	self := os.Getpid()
	selfExe, err := processExecutable(self)
	if err != nil {
		t.Fatalf("processExecutable(self): %v", err)
	}
	parent, err := parentProcess(self)
	if err != nil {
		t.Fatalf("parentProcess(self): %v", err)
	}
	if want := os.Getppid(); parent != want {
		t.Fatalf("parent process = %d, want %d", parent, want)
	}
	executable, err := os.Executable()
	if err != nil || !sameFile(selfExe, executable) {
		t.Fatalf("test executable = %q, want %q (err=%v)", selfExe, executable, err)
	}
	if _, err := parentProcess(1 << 30); err == nil {
		t.Fatal("absent process had a parent")
	}
	parentExe, err := processExecutable(parent)
	if err != nil {
		t.Fatalf("parent executable unreadable (%v)", err)
	}
	parentStart, ok := osprocess.StartTime(parent)
	if !ok {
		t.Fatalf("parent StartTime unavailable")
	}

	// Positive: self running selfExe descends from parent running parentExe.
	if err := Verify(self, parent, parentStart, selfExe, parentExe); err != nil {
		t.Fatalf("positive Verify failed: %v", err)
	}

	// Negative control: wrong served start time (PID reuse).
	if err := Verify(self, parent, parentStart+1, selfExe, parentExe); err == nil {
		t.Fatal("mismatched servedStart must fail closed")
	}

	// Negative control: wrong helper executable.
	if err := Verify(self, parent, parentStart, "/bin/false", parentExe); err == nil {
		t.Fatal("mismatched helper executable must fail closed")
	}

	// Negative control: wrong git binary.
	if err := Verify(self, parent, parentStart, selfExe, "/bin/false"); err == nil {
		t.Fatal("mismatched git binary must fail closed")
	}

	// Negative control: invalid PID.
	if err := Verify(0, parent, parentStart, selfExe, parentExe); err == nil {
		t.Fatal("zero peer PID must fail closed")
	}
}
