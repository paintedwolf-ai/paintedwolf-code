//go:build linux

package launchguard

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/launchbroker"
	"github.com/lycaon/lycaon/internal/osprocess"
)

func TestBrokerAgentVerifyGitHelperPositiveAndNegativeControls(t *testing.T) {
	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh unavailable")
	}
	shReal, err := filepath.EvalSymlinks(shPath)
	if err != nil {
		t.Fatalf("eval sh symlink: %v", err)
	}
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep unavailable")
	}
	sleepReal, err := filepath.EvalSymlinks(sleepPath)
	if err != nil {
		t.Fatalf("eval sleep symlink: %v", err)
	}
	helperPath, err := os.Executable()
	if err != nil {
		t.Fatalf("test executable: %v", err)
	}
	helperReal, err := filepath.EvalSymlinks(helperPath)
	if err != nil {
		t.Fatalf("eval test executable symlink: %v", err)
	}

	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	clientBroker := os.NewFile(uintptr(pair[0]), "client-broker")
	serverBroker := os.NewFile(uintptr(pair[1]), "server-broker")

	agent := &brokerAgent{calls: map[int]*brokerCall{}}
	agentDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		agent.serve(serverBroker)
	}()
	t.Cleanup(func() {
		_ = clientBroker.Close()
		<-agentDone
	})

	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open /dev/null: %v", err)
	}
	defer func() { _ = devNull.Close() }()

	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer func() { _ = outR.Close() }()

	// Launch sh (standing in for served git), which spawns this test binary as
	// the helper. The helper prints its own PID, so it has exec'd before the
	// verifier reads its executable.
	callCh, err := launchbroker.Send(clientBroker, launchbroker.Request{
		Argv:        []string{shReal, "-c", `"$0" -test.run='^$' & wait`, helperReal},
		Environment: []string{"PATH=/usr/bin:/bin", gitHelperPeerFixture + "=1"},
		Dir:         "/",
	}, devNull, outW, devNull)
	_ = outW.Close()
	if err != nil {
		t.Fatalf("launchbroker.Send: %v", err)
	}
	defer func() { _ = callCh.Close() }()

	ev, err := launchbroker.ReadEvent(callCh)
	if err != nil || ev.Started <= 0 {
		t.Fatalf("Started event failed: ev=%+v err=%v", ev, err)
	}
	servedPID := ev.Started
	servedStart, ok := osprocess.StartTime(servedPID)
	if !ok {
		t.Fatalf("served StartTime unavailable for pid %d", servedPID)
	}

	line, err := bufio.NewReader(outR).ReadString('\n')
	if err != nil {
		t.Fatalf("read child pid: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || childPID <= 0 {
		t.Fatalf("parse child pid %q: %v", line, err)
	}

	// 1. Positive control: the helper descends from sh (git) under servedPID.
	verified, err := launchbroker.VerifyGitHelper(clientBroker, launchbroker.GitHelperQuery{
		PeerPID:     childPID,
		ServedPID:   servedPID,
		ServedStart: servedStart,
		HelperPath:  helperReal,
		GitBinary:   shReal,
	})
	if err != nil || !verified {
		t.Fatalf("positive VerifyGitHelper failed: verified=%v err=%v", verified, err)
	}

	// 2. Negative control: wrong helper executable -> Verified=false.
	verified, err = launchbroker.VerifyGitHelper(clientBroker, launchbroker.GitHelperQuery{
		PeerPID:     childPID,
		ServedPID:   servedPID,
		ServedStart: servedStart,
		HelperPath:  shReal,
		GitBinary:   shReal,
	})
	if err != nil || verified {
		t.Fatalf("wrong helper executable must not verify: verified=%v err=%v", verified, err)
	}

	// 3. Negative control: unrelated sibling servedPID -> Verified=false.
	unrelated := exec.Command(sleepReal, "10")
	if err := unrelated.Start(); err != nil {
		t.Fatalf("start unrelated sibling: %v", err)
	}
	defer func() {
		_ = unrelated.Process.Kill()
		_ = unrelated.Wait()
	}()
	unrelStart, ok := osprocess.StartTime(unrelated.Process.Pid)
	if !ok {
		t.Fatalf("unrelated StartTime unavailable")
	}
	verified, err = launchbroker.VerifyGitHelper(clientBroker, launchbroker.GitHelperQuery{
		PeerPID:     childPID,
		ServedPID:   unrelated.Process.Pid,
		ServedStart: unrelStart,
		HelperPath:  helperReal,
		GitBinary:   shReal,
	})
	if err != nil || verified {
		t.Fatalf("unrelated servedPID must not verify: verified=%v err=%v", verified, err)
	}

	// End child cleanly and verify closed broker fails closed.
	_ = callCh.Close()
	_ = clientBroker.Close()
	<-agentDone
	if verified, err := launchbroker.VerifyGitHelper(clientBroker, launchbroker.GitHelperQuery{
		PeerPID:     childPID,
		ServedPID:   servedPID,
		ServedStart: servedStart,
		HelperPath:  helperReal,
		GitBinary:   shReal,
	}); err == nil || verified {
		t.Fatalf("closed broker must fail closed: verified=%v err=%v", verified, err)
	}
}

func TestBrokerAgentVerifyGitHelperGuards(t *testing.T) {
	callGuard := func(agent *brokerAgent, query *launchbroker.GitHelperQuery) launchbroker.Event {
		t.Helper()
		pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatalf("socketpair: %v", err)
		}
		client := os.NewFile(uintptr(pair[0]), "guard-client")
		defer func() { _ = client.Close() }()
		agent.verifyGitHelper(query, pair[1])
		ev, err := launchbroker.ReadEvent(client)
		if err != nil {
			t.Fatalf("ReadEvent: %v", err)
		}
		return ev
	}

	if ev := callGuard(&brokerAgent{calls: map[int]*brokerCall{}}, nil); ev.Error != "missing git helper query" {
		t.Fatalf("nil query error = %q, want %q", ev.Error, "missing git helper query")
	}

	validQuery := &launchbroker.GitHelperQuery{
		PeerPID:     os.Getpid(),
		ServedPID:   os.Getpid(),
		ServedStart: 1,
		HelperPath:  "/bin/true",
		GitBinary:   "/bin/sh",
	}
	if ev := callGuard(&brokerAgent{closing: true, calls: map[int]*brokerCall{}}, validQuery); ev.Error != "broker is closing" {
		t.Fatalf("closing error = %q, want %q", ev.Error, "broker is closing")
	}

	if ev := callGuard(&brokerAgent{helperVerifications: maxConcurrentHelperVerifications, calls: map[int]*brokerCall{}}, validQuery); ev.Error != "broker git helper verification limit reached" {
		t.Fatalf("limit error = %q, want %q", ev.Error, "broker git helper verification limit reached")
	}
}

const gitHelperPeerFixture = "PW_GIT_HELPER_PEER_FIXTURE"

// runGitHelperPeerFixture reports this process's PID once it is running as the
// helper executable, then stays alive as long as the served call needs it.
func runGitHelperPeerFixture() {
	fmt.Println(os.Getpid())
	time.Sleep(10 * time.Second)
	os.Exit(0)
}
