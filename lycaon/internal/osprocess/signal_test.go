//go:build darwin || linux

package osprocess

import (
	"bufio"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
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

	for _, invalid := range []Incarnation{
		{},
		{PID: 0, Start: inc.Start},
		{PID: inc.PID, Start: 0},
		{PID: inc.PID, Start: inc.Start + 1},
	} {
		if err := Signal(invalid, syscall.SIGKILL); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("Signal(%+v) = %v, want ESRCH", invalid, err)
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
	if err := Signal(inc, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("Signal on reaped incarnation = %v, want ESRCH", err)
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
	if err := SignalGroup(mismatched, syscall.SIGKILL); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("SignalGroup(%+v) = %v, want ESRCH", mismatched, err)
	}
	if !leader.Alive() {
		t.Fatal("mismatched SignalGroup killed live leader")
	}

	if err := SignalGroup(leader, syscall.SIGKILL); err != nil {
		t.Fatalf("SignalGroup(%+v, SIGKILL): %v", leader, err)
	}
	_ = cmd.Wait()

	if err := SignalGroup(leader, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("SignalGroup on reaped leader = %v, want ESRCH", err)
	}
}

func TestRefusedSignalIsNeverDelivered(t *testing.T) {
	spawnTrap := func(t *testing.T, setsid bool) (*exec.Cmd, io.WriteCloser, *bufio.Scanner, Incarnation) {
		t.Helper()
		cmd := exec.Command("sh", "-c", `trap 'echo SIGNALED; exit 42' USR1; echo READY; read _; exit 0`)
		if setsid {
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		}
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatalf("stdin pipe: %v", err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatalf("stdout pipe: %v", err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatalf("start trap shell: %v", err)
		}
		t.Cleanup(func() {
			_ = stdin.Close()
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
		scanner := bufio.NewScanner(stdout)
		if !scanner.Scan() || strings.TrimSpace(scanner.Text()) != "READY" {
			t.Fatalf("trap shell did not signal readiness: %q (%v)", scanner.Text(), scanner.Err())
		}
		inc, ok := IncarnationOf(cmd.Process.Pid)
		if !ok {
			t.Fatalf("incarnation of %d unavailable", cmd.Process.Pid)
		}
		return cmd, stdin, scanner, inc
	}

	// Refused Signal and SignalGroup must not deliver SIGUSR1.
	cmd, stdin, scanner, inc := spawnTrap(t, true)
	mismatched := Incarnation{PID: inc.PID, Start: inc.Start + 1}
	if err := Signal(mismatched, syscall.SIGUSR1); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("Signal(mismatched, SIGUSR1) = %v, want ESRCH", err)
	}
	if err := SignalGroup(mismatched, syscall.SIGUSR1); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("SignalGroup(mismatched, SIGUSR1) = %v, want ESRCH", err)
	}
	_ = stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("target exited abnormally after refused signals: %v", err)
	}
	for scanner.Scan() {
		if strings.Contains(scanner.Text(), "SIGNALED") {
			t.Fatalf("refused signal was delivered to target: %q", scanner.Text())
		}
	}

	// Positive control: verified Signal delivers SIGUSR1.
	cmdPos, stdinPos, scannerPos, incPos := spawnTrap(t, false)
	if err := Signal(incPos, syscall.SIGUSR1); err != nil {
		t.Fatalf("Signal(verified, SIGUSR1) = %v", err)
	}
	_ = stdinPos.Close()
	sawSignaled := false
	for scannerPos.Scan() {
		if strings.TrimSpace(scannerPos.Text()) == "SIGNALED" {
			sawSignaled = true
		}
	}
	_ = cmdPos.Wait()
	if !sawSignaled {
		t.Fatal("verified Signal did not deliver SIGUSR1 to target")
	}
}

func TestSignalGroupReachesEveryMember(t *testing.T) {
	// Leader spawns a child in the same process group; both trap SIGUSR1 and report delivery.
	// Leader waits on child before exiting so neither member lingers as an unreaped zombie.
	script := `exec 3<&0
sh -c 'trap "echo MEMBER_SIGNALED; exit 0" USR1; echo "MEMBER_READY $$"; read _ <&3; exit 0' &
child=$!
trap 'echo LEADER_SIGNALED; wait "$child"; exit 0' USR1
wait "$child"`
	cmd := exec.Command("sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	defer func() { _ = stdin.Close() }()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start group leader: %v", err)
	}
	var member Incarnation
	defer func() {
		if cmd.ProcessState == nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
		}
		if member.PID > 0 && member.Alive() {
			_ = Signal(member, syscall.SIGKILL)
		}
	}()

	reader := bufio.NewReader(stdout)
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read member readiness: %v", err)
	}
	fields := strings.Fields(line)
	if len(fields) != 2 || fields[0] != "MEMBER_READY" {
		t.Fatalf("unexpected readiness line %q", line)
	}
	memberPID, err := strconv.Atoi(fields[1])
	if err != nil || memberPID <= 0 {
		t.Fatalf("invalid member pid %q: %v", line, err)
	}
	leader, ok := IncarnationOf(cmd.Process.Pid)
	if !ok || !leader.Alive() {
		t.Fatalf("leader incarnation unavailable or dead: %+v", leader)
	}
	member, ok = IncarnationOf(memberPID)
	if !ok || !member.Alive() {
		t.Fatalf("member incarnation %d unavailable or dead: %+v", memberPID, member)
	}

	// Mismatched group signal must be refused and leave every member alive.
	if err := SignalGroup(Incarnation{PID: leader.PID, Start: leader.Start + 1}, syscall.SIGUSR1); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("mismatched SignalGroup = %v, want ESRCH", err)
	}
	if !leader.Alive() || !member.Alive() {
		t.Fatalf("mismatched SignalGroup harmed group: leaderAlive=%v memberAlive=%v", leader.Alive(), member.Alive())
	}

	if err := SignalGroup(leader, syscall.SIGUSR1); err != nil {
		t.Fatalf("SignalGroup(%+v, SIGUSR1): %v", leader, err)
	}
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read group output: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("group leader exited abnormally: %v (output=%q)", err, string(rest))
	}
	output := string(rest)
	if !strings.Contains(output, "LEADER_SIGNALED") || !strings.Contains(output, "MEMBER_SIGNALED") {
		t.Fatalf("group signal did not reach every member: output=%q", output)
	}
	if leader.Alive() || member.Alive() {
		t.Fatalf("group member survived SignalGroup: leaderAlive=%v memberAlive=%v", leader.Alive(), member.Alive())
	}
}
