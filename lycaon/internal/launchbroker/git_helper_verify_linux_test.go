//go:build linux

package launchbroker_test

import (
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/launchbroker"
)

func TestVerifyGitHelperValidation(t *testing.T) {
	validQuery := &launchbroker.GitHelperQuery{
		PeerPID:     1001,
		ServedPID:   1000,
		ServedStart: 123456,
		HelperPath:  "/opt/painted-wolf-code/bin/pw",
		GitBinary:   "/opt/painted-wolf-code/engine-root/gitengine/bin/git",
	}
	valid := launchbroker.Request{
		Version:        launchbroker.Version,
		Kind:           launchbroker.KindVerifyGitHelper,
		GitHelperQuery: validQuery,
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid verify_git_helper rejected: %v", err)
	}

	cases := []struct {
		name string
		req  launchbroker.Request
	}{
		{
			name: "start with git helper query",
			req: launchbroker.Request{
				Version:        launchbroker.Version,
				Argv:           []string{"/bin/true"},
				Dir:            "/",
				GitHelperQuery: validQuery,
			},
		},
		{
			name: "peer inspection with git helper query",
			req: launchbroker.Request{
				Version: launchbroker.Version, Kind: launchbroker.KindInspectPeer,
				GitHelperQuery: validQuery,
			},
		},
		{
			name: "git helper verification with peer inspection query",
			req: launchbroker.Request{
				Version: launchbroker.Version, Kind: launchbroker.KindVerifyGitHelper,
				GitHelperQuery: validQuery, PeerQuery: &launchbroker.PeerQuery{},
			},
		},
		{
			name: "verify with launch argv",
			req: launchbroker.Request{
				Version:        launchbroker.Version,
				Kind:           launchbroker.KindVerifyGitHelper,
				Argv:           []string{"/bin/true"},
				GitHelperQuery: validQuery,
			},
		},
		{
			name: "missing query",
			req:  launchbroker.Request{Version: launchbroker.Version, Kind: launchbroker.KindVerifyGitHelper},
		},
		{
			name: "zero peer pid",
			req: launchbroker.Request{
				Version: launchbroker.Version,
				Kind:    launchbroker.KindVerifyGitHelper,
				GitHelperQuery: &launchbroker.GitHelperQuery{
					PeerPID: 0, ServedPID: 1000, ServedStart: 123,
					HelperPath: "/bin/pw", GitBinary: "/bin/git",
				},
			},
		},
		{
			name: "relative helper path",
			req: launchbroker.Request{
				Version: launchbroker.Version,
				Kind:    launchbroker.KindVerifyGitHelper,
				GitHelperQuery: &launchbroker.GitHelperQuery{
					PeerPID: 1001, ServedPID: 1000, ServedStart: 123,
					HelperPath: "pw", GitBinary: "/bin/git",
				},
			},
		},
		{
			name: "unclean git binary path",
			req: launchbroker.Request{
				Version: launchbroker.Version,
				Kind:    launchbroker.KindVerifyGitHelper,
				GitHelperQuery: &launchbroker.GitHelperQuery{
					PeerPID: 1001, ServedPID: 1000, ServedStart: 123,
					HelperPath: "/bin/pw", GitBinary: "/bin/../bin/git",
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

func TestVerifyGitHelperRoundTripAndFailClosed(t *testing.T) {
	q := launchbroker.GitHelperQuery{
		PeerPID:     1001,
		ServedPID:   1000,
		ServedStart: 123456,
		HelperPath:  "/opt/painted-wolf-code/bin/pw",
		GitBinary:   "/opt/painted-wolf-code/engine-root/gitengine/bin/git",
	}
	if ok, err := launchbroker.VerifyGitHelper(nil, q); err == nil || ok {
		t.Fatalf("nil socket must fail closed: ok=%v err=%v", ok, err)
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
		for _, response := range []launchbroker.Event{
			{GitHelper: &launchbroker.GitHelperMatch{Verified: true}},
			{GitHelper: &launchbroker.GitHelperMatch{Verified: false}},
			{Peer: &launchbroker.PeerMatch{Matched: true}},
			{Error: "broker declined to verify"},
		} {
			n, oobn, _, _, err := unix.Recvmsg(int(server.Fd()), payload, control, unix.MSG_CMSG_CLOEXEC)
			if err != nil {
				done <- err
				return
			}
			_, fds, err := launchbroker.Decode(payload[:n], control[:oobn])
			if err != nil {
				done <- err
				return
			}
			launchbroker.SendEvent(fds[0], response)
			for _, fd := range fds {
				_ = unix.Close(fd)
			}
		}
		done <- nil
	}()

	if ok, err := launchbroker.VerifyGitHelper(client, q); err != nil || !ok {
		t.Fatalf("positive round trip failed: ok=%v err=%v", ok, err)
	}
	if ok, err := launchbroker.VerifyGitHelper(client, q); err != nil || ok {
		t.Fatalf("negative round trip must return false: ok=%v err=%v", ok, err)
	}
	if ok, err := launchbroker.VerifyGitHelper(client, q); err != nil || ok {
		t.Fatalf("a peer inspection reply cannot verify a Git helper: ok=%v err=%v", ok, err)
	}
	if ok, err := launchbroker.VerifyGitHelper(client, q); err == nil || ok || !strings.Contains(err.Error(), "broker declined to verify") {
		t.Fatalf("broker error must fail closed: ok=%v err=%v", ok, err)
	}
	if err := <-done; err != nil {
		t.Fatalf("server receive: %v", err)
	}

	_ = server.Close()
	if ok, err := launchbroker.VerifyGitHelper(client, q); err == nil || ok {
		t.Fatalf("closed broker must fail closed: ok=%v err=%v", ok, err)
	}
}
