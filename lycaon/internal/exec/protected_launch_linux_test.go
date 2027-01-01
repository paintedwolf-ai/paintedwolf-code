//go:build linux

package exec

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/launchbroker"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

func protectedFacts() (userNamespaceFacts, error) {
	return userNamespaceFacts{owner: 0, nested: true, identity: true}, nil
}

func TestProtectedLaunchIsDecidedByNamespaceFacts(t *testing.T) {
	for name, facts := range map[string]userNamespaceFacts{
		"initial namespace":   {owner: 0, nested: false, identity: true},
		"caller-owned nested": {owner: 1000, nested: true, identity: true},
		"remapped nested":     {owner: 0, nested: true, identity: false},
	} {
		state := detectProtectedLaunch(func() (userNamespaceFacts, error) { return facts, nil }, "6")
		if state.protected || state.err != nil || state.broker != nil {
			t.Fatalf("%s treated as the protected launch: %+v", name, state)
		}
	}
	if state := detectProtectedLaunch(func() (userNamespaceFacts, error) { return userNamespaceFacts{}, errors.New("unreadable") }, ""); state.protected || state.err == nil {
		t.Fatalf("unreadable facts: %+v", state)
	}
}

func TestProtectedLaunchRefusesWithoutTheBootstrapsBroker(t *testing.T) {
	if state := detectProtectedLaunch(protectedFacts, ""); !state.protected || !errors.Is(state.err, ErrLaunchBrokerUnavailable) {
		t.Fatalf("missing broker: %+v", state)
	}
	pipe, write, err := os.Pipe()
	testutil.FailErr(t, "pipe", err)
	defer func() { _ = pipe.Close(); _ = write.Close() }()
	if state := detectProtectedLaunch(protectedFacts, strconv.Itoa(int(pipe.Fd()))); !errors.Is(state.err, ErrLaunchBrokerUnavailable) {
		t.Fatalf("a pipe accepted as the broker: %+v", state)
	}
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	testutil.FailErr(t, "socket pair", err)
	defer func() { _ = unix.Close(pair[0]); _ = unix.Close(pair[1]) }()
	state := detectProtectedLaunch(protectedFacts, strconv.Itoa(pair[0]))
	if os.Geteuid() != 0 && !errors.Is(state.err, ErrLaunchBrokerUnavailable) {
		t.Fatalf("a socket pair this process created accepted as the bootstrap's broker: %+v", state)
	}
	for _, named := range []string{"0", "2", "x", "-1"} {
		if state := detectProtectedLaunch(protectedFacts, named); !errors.Is(state.err, ErrLaunchBrokerUnavailable) {
			t.Fatalf("descriptor %q accepted: %+v", named, state)
		}
	}
}

func TestRelayedSupervisorsStaySupervised(t *testing.T) {
	supervised := &exec.Cmd{Args: []string{"/opt/painted-wolf-code/bin/pw", supervisorCommand, "", "normal", "/usr/bin/git", "git"}}
	relayed := &exec.Cmd{Args: append([]string{"/opt/painted-wolf-code/bin/pw", relayCommand}, supervised.Args[1:]...)}
	if !commandSupervisor(supervised) || !commandSupervisor(relayed) || relayedCommand(supervised) || !relayedCommand(relayed) {
		t.Fatal("relay and supervisor commands are not recognised")
	}
	if commandSupervisor(&exec.Cmd{Args: []string{"pw", relayCommand, "git"}}) {
		t.Fatal("a relay of something other than a supervisor counted as supervised")
	}
	for _, sig := range []os.Signal{unix.SIGTERM, unix.SIGUSR2, unix.SIGINT} {
		if !slices.Contains(relayedSignals, sig) {
			t.Fatalf("the relay does not forward %v, which the guard sends supervisors", sig)
		}
	}
}

func TestRelayedLaunchNamesItsTarget(t *testing.T) {
	relayed := &exec.Cmd{Path: "/opt/painted-wolf-code/bin/pw", Args: []string{"/opt/painted-wolf-code/bin/pw", relayCommand, "", "/usr/bin/git", "git", "status"}}
	if got := launchTarget(relayed); got != "/usr/bin/git" {
		t.Fatalf("relayed launch target = %q", got)
	}
}

