//go:build linux

package launchguard

import (
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/launchbroker"
	"github.com/lycaon/lycaon/internal/lineage"
)

func TestBrokerAgentInspectPeerPositiveAndNegativeControls(t *testing.T) {
	if !lineage.Supported() {
		t.Skip("lineage unsupported")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 unavailable for helper subprocess")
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

	line, err := lineage.Open("git ls-remote", "session-d185-broker")
	if err != nil {
		t.Fatalf("lineage.Open: %v", err)
	}
	defer func() { _ = line.Close() }()

	marker := line.ChildFile()
	if marker == nil {
		t.Fatal("lineage ChildFile is nil")
	}
	var markerStat unix.Stat_t
	if err := unix.Fstat(int(marker.Fd()), &markerStat); err != nil {
		t.Fatalf("fstat marker: %v", err)
	}
	lineageHandle := markerStat.Ino

	// Bind a pure-syscall loopback TCP listener (no net/cgo import in launchguard tests).
	lnFD, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("socket: %v", err)
	}
	defer func() { _ = unix.Close(lnFD) }()
	if err := unix.Bind(lnFD, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}, Port: 0}); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if err := unix.Listen(lnFD, 8); err != nil {
		t.Fatalf("listen: %v", err)
	}
	sa, err := unix.Getsockname(lnFD)
	if err != nil {
		t.Fatalf("getsockname: %v", err)
	}
	lnAddr := sa.(*unix.SockaddrInet4)
	local := netip.AddrPortFrom(netip.AddrFrom4(lnAddr.Addr), uint16(lnAddr.Port))

	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open /dev/null: %v", err)
	}
	defer func() { _ = devNull.Close() }()

	holdConnScript := fmt.Sprintf(`
import socket
s = socket.create_connection(("127.0.0.1", %d), timeout=5)
s.recv(1)
s.close()
`, lnAddr.Port)

	// 1. Positive control: broker-launched child holding the lineage marker FD
	//    connects to loopback listener -> InspectPeer returns Matched=true, PID, Handle.
	callCh, err := launchbroker.Send(clientBroker, launchbroker.Request{
		Argv:        []string{python, "-c", holdConnScript},
		Environment: []string{"PATH=/usr/bin:/bin"},
		Dir:         "/",
	}, devNull, devNull, devNull, marker)
	if err != nil {
		t.Fatalf("launchbroker.Send positive: %v", err)
	}
	line.Started()
	ev1, err := launchbroker.ReadEvent(callCh)
	if err != nil || ev1.Started <= 0 {
		t.Fatalf("positive Started event failed: ev=%+v err=%v", ev1, err)
	}

	connFD, peerSA, err := unix.Accept(lnFD)
	if err != nil {
		t.Fatalf("accept positive: %v", err)
	}
	peerInet := peerSA.(*unix.SockaddrInet4)
	remote := netip.AddrPortFrom(netip.AddrFrom4(peerInet.Addr), uint16(peerInet.Port))

	match, err := launchbroker.InspectPeer(clientBroker, local, remote, []uint64{lineageHandle})
	_ = unix.Close(connFD)
	ev2, _ := launchbroker.ReadEvent(callCh)
	_ = callCh.Close()
	if err != nil {
		t.Fatalf("InspectPeer positive failed: %v", err)
	}
	if !match.Matched || match.PID != ev1.Started || match.Handle != lineageHandle {
		t.Fatalf("positive match mismatch: got=%+v want pid=%d handle=%d (exit=%+v)", match, ev1.Started, lineageHandle, ev2)
	}

	// 2. Negative control: unrelated caller in the initial userns (no lineage
	//    marker FD) connects to the same loopback listener -> Matched=false.
	unrelCmd := exec.Command(python, "-c", holdConnScript)
	if err := unrelCmd.Start(); err != nil {
		t.Fatalf("start unrelated caller: %v", err)
	}
	unrelFD, unrelSA, err := unix.Accept(lnFD)
	if err != nil {
		_ = unrelCmd.Process.Kill()
		t.Fatalf("accept unrelated: %v", err)
	}
	unrelInet := unrelSA.(*unix.SockaddrInet4)
	unrelRemote := netip.AddrPortFrom(netip.AddrFrom4(unrelInet.Addr), uint16(unrelInet.Port))

	unrelMatch, err := launchbroker.InspectPeer(clientBroker, local, unrelRemote, []uint64{lineageHandle})
	_ = unix.Close(unrelFD)
	_ = unrelCmd.Wait()
	if err != nil {
		t.Fatalf("InspectPeer unrelated error: %v", err)
	}
	if unrelMatch.Matched {
		t.Fatalf("unrelated caller must not be attributed: %+v", unrelMatch)
	}

	// 3. Negative control: closed broker socket fails closed.
	_ = clientBroker.Close()
	<-agentDone
	if closedMatch, err := launchbroker.InspectPeer(clientBroker, local, unrelRemote, []uint64{lineageHandle}); err == nil || closedMatch.Matched {
		t.Fatalf("closed broker must fail closed: match=%+v err=%v", closedMatch, err)
	}
}

