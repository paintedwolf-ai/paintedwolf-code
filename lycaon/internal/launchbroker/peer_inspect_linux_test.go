//go:build linux

package launchbroker_test

import (
	"net/netip"
	"os"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/launchbroker"
)

func TestInspectPeerValidation(t *testing.T) {
	valid := launchbroker.Request{
		Version: launchbroker.Version,
		Kind:    launchbroker.KindInspectPeer,
		PeerQuery: &launchbroker.PeerQuery{
			Local:   "127.0.0.1:46281",
			Remote:  "127.0.0.1:51234",
			Handles: []uint64{88528},
		},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid inspect_peer rejected: %v", err)
	}

	tooMany := make([]uint64, launchbroker.MaxPeerHandles+1)
	for i := range tooMany {
		tooMany[i] = uint64(i + 1)
	}

	cases := []struct {
		name string
		req  launchbroker.Request
	}{
		{
			name: "unknown kind",
			req:  launchbroker.Request{Version: launchbroker.Version, Kind: "other"},
		},
		{
			name: "start with peer query",
			req: launchbroker.Request{
				Version:   launchbroker.Version,
				Argv:      []string{"/bin/true"},
				Dir:       "/",
				PeerQuery: valid.PeerQuery,
			},
		},
		{
			name: "inspect with launch argv",
			req: launchbroker.Request{
				Version:   launchbroker.Version,
				Kind:      launchbroker.KindInspectPeer,
				Argv:      []string{"/bin/true"},
				PeerQuery: valid.PeerQuery,
			},
		},
		{
			name: "inspect missing query",
			req:  launchbroker.Request{Version: launchbroker.Version, Kind: launchbroker.KindInspectPeer},
		},
		{
			name: "non-loopback local",
			req: launchbroker.Request{
				Version: launchbroker.Version,
				Kind:    launchbroker.KindInspectPeer,
				PeerQuery: &launchbroker.PeerQuery{
					Local:   "192.0.2.1:46281",
					Remote:  "127.0.0.1:51234",
					Handles: []uint64{1},
				},
			},
		},
		{
			name: "zero port remote",
			req: launchbroker.Request{
				Version: launchbroker.Version,
				Kind:    launchbroker.KindInspectPeer,
				PeerQuery: &launchbroker.PeerQuery{
					Local:   "127.0.0.1:46281",
					Remote:  "127.0.0.1:0",
					Handles: []uint64{1},
				},
			},
		},
		{
			name: "empty handles",
			req: launchbroker.Request{
				Version: launchbroker.Version,
				Kind:    launchbroker.KindInspectPeer,
				PeerQuery: &launchbroker.PeerQuery{
					Local:   "127.0.0.1:46281",
					Remote:  "127.0.0.1:51234",
					Handles: nil,
				},
			},
		},
		{
			name: "zero handle",
			req: launchbroker.Request{
				Version: launchbroker.Version,
				Kind:    launchbroker.KindInspectPeer,
				PeerQuery: &launchbroker.PeerQuery{
					Local:   "127.0.0.1:46281",
					Remote:  "127.0.0.1:51234",
					Handles: []uint64{0},
				},
			},
		},
		{
			name: "too many handles",
			req: launchbroker.Request{
				Version: launchbroker.Version,
				Kind:    launchbroker.KindInspectPeer,
				PeerQuery: &launchbroker.PeerQuery{
					Local:   "127.0.0.1:46281",
					Remote:  "127.0.0.1:51234",
					Handles: tooMany,
				},
			},
		},
	}
	for _, tc := range cases {
		if err := tc.req.Validate(); err == nil {
			t.Errorf("%s: expected validation error, got nil", tc.name)
		}
	}
}

func TestInspectPeerRoundTripAndFailClosed(t *testing.T) {
	local := netip.MustParseAddrPort("127.0.0.1:46281")
	remote := netip.MustParseAddrPort("127.0.0.1:51234")

	if _, err := launchbroker.InspectPeer(nil, local, remote, []uint64{42}); err == nil {
		t.Fatal("expected error for nil broker socket")
	}

	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	client := os.NewFile(uintptr(pair[0]), "client")
	server := os.NewFile(uintptr(pair[1]), "server")
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()

	done := make(chan error, 1)
	go func() {
		payload := make([]byte, launchbroker.MaxRequest+1)
		control := make([]byte, launchbroker.ControlSpace())
		n, oobn, _, _, err := unix.Recvmsg(int(server.Fd()), payload, control, unix.MSG_CMSG_CLOEXEC)
		if err != nil {
			done <- err
			return
		}
		req, fds, err := launchbroker.Decode(payload[:n], control[:oobn])
		if err != nil {
			done <- err
			return
		}
		defer func() {
			for _, fd := range fds {
				_ = unix.Close(fd)
			}
		}()
		launchbroker.SendEvent(fds[0], launchbroker.Event{
			Peer: &launchbroker.PeerMatch{
				Matched: true,
				PID:     4242,
				Handle:  req.PeerQuery.Handles[0],
			},
		})
		done <- nil
	}()

	got, err := launchbroker.InspectPeer(client, local, remote, []uint64{88528})
	if err != nil {
		t.Fatalf("InspectPeer: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("server decode: %v", err)
	}
	if !got.Matched || got.PID != 4242 || got.Handle != 88528 {
		t.Fatalf("unexpected match: %+v", got)
	}

	// Closed server must fail closed.
	_ = server.Close()
	if match, err := launchbroker.InspectPeer(client, local, remote, []uint64{88528}); err == nil || match.Matched {
		t.Fatalf("closed broker must fail closed: match=%+v err=%v", match, err)
	}
}