func TestOutsideTheProtectedLaunchCommandsAreNotRelayed(t *testing.T) {
	cmd := &exec.Cmd{Path: "/bin/sh", Args: []string{"/bin/sh", supervisorCommand}}
	if protectedState().protected {
		t.Fatal("the exec suite must run outside a protected launch")
	}
	testutil.FailErr(t, "relay outside protection", relayThroughBroker(cmd))
	if relayedCommand(cmd) || len(cmd.ExtraFiles) != 0 {
		t.Fatalf("command relayed outside the protected launch: %q", cmd.Args)
	}
}

// Inside the protected launch every supervisor and every prepared command
// becomes a relay, a confinement helper's included; a missing broker refuses
// instead, and supervising a prepared command replaces its relay rather than
// nesting two.
func TestEveryLaunchIsRelayedInsideTheProtectedLaunch(t *testing.T) {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	testutil.FailErr(t, "socket pair", err)
	broker := os.NewFile(uintptr(pair[0]), "broker")
	defer func() { _ = broker.Close(); _ = unix.Close(pair[1]) }()
	state := protectedLaunch{protected: true, broker: broker}
	for name, target := range map[string][]string{
		"unconfined":         {"/usr/bin/git", "git", "status"},
		"confinement helper": {"/opt/painted-wolf-code/bin/pw", "--confine-helper", "--", "/usr/bin/git"},
	} {
		lifetime, status, err := os.Pipe()
		testutil.FailErr(t, "pipe", err)
		cmd := &exec.Cmd{Path: "/opt/painted-wolf-code/bin/pw", Args: append([]string{"/opt/painted-wolf-code/bin/pw", supervisorCommand, "", "normal"}, target...), ExtraFiles: []*os.File{lifetime, status}}
		testutil.FailErr(t, "relay "+name, relayThrough(cmd, state))
		if !relayedCommand(cmd) || cmd.Args[2] != supervisorCommand || cmd.ExtraFiles[len(cmd.ExtraFiles)-1] != broker {
			t.Fatalf("%s launch not relayed with the broker last: %q", name, cmd.Args)
		}
		extras, argv, ok := parseRelayTarget("/opt/painted-wolf-code/bin/pw", cmd.Args[2:])
		if !ok || extras != "11" || len(argv) < 2 || argv[1] != supervisorCommand {
			t.Fatalf("%s supervisor relay target = (%q, %q, %v)", name, extras, argv, ok)
		}
		_ = lifetime.Close()
		_ = status.Close()
	}
	profileRead, profileWrite, err := os.Pipe()
	testutil.FailErr(t, "profile pipe", err)
	defer func() { _ = profileRead.Close(); _ = profileWrite.Close() }()
	prepared := &exec.Cmd{
		Path:       "/opt/painted-wolf-code/bin/pw",
		Args:       []string{"/opt/painted-wolf-code/bin/pw", "--confine-helper", "-profile-fd", "3", "--", "/usr/bin/git", "status"},
		ExtraFiles: []*os.File{profileRead},
	}
	testutil.FailErr(t, "relay prepared command", relayThrough(prepared, state))
	if !relayedCommand(prepared) || commandSupervisor(prepared) || prepared.ExtraFiles[len(prepared.ExtraFiles)-1] != broker {
		t.Fatalf("prepared command not relayed with broker last: %q", prepared.Args)
	}
	extras, argv, ok := parseRelayTarget("/opt/painted-wolf-code/bin/pw", prepared.Args[2:])
	if !ok || extras != "1" || !slices.Equal(argv, []string{"/opt/painted-wolf-code/bin/pw", "--confine-helper", "-profile-fd", "3", "--", "/usr/bin/git", "status"}) {
		t.Fatalf("prepared relay target = (%q, %q, %v)", extras, argv, ok)
	}
	unrelayCommand(prepared)
	if relayedCommand(prepared) || prepared.Path != "/opt/painted-wolf-code/bin/pw" || len(prepared.ExtraFiles) != 1 || prepared.ExtraFiles[0] != profileRead {
		t.Fatalf("unrelayCommand did not restore prepared command: path=%q args=%q extra=%d", prepared.Path, prepared.Args, len(prepared.ExtraFiles))
	}
	unrelayCommand(prepared)
	unrelayCommand(&exec.Cmd{Args: []string{"pw", relayCommand, "bad", "/bin/sh", "sh"}})
	events := make(chan os.Signal, 4)
	notifySupervisorSignals(events, true)()
	notifySupervisorSignals(events, false)()
	if code := runBrokerRelay(nil); code != 125 {
		t.Fatalf("runBrokerRelay(nil) = %d, want 125", code)
	}
	if code := runBrokerRelay([]string{"0", "/bin/true", "true"}); code != 125 {
		t.Fatalf("runBrokerRelay without broker socket = %d, want 125", code)
	}
	for _, invalid := range [][]string{
		nil,
		{supervisorCommand, "bad"},
		{"-1", "/usr/bin/git", "git"},
		{"x", "/usr/bin/git", "git"},
		{"0", "", "git"},
	} {
		if _, _, ok := parseRelayTarget("/opt/painted-wolf-code/bin/pw", invalid); ok {
			t.Fatalf("parseRelayTarget(%q) succeeded", invalid)
		}
	}
	missing := protectedLaunch{protected: true, err: ErrLaunchBrokerUnavailable}
	if err := relayThrough(&exec.Cmd{Args: []string{"pw", supervisorCommand}}, missing); !errors.Is(err, ErrLaunchBrokerUnavailable) {
		t.Fatalf("a launch without the broker = %v, want refusal", err)
	}
	if _, err := StartInOwnGroup(t.Context(), &exec.Cmd{Path: "/nonexistent/binary", Args: []string{"binary"}}); err == nil {
		t.Fatal("StartInOwnGroup with missing binary succeeded")
	}

	callPair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	testutil.FailErr(t, "call socket pair", err)
	callClient := os.NewFile(uintptr(callPair[0]), "call-client")
	defer func() { _ = callClient.Close(); _ = unix.Close(callPair[1]) }()
	sigs := make(chan os.Signal, 2)
	sigs <- syscall.Signal(0)
	go func() {
		launchbroker.SendEvent(callPair[1], launchbroker.Event{Started: os.Getpid()})
		sigs <- syscall.Signal(0)
		launchbroker.SendEvent(callPair[1], launchbroker.Event{Exited: true, Code: 7})
	}()
	if code := relayEvents(callClient, sigs, nil); code != 7 {
		t.Fatalf("relayEvents exit code = %d, want 7", code)
	}

	errPair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	testutil.FailErr(t, "error socket pair", err)
	errClient := os.NewFile(uintptr(errPair[0]), "err-client")
	defer func() { _ = errClient.Close(); _ = unix.Close(errPair[1]) }()
	launchbroker.SendEvent(errPair[1], launchbroker.Event{Error: "broker error"})
	if code := relayEvents(errClient, make(chan os.Signal), nil); code != 125 {
		t.Fatalf("relayEvents error code = %d, want 125", code)
	}

	eofPair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	testutil.FailErr(t, "eof socket pair", err)
	eofClient := os.NewFile(uintptr(eofPair[0]), "eof-client")
	_ = unix.Close(eofPair[1])
	defer func() { _ = eofClient.Close() }()
	if code := relayEvents(eofClient, make(chan os.Signal), nil); code != 125 {
		t.Fatalf("relayEvents eof code = %d, want 125", code)
	}
}

