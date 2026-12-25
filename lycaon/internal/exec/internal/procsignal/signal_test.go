//go:build darwin || linux

package osprocess

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
)

func TestIncarnationAliveRequiresMatchingStart(t *testing.T) {
	self, ok := IncarnationOf(os.Getpid())
	if !ok {
		t.Fatal("failed to read current process incarnation")
	}
	if !self.Alive() {
		t.Fatal("current process incarnation reported dead")
	}
	for _, invalid := range []Incarnation{
		{},
		{PID: 0, Start: self.Start},
		{PID: -self.PID, Start: self.Start},
		{PID: self.PID, Start: 0},
		{PID: self.PID, Start: -1},
		{PID: self.PID, Start: self.Start + 1},
		{PID: 999999999, Start: self.Start},
	} {
		if invalid.Alive() {
			t.Fatalf("invalid incarnation %+v reported alive", invalid)
		}
	}
}

func TestSignalVerifiesIncarnationBeforeDelivery(t *testing.T) {
	cmd := exec.Command("cat")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	defer func() { _ = stdin.Close() }()
	if err := cmd.Start(); err != nil {
		t.Fatalf("start cat: %v", err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()

	inc, ok := IncarnationOf(cmd.Process.Pid)
	if !ok {
		t.Fatalf("incarnation of %d unavailable", cmd.Process.Pid)
	}

	for target, want := range map[Incarnation]error{
		{}:                                   syscall.EINVAL,
		{PID: 0, Start: inc.Start}:           syscall.EINVAL,
		{PID: inc.PID, Start: 0}:             syscall.EINVAL,
		{PID: inc.PID, Start: inc.Start + 1}: os.ErrProcessDone,
	} {
		for name, send := range map[string]func(Incarnation, syscall.Signal) error{"Signal": Signal, "SignalGroup": SignalGroup} {
			if err := send(target, syscall.SIGKILL); !errors.Is(err, want) {
				t.Fatalf("%s(%+v) = %v, want %v", name, target, err, want)
			}
		}
	}
	if !inc.Alive() {
		t.Fatal("mismatched Signal killed live target")
	}

	if err := Signal(inc, syscall.SIGKILL); err != nil {
		t.Fatalf("Signal(%+v, SIGKILL): %v", inc, err)
	}
	_ = cmd.Wait()

	if inc.Alive() {
		t.Fatalf("reaped incarnation %+v reported alive", inc)
	}
	if err := Signal(inc, 0); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("Signal on reaped incarnation = %v, want os.ErrProcessDone", err)
	}
}

// Only a proven end is an answer about the process; a failed look at it is not.
func TestSignalSaysProcessDoneOnlyOnProof(t *testing.T) {
	inc := Incarnation{PID: 7, Start: 1}
	for phase, want := range map[Phase]error{
		PhaseGone: os.ErrProcessDone, PhaseUnknown: ErrUnidentified,
		PhaseRunning: nil, PhaseStopped: nil, PhaseExited: nil,
	} {
		if got := inc.refusal(phase); !errors.Is(got, want) {
			t.Errorf("a process found in phase %d is refused with %v, want %v", phase, got, want)
		}
		if got := (Incarnation{PID: 7}).refusal(phase); !errors.Is(got, syscall.EINVAL) {
			t.Errorf("a process without a start time is refused with %v in phase %d", got, phase)
		}
	}
}

func TestSignalGroupRequiresLiveVerifiedLeader(t *testing.T) {
	cmd := exec.Command("cat")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	defer func() { _ = stdin.Close() }()
	if err := cmd.Start(); err != nil {
		t.Fatalf("start group leader: %v", err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()

	leader, ok := IncarnationOf(cmd.Process.Pid)
	if !ok {
		t.Fatalf("incarnation of leader %d unavailable", cmd.Process.Pid)
	}

	mismatched := Incarnation{PID: leader.PID, Start: leader.Start + 1}
	if err := SignalGroup(mismatched, syscall.SIGKILL); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("SignalGroup(%+v) = %v, want os.ErrProcessDone", mismatched, err)
	}
	if !leader.Alive() {
		t.Fatal("mismatched SignalGroup killed live leader")
	}

	if err := SignalGroup(leader, syscall.SIGKILL); err != nil {
		t.Fatalf("SignalGroup(%+v, SIGKILL): %v", leader, err)
	}
	_ = cmd.Wait()

	if err := SignalGroup(leader, 0); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("SignalGroup on reaped leader = %v, want os.ErrProcessDone", err)
	}
}
