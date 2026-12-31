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
	"time"
)

func assertCatRoundTrip(t *testing.T, stdin io.Writer, stdout *bufio.Reader, payload string) {
	t.Helper()
	if _, err := io.WriteString(stdin, payload+"\n"); err != nil {
		t.Fatalf("write round-trip payload: %v", err)
	}
	type result struct {
		line string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		line, err := stdout.ReadString('\n')
		ch <- result{line: line, err: err}
	}()
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("read round-trip reply: %v", res.err)
		}
		if strings.TrimSpace(res.line) != payload {
			t.Fatalf("round-trip reply = %q, want %q", res.line, payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cat round-trip reply after refused signal")
	}
}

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
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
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
	assertCatRoundTrip(t, stdin, bufio.NewReader(stdout), "signal-still-alive")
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
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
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
	assertCatRoundTrip(t, stdin, bufio.NewReader(stdout), "group-still-alive")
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
	for scanner.Scan() {
		if strings.Contains(scanner.Text(), "SIGNALED") {
			t.Fatalf("refused signal was delivered to target: %q", scanner.Text())
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan refused-signal stdout: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("target exited abnormally after refused signals: %v", err)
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
	if err := scannerPos.Err(); err != nil {
		t.Fatalf("scan positive-control stdout: %v", err)
	}
	_ = cmdPos.Wait()
	if !sawSignaled {
		t.Fatal("verified Signal did not deliver SIGUSR1 to target")
	}
}

func TestSignalGroupReachesEveryMember(t *testing.T) {
	// Leader spawns a child in the same process group; both install SIGUSR1 traps
	// and announce readiness before any signal is sent.
	script := `exec 3<&0
sh -c 'trap "echo MEMBER_SIGNALED; exit 0" USR1; echo "MEMBER_READY $$"; read line <&3; echo "MEMBER_ACK $line"; read _ <&3; exit 0' &
child=$!
trap 'echo LEADER_SIGNALED; wait "$child"; exit 0' USR1
echo "LEADER_READY"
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
	killGroup := func() {
		if cmd.ProcessState == nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
		}
		if member.PID > 0 && member.Alive() {
			_ = Signal(member, syscall.SIGKILL)
		}
	}
	defer killGroup()

	type lineMsg struct {
		line string
		err  error
	}
	lines := make(chan lineMsg, 16)
	go func() {
		reader := bufio.NewReader(stdout)
		for {
			line, rErr := reader.ReadString('\n')
			if line != "" {
				lines <- lineMsg{line: line}
			}
			if rErr != nil {
				if !errors.Is(rErr, io.EOF) {
					lines <- lineMsg{err: rErr}
				}
				close(lines)
				return
			}
		}
	}()

	nextLine := func(label string) string {
		t.Helper()
		select {
		case msg, ok := <-lines:
			if !ok {
				t.Fatalf("%s: stdout closed early", label)
			}
			if msg.err != nil {
				t.Fatalf("%s: %v", label, msg.err)
			}
			return strings.TrimSpace(msg.line)
		case <-time.After(5 * time.Second):
			killGroup()
			t.Fatalf("%s: timed out waiting for group output", label)
			return ""
		}
	}

	var memberPID int
	leaderReady := false
	for !leaderReady || memberPID == 0 {
		line := nextLine("read readiness")
		switch {
		case line == "LEADER_READY":
			leaderReady = true
		case strings.HasPrefix(line, "MEMBER_READY "):
			fields := strings.Fields(line)
			if len(fields) != 2 {
				t.Fatalf("unexpected readiness line %q", line)
			}
			pid, parseErr := strconv.Atoi(fields[1])
			if parseErr != nil || pid <= 0 {
				t.Fatalf("invalid member pid %q: %v", line, parseErr)
			}
			memberPID = pid
		default:
			t.Fatalf("unexpected line before readiness: %q", line)
		}
	}

	leader, ok := IncarnationOf(cmd.Process.Pid)
	if !ok || !leader.Alive() {
		t.Fatalf("leader incarnation unavailable or dead: %+v", leader)
	}
	member, ok = IncarnationOf(memberPID)
	if !ok || !member.Alive() {
		t.Fatalf("member incarnation %d unavailable or dead: %+v", memberPID, member)
	}

	// Mismatched group signal must be refused; prove with a round-trip ack that
	// neither leader nor member was signaled.
	if err := SignalGroup(Incarnation{PID: leader.PID, Start: leader.Start + 1}, syscall.SIGUSR1); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("mismatched SignalGroup = %v, want ESRCH", err)
	}
	if _, err := io.WriteString(stdin, "PING\n"); err != nil {
		t.Fatalf("write refusal ack ping: %v", err)
	}
	if ack := nextLine("read refusal ack"); ack != "MEMBER_ACK PING" {
		t.Fatalf("after refused SignalGroup got %q, want MEMBER_ACK PING", ack)
	}
	if !leader.Alive() || !member.Alive() {
		t.Fatalf("mismatched SignalGroup harmed group: leaderAlive=%v memberAlive=%v", leader.Alive(), member.Alive())
	}

	if err := SignalGroup(leader, syscall.SIGUSR1); err != nil {
		t.Fatalf("SignalGroup(%+v, SIGUSR1): %v", leader, err)
	}

	var drained []string
	deadline := time.After(5 * time.Second)
	for {
		select {
		case msg, ok := <-lines:
			if !ok {
				goto doneReading
			}
			if msg.err != nil {
				t.Fatalf("read group output: %v", msg.err)
			}
			drained = append(drained, strings.TrimSpace(msg.line))
		case <-deadline:
			killGroup()
			t.Fatalf("timed out waiting for group members to exit after SignalGroup (output=%v)", drained)
		}
	}
doneReading:
	if err := cmd.Wait(); err != nil {
		t.Fatalf("group leader exited abnormally: %v (output=%v)", err, drained)
	}
	output := strings.Join(drained, "\n")
	if !strings.Contains(output, "LEADER_SIGNALED") || !strings.Contains(output, "MEMBER_SIGNALED") {
		t.Fatalf("group signal did not reach every member: output=%q", output)
	}
	if leader.Alive() || member.Alive() {
		t.Fatalf("group member survived SignalGroup: leaderAlive=%v memberAlive=%v", leader.Alive(), member.Alive())
	}
}