// A service's exit is what the broker delivered, whatever the relay itself does.
func TestAServiceExitIsTheOneThatTheBrokerDelivered(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  launchbroker.Event
		want int // -1 when nobody knows the service's exit
	}{
		{"success", launchbroker.Event{Exited: true}, 0},
		{"failure", launchbroker.Event{Exited: true, Code: 9}, 9},
		{"the relay's own failure status", launchbroker.Event{Exited: true, Code: 125}, 125},
		{"broker failure", launchbroker.Event{Error: "failed"}, -1},
		{"no final event", launchbroker.Event{}, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, err := runServiceRelay(t, tc.end)
			if tc.want < 0 {
				if status != nil || !errors.Is(err, ErrBrokerExitUnknown) {
					t.Fatalf("unconfirmed exit: status %v, error %v", status, err)
				}
				return
			}
			if status == nil || status.ExitCode() != tc.want || errors.Is(err, ErrBrokerExitUnknown) || (err == nil) != (tc.want == 0) {
				t.Fatalf("delivered exit %d: status %v, error %v", tc.want, status, err)
			}
		})
	}
}

// runServiceRelay runs a relay as StartPreparedWith does, against a broker that
// reports end.
func runServiceRelay(t *testing.T, end launchbroker.Event) (*os.ProcessState, error) {
	t.Helper()
	self, err := os.Executable()
	testutil.FailErr(t, "locate test binary", err)
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	testutil.FailErr(t, "broker socket pair", err)
	brokerChild := os.NewFile(uintptr(pair[0]), "broker-child")
	brokerServer := os.NewFile(uintptr(pair[1]), "broker-server")
	defer func() { _ = brokerChild.Close(); _ = brokerServer.Close() }()

	done := make(chan error, 1)
	go func() { done <- serveRelayOnce(brokerServer, end) }()

	cmd := exec.CommandContext(t.Context(), self, relayCommand, "0", "/bin/true", "true")
	cmd.Env = os.Environ()
	if coverDir := os.Getenv("PW_GO_CHILD_COVERDIR"); coverDir != "" {
		cmd.Env = append(cmd.Env, "GOCOVERDIR="+coverDir)
	}
	// Slot 0 (fd 3) is nil to exercise closed-slot padding; slot 1 (fd 4) is the broker.
	cmd.ExtraFiles = []*os.File{nil, brokerChild}
	state := &preparedLifecycle{}
	preparedLifecycles.Store(cmd, state)
	defer preparedLifecycles.Delete(cmd)
	reported, err := state.reportServiceExit(cmd)
	testutil.FailErr(t, "attach the exit report", err)
	defer func() { _ = state.exitReport.Close() }()
	startErr := cmd.Start()
	reported()
	_ = brokerChild.Close()
	testutil.FailErr(t, "start broker relay subprocess", startErr)
	status, waitErr := WaitPrepared(cmd)
	testutil.FailErr(t, "serve broker relay request", <-done)
	return status, waitErr
}

