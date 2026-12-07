//go:build linux

package launchbroker

import (
	"errors"
	"net/netip"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestInspectPeerTimeoutFailsClosed(t *testing.T) {
	origTimeout := peerInspectTimeout
	peerInspectTimeout = 50 * time.Millisecond
	t.Cleanup(func() { peerInspectTimeout = origTimeout })

	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	client := os.NewFile(uintptr(pair[0]), "client")
	server := os.NewFile(uintptr(pair[1]), "server")
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()

	received := make(chan struct{})
	release := make(chan struct{})
	go func() {
		payload := make([]byte, MaxRequest+1)
		control := make([]byte, ControlSpace())
		n, oobn, _, _, err := unix.Recvmsg(int(server.Fd()), payload, control, unix.MSG_CMSG_CLOEXEC)
		if err != nil {
			close(received)
			return
		}
		_, fds, err := Decode(payload[:n], control[:oobn])
		close(received)
		if err != nil {
			return
		}
		<-release
		for _, fd := range fds {
			_ = unix.Close(fd)
		}
	}()
	defer close(release)

	local := netip.MustParseAddrPort("127.0.0.1:46281")
	remote := netip.MustParseAddrPort("127.0.0.1:51234")
	match, err := InspectPeer(client, local, remote, []uint64{88528})
	<-received
	if err == nil || match.Matched {
		t.Fatalf("silent broker must time out and fail closed: match=%+v err=%v", match, err)
	}
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expected deadline exceeded error, got: %v", err)
	}
}
