//go:build linux

package exec

import (
	"errors"
	"net/netip"
	"os"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/launchbroker"
)

func TestResolveProtectedPeerFailClosed(t *testing.T) {
	local := netip.MustParseAddrPort("127.0.0.1:46281")
	remote := netip.MustParseAddrPort("127.0.0.1:51234")

	// Unprotected launch must fail closed without invoking broker.
	if _, _, ok := resolveProtectedPeer(protectedLaunch{protected: false}, local, remote, []uint64{1}); ok {
		t.Fatal("unprotected launch state must not resolve via broker")
	}
	// Protected launch with missing broker or error must fail closed.
	if _, _, ok := resolveProtectedPeer(protectedLaunch{protected: true, err: errors.New("broken")}, local, remote, []uint64{1}); ok {
		t.Fatal("errored protected launch state must fail closed")
	}
	if _, _, ok := resolveProtectedPeer(protectedLaunch{protected: true}, local, remote, []uint64{1}); ok {
		t.Fatal("nil broker must fail closed")
	}

	// Live broker socket returning Matched=true vs Matched=false.
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	client := os.NewFile(uintptr(pair[0]), "client")
	server := os.NewFile(uintptr(pair[1]), "server")
	serverDone := make(chan struct{})
	defer func() {
		_ = client.Close()
		<-serverDone
		_ = server.Close()
	}()

	go func() {
		defer close(serverDone)
		payload := make([]byte, launchbroker.MaxRequest+1)
		control := make([]byte, launchbroker.ControlSpace())
		for i := 0; i < 2; i++ {
			n, oobn, _, _, err := unix.Recvmsg(int(server.Fd()), payload, control, unix.MSG_CMSG_CLOEXEC)
			if err != nil {
				return
			}
			req, fds, err := launchbroker.Decode(payload[:n], control[:oobn])
			if err != nil {
				return
			}
			if i == 0 {
				launchbroker.SendEvent(fds[0], launchbroker.Event{
					Peer: &launchbroker.PeerMatch{Matched: true, PID: 1234, Handle: req.PeerQuery.Handles[0]},
				})
			} else {
				launchbroker.SendEvent(fds[0], launchbroker.Event{
					Peer: &launchbroker.PeerMatch{Matched: false},
				})
			}
			for _, fd := range fds {
				_ = unix.Close(fd)
			}
		}
	}()

	state := protectedLaunch{protected: true, broker: client}
	pid, hdl, ok := resolveProtectedPeer(state, local, remote, []uint64{777})
	if !ok || pid != 1234 || hdl != 777 {
		t.Fatalf("expected positive resolution, got pid=%d hdl=%d ok=%v", pid, hdl, ok)
	}
	if _, _, ok := resolveProtectedPeer(state, local, remote, []uint64{777}); ok {
		t.Fatal("Matched=false must fail closed")
	}
}

func TestResolveProtectedPeerChunksBeyondMaxHandles(t *testing.T) {
	local := netip.MustParseAddrPort("127.0.0.1:46281")
	remote := netip.MustParseAddrPort("127.0.0.1:51234")

	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	client := os.NewFile(uintptr(pair[0]), "client")
	server := os.NewFile(uintptr(pair[1]), "server")
	serverDone := make(chan struct{})
	defer func() {
		_ = client.Close()
		<-serverDone
		_ = server.Close()
	}()

	total := launchbroker.MaxPeerHandles + 10
	handles := make([]uint64, total)
	for i := range handles {
		handles[i] = uint64(1000 + i)
	}
	wantHandle := handles[launchbroker.MaxPeerHandles+5]

	chunkSizes := make(chan int, 2)
	go func() {
		defer close(serverDone)
		payload := make([]byte, launchbroker.MaxRequest+1)
		control := make([]byte, launchbroker.ControlSpace())
		for {
			n, oobn, _, _, err := unix.Recvmsg(int(server.Fd()), payload, control, unix.MSG_CMSG_CLOEXEC)
			if err != nil || n == 0 {
				return
			}
			req, fds, err := launchbroker.Decode(payload[:n], control[:oobn])
			if err != nil {
				return
			}
			chunkSizes <- len(req.PeerQuery.Handles)
			reply := launchbroker.PeerMatch{Matched: false}
			for _, h := range req.PeerQuery.Handles {
				if h == wantHandle {
					reply = launchbroker.PeerMatch{Matched: true, PID: 4242, Handle: h}
					break
				}
			}
			launchbroker.SendEvent(fds[0], launchbroker.Event{Peer: &reply})
			for _, fd := range fds {
				_ = unix.Close(fd)
			}
		}
	}()

	state := protectedLaunch{protected: true, broker: client}
	pid, hdl, ok := resolveProtectedPeer(state, local, remote, handles)
	if !ok || pid != 4242 || hdl != wantHandle {
		t.Fatalf("expected chunked resolution beyond MaxPeerHandles, got pid=%d hdl=%d ok=%v", pid, hdl, ok)
	}
	firstSize := <-chunkSizes
	secondSize := <-chunkSizes
	if firstSize != launchbroker.MaxPeerHandles || secondSize != 10 {
		t.Fatalf("unexpected chunk sizes: first=%d second=%d", firstSize, secondSize)
	}
}