// serveRelayOnce answers one relay request with a start and, unless it is empty, end.
func serveRelayOnce(broker *os.File, end launchbroker.Event) error {
	payload := make([]byte, launchbroker.MaxRequest+1)
	control := make([]byte, launchbroker.ControlSpace())
	n, oobn, _, _, err := unix.Recvmsg(int(broker.Fd()), payload, control, unix.MSG_CMSG_CLOEXEC)
	if err != nil {
		return err
	}
	request, fds, err := launchbroker.Decode(payload[:n], control[:oobn])
	if err != nil {
		return err
	}
	for _, fd := range fds[1:] {
		_ = unix.Close(fd)
	}
	defer func() { _ = unix.Close(fds[0]) }()
	if request.ExtraFileLayout != "0" {
		return fmt.Errorf("relay changed closed-slot layout to %q", request.ExtraFileLayout)
	}
	launchbroker.SendEvent(fds[0], launchbroker.Event{Started: os.Getpid()})
	if end != (launchbroker.Event{}) {
		launchbroker.SendEvent(fds[0], end)
	}
	return nil
}

func TestPreparedInputsSurviveBrokerAndSupervisorPrefixes(t *testing.T) {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	testutil.FailErr(t, "create broker pair", err)
	broker := os.NewFile(uintptr(pair[0]), "broker")
	defer func() { _ = broker.Close(); _ = unix.Close(pair[1]) }()
	cmd, release, err := prepareNativeCommand(t.Context(), "/bin/true", nil, ExecOpts{Launch: HostLaunch("broker binding fixture")}, nil, "")
	testutil.FailErr(t, "prepare bound input", err)
	defer release()
	prefix := slices.Clone(cmd.ExtraFiles)
	state := protectedLaunch{protected: true, broker: broker}
	testutil.FailErr(t, "relay prepared input", relayThrough(cmd, state))
	testutil.FailErr(t, "validate relayed input", confine.ValidateProcessInputs(t.Context(), cmd))
	cmd, cleanup, err := superviseCommand(cmd, func() {}, ProcessPriorityNormal)
	testutil.FailErr(t, "supervise relayed input", err)
	defer cleanup()
	supervisorBroker := protectedState().broker
	if !relayedCommand(cmd) {
		testutil.FailErr(t, "relay supervised input", relayThrough(cmd, state))
		supervisorBroker = broker
	}
	if !relayedCommand(cmd) || !commandSupervisor(cmd) || len(cmd.ExtraFiles) != len(prefix)+3 || !slices.Equal(cmd.ExtraFiles[:len(prefix)], prefix) || cmd.ExtraFiles[len(cmd.ExtraFiles)-1] != supervisorBroker {
		t.Fatalf("supervisor relay changed descriptor prefix: args=%q files=%d", cmd.Args, len(cmd.ExtraFiles))
	}
	testutil.FailErr(t, "validate supervised relayed input", confine.ValidateProcessInputs(t.Context(), cmd))
}