func TestBrokerAgentInspectPeerGuards(t *testing.T) {
	callGuard := func(agent *brokerAgent, query *launchbroker.PeerQuery) launchbroker.Event {
		t.Helper()
		pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatalf("socketpair: %v", err)
		}
		client := os.NewFile(uintptr(pair[0]), "guard-client")
		defer func() { _ = client.Close() }()
		agent.inspectPeer(query, pair[1])
		ev, err := launchbroker.ReadEvent(client)
		if err != nil {
			t.Fatalf("ReadEvent: %v", err)
		}
		return ev
	}

	if ev := callGuard(&brokerAgent{calls: map[int]*brokerCall{}}, nil); ev.Error != "missing peer query" {
		t.Fatalf("nil query error = %q, want %q", ev.Error, "missing peer query")
	}

	validQuery := &launchbroker.PeerQuery{Local: "127.0.0.1:8080", Remote: "127.0.0.1:8081", Handles: []uint64{1}}
	if ev := callGuard(&brokerAgent{closing: true, calls: map[int]*brokerCall{}}, validQuery); ev.Error != "broker is closing" {
		t.Fatalf("closing error = %q, want %q", ev.Error, "broker is closing")
	}

	if ev := callGuard(&brokerAgent{peerQueries: maxConcurrentPeerQueries, calls: map[int]*brokerCall{}}, validQuery); ev.Error != "broker peer inspection limit reached" {
		t.Fatalf("limit error = %q, want %q", ev.Error, "broker peer inspection limit reached")
	}

	badQuery := &launchbroker.PeerQuery{Local: "not-an-addr", Remote: "127.0.0.1:8081", Handles: []uint64{1}}
	if ev := callGuard(&brokerAgent{calls: map[int]*brokerCall{}}, badQuery); ev.Error == "" {
		t.Fatal("invalid endpoints must return an error event")
	}
}

func TestBrokerAgentShutdownDrainsInFlightPeerQuery(t *testing.T) {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	clientBroker := os.NewFile(uintptr(pair[0]), "client-broker")
	serverBroker := os.NewFile(uintptr(pair[1]), "server-broker")

	entered := make(chan struct{})
	release := make(chan struct{})
	agent := &brokerAgent{
		calls: map[int]*brokerCall{},
		inspectPeerFn: func(_ netip.AddrPort, _ netip.AddrPort, handles []uint64) (int, uint64, bool) {
			close(entered)
			<-release
			return 27117, handles[0], true
		},
	}
	agentDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		agent.serve(serverBroker)
	}()

	type result struct {
		match launchbroker.PeerMatch
		err   error
	}
	resCh := make(chan result, 1)
	local := netip.MustParseAddrPort("127.0.0.1:46281")
	remote := netip.MustParseAddrPort("127.0.0.1:51234")
	go func() {
		match, err := launchbroker.InspectPeer(clientBroker, local, remote, []uint64{88528})
		resCh <- result{match: match, err: err}
	}()

	<-entered
	// Close the broker socket while the peer inspection is still in flight.
	if err := clientBroker.Close(); err != nil {
		t.Fatalf("close client broker: %v", err)
	}
	select {
	case <-agentDone:
		t.Fatal("broker agent exited before in-flight peer query completed")
	default:
	}

	close(release)
	res := <-resCh
	if res.err != nil || !res.match.Matched || res.match.PID != 27117 || res.match.Handle != 88528 {
		t.Fatalf("in-flight peer query failed during shutdown: match=%+v err=%v", res.match, res.err)
	}
	<-agentDone
}