func TestRelayedProgramsResolveOnTheLaunchPath(t *testing.T) {
	dir := t.TempDir()
	program := filepath.Join(dir, "tool")
	testutil.FailErr(t, "write program", os.WriteFile(program, []byte("#!/bin/sh\n"), 0o755))
	if _, err := relayedExecutable(program); err == nil {
		t.Fatal("resolved an executable without a broker")
	}
	t.Setenv("PATH", dir)
	unresolved := func() *exec.Cmd {
		return &exec.Cmd{Path: "tool", Err: &exec.Error{Name: "tool", Err: exec.ErrNotFound}}
	}
	cmd := unresolved()
	resolveRelayedProgram(cmd, protectedLaunch{protected: true})
	if cmd.Path != program || cmd.Err != nil {
		t.Fatalf("relayed program resolved to %q, %v", cmd.Path, cmd.Err)
	}
	cmd = unresolved()
	resolveRelayedProgram(cmd, protectedLaunch{})
	if cmd.Path != "tool" || cmd.Err == nil {
		t.Fatal("a program was resolved outside the protected launch")
	}
}

func TestBrokerRelayDistinguishesProcess125FromMissingDelivery(t *testing.T) {
	runState := func(t *testing.T, script string) *os.ProcessState {
		t.Helper()
		cmd := exec.Command("sh", "-c", script)
		_ = cmd.Run()
		if cmd.ProcessState == nil {
			t.Fatalf("no process state for %q", script)
		}
		return cmd.ProcessState
	}
	exit125 := runState(t, "exit 125")
	killed := runState(t, "kill -KILL $$")
	termed := runState(t, "kill -TERM $$")
	for _, tc := range []struct {
		name    string
		end     launchbroker.Event
		reaped  *os.ProcessState
		wantErr bool
	}{
		{"target exit 125", launchbroker.Event{Exited: true, Code: 125}, exit125, false},
		{"target exit 125 killed relay", launchbroker.Event{Exited: true, Code: 125}, killed, true},
		{"broker failure", launchbroker.Event{Error: "failed"}, exit125, true},
		{"lost final event", launchbroker.Event{}, exit125, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
			testutil.FailErr(t, "broker pair", err)
			client := os.NewFile(uintptr(pair[0]), "client")
			defer func() { _ = client.Close() }()
			launchbroker.SendEvent(pair[1], launchbroker.Event{Started: os.Getpid()})
			if tc.end.Exited || tc.end.Error != "" {
				launchbroker.SendEvent(pair[1], tc.end)
			}
			_ = unix.Close(pair[1])
			read, write, err := os.Pipe()
			testutil.FailErr(t, "supervisor reports", err)
			reportEnd(json.NewEncoder(write), osprocess.Ended{}, nil)
			code := relayEvents(client, make(chan os.Signal), write)
			testutil.FailErr(t, "close reports", write.Close())
			start := supervisorStart{read: read}
			cmd := &exec.Cmd{Args: []string{"host", relayCommand, supervisorCommand}}
			end := start.takeEnd(cmd, json.NewDecoder(read)).err(tc.reaped)
			if code != 125 || errors.Is(end, ErrBrokerExitUnknown) != tc.wantErr || (!tc.wantErr && end != nil) {
				t.Fatalf("relay code %d, delivery error %v (want unknown=%t)", code, end, tc.wantErr)
			}
		})
	}
	for _, tc := range []struct {
		name    string
		receipt brokerExitReceipt
		reaped  *os.ProcessState
		wantErr bool
	}{
		{"signal match", brokerExitReceipt{Delivered: true, Code: 128 + int(syscall.SIGTERM), Signal: int(syscall.SIGTERM)}, termed, false},
		{"signal mismatch", brokerExitReceipt{Delivered: true, Code: 128 + int(syscall.SIGTERM), Signal: int(syscall.SIGTERM)}, killed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read, write, err := os.Pipe()
			testutil.FailErr(t, "supervisor reports", err)
			enc := json.NewEncoder(write)
			reportEnd(enc, osprocess.Ended{}, nil)
			testutil.FailErr(t, "encode receipt", enc.Encode(supervisorLastReport{Delivery: &tc.receipt}))
			testutil.FailErr(t, "close reports", write.Close())
			start := supervisorStart{read: read}
			cmd := &exec.Cmd{Args: []string{"host", relayCommand, supervisorCommand}}
			end := start.takeEnd(cmd, json.NewDecoder(read)).err(tc.reaped)
			if errors.Is(end, ErrBrokerExitUnknown) != tc.wantErr || (!tc.wantErr && end != nil) {
				t.Fatalf("delivery error %v (want unknown=%t)", end, tc.wantErr)
			}
		})
	}
}

// What the relay reports of a supervisor that ended before its own report says
// nothing about the programs that the supervisor may have left.
func TestARelayedSupervisorThatNeverReportedIsAnIncompleteStop(t *testing.T) {
	for script, delivery := range map[string]*brokerExitReceipt{
		"kill -KILL $$": {Delivered: true, Signal: int(syscall.SIGKILL)},
		"exit 7":        {Delivered: true, Code: 7},
	} {
		t.Run(script, func(t *testing.T) {
			read, write, err := os.Pipe()
			testutil.FailErr(t, "supervisor reports", err)
			testutil.FailErr(t, "report as the relay", json.NewEncoder(write).Encode(supervisorLastReport{Delivery: delivery}))
			testutil.FailErr(t, "close reports", write.Close())
			relay := &exec.Cmd{Args: []string{"host", relayCommand, supervisorCommand}}
			raw, err := newRunGuard(ProcessPriorityNormal)
			testutil.FailErr(t, "newRunGuard", err)
			guard, end := raw.(*unixGuard), supervisorStart{read: read}.takeEnd(relay, json.NewDecoder(read))
			guard.supervised = true
			guard.supervisorEnd = func(state *os.ProcessState) (osprocess.Ended, error) { return end.ended, end.err(state) }

			mirror := exec.Command("sh", "-c", script)
			testutil.FailErr(t, "start the relay's exit", mirror.Start())
			if err := guard.wait(mirror); errors.Is(err, ErrBrokerExitUnknown) {
				t.Errorf("the delivered exit is unknown: %v", err)
			}
			if err := guard.release(); !errors.Is(err, ErrStopIncomplete) {
				t.Errorf("the stop returned %v", err)
			}
		})
	}
}
