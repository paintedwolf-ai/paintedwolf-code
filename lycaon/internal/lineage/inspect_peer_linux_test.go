//go:build linux

package lineage

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestInspectLoopbackPeerPositiveAndNegativeControls(t *testing.T) {
	root := t.TempDir()
	local := netip.MustParseAddrPort("127.0.0.1:46281")
	remote := netip.MustParseAddrPort("127.0.0.1:51234")
	const (
		sockInode    uint64 = 70001
		liveHandle   uint64 = 88528
		retiredHdl   uint64 = 88529
		unrelatedHdl uint64 = 99999
		peerPIDNum          = 27117
	)

	// Build a minimal fake /proc tree with /proc/net/tcp and /proc/27117/fd.
	testutil.FailErr(t, "mkdir /proc/net", os.MkdirAll(filepath.Join(root, "net"), 0o755))
	// /proc/net/tcp encodes IPv4 127.0.0.1 as 0100007F; client's local is remote, remote is local.
	tcpRow := fmt.Sprintf("  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"+
		"   0: 0100007F:%04X 0100007F:%04X 01 00000000:00000000 00:00000000 00000000  1000        0 %d 1 0000000000000000 20 4 30 10 -1\n",
		remote.Port(), local.Port(), sockInode)
	testutil.FailErr(t, "write /proc/net/tcp", os.WriteFile(filepath.Join(root, "net", "tcp"), []byte(tcpRow), 0o644))

	fdDir := filepath.Join(root, fmt.Sprintf("%d", peerPIDNum), "fd")
	testutil.FailErr(t, "mkdir /proc/pid/fd", os.MkdirAll(fdDir, 0o755))
	testutil.FailErr(t, "symlink socket fd", os.Symlink(fmt.Sprintf("socket:[%d]", sockInode), filepath.Join(fdDir, "10")))
	testutil.FailErr(t, "symlink retired pipe fd", os.Symlink(fmt.Sprintf("pipe:[%d]", retiredHdl), filepath.Join(fdDir, "198")))
	testutil.FailErr(t, "symlink live pipe fd", os.Symlink(fmt.Sprintf("pipe:[%d]", liveHandle), filepath.Join(fdDir, "199")))

	stableID := func(pid int) (ProcessIdentity, bool) {
		return ProcessIdentity{PID: pid, Started: 12345}, true
	}
	allWritable := func(int, string) bool { return true }
	fakeProc := procFS{root: root, identity: stableID}

	// Positive: matches peer and prefers earlier handle (liveHandle over retiredHdl).
	pid, hdl, ok := inspectLoopbackPeer(fakeProc, 9999, local, remote, []uint64{liveHandle, retiredHdl}, allWritable)
	if !ok || pid != peerPIDNum || hdl != liveHandle {
		t.Fatalf("positive match failed: pid=%d hdl=%d ok=%v", pid, hdl, ok)
	}

	// Negative control: unrelated caller (none of the requested handles held by peer).
	if pid, hdl, ok := inspectLoopbackPeer(fakeProc, 9999, local, remote, []uint64{unrelatedHdl}, allWritable); ok {
		t.Fatalf("unrelated handles must not match: pid=%d hdl=%d", pid, hdl)
	}

	// Negative control: non-writable pipe descriptors (read end only) must not match.
	noneWritable := func(int, string) bool { return false }
	if pid, hdl, ok := inspectLoopbackPeer(fakeProc, 9999, local, remote, []uint64{liveHandle}, noneWritable); ok {
		t.Fatalf("non-writable pipe end must not match: pid=%d hdl=%d", pid, hdl)
	}

	// Negative control: PID reuse mid-inspection must fail closed.
	calls := 0
	racyProc := procFS{
		root: root,
		identity: func(pid int) (ProcessIdentity, bool) {
			calls++
			return ProcessIdentity{PID: pid, Started: int64(calls)}, true
		},
	}
	if pid, hdl, ok := inspectLoopbackPeer(racyProc, 9999, local, remote, []uint64{liveHandle}, allWritable); ok {
		t.Fatalf("PID reuse mid-scan must fail closed: pid=%d hdl=%d", pid, hdl)
	}

	// Negative control: selfPID must never be attributed.
	if pid, hdl, ok := inspectLoopbackPeer(fakeProc, peerPIDNum, local, remote, []uint64{liveHandle}, allWritable); ok {
		t.Fatalf("self PID must not be attributed: pid=%d hdl=%d", pid, hdl)
	}

	// Negative control: non-loopback endpoint rejected.
	nonLoopback := netip.MustParseAddrPort("192.0.2.1:46281")
	if pid, hdl, ok := inspectLoopbackPeer(fakeProc, 9999, nonLoopback, remote, []uint64{liveHandle}, allWritable); ok {
		t.Fatalf("non-loopback endpoint must fail closed: pid=%d hdl=%d", pid, hdl)
	}

	// Precedence across multiple processes holding the same socket inode:
	// lower PID holds retired handle, higher PID holds live handle -> live wins.
	const lowerRetiredPID = peerPIDNum - 1
	retiredFDDir := filepath.Join(root, fmt.Sprintf("%d", lowerRetiredPID), "fd")
	if err := os.MkdirAll(retiredFDDir, 0o755); err != nil {
		t.Fatalf("create lower PID fd dir: %v", err)
	}
	if err := os.Symlink(fmt.Sprintf("socket:[%d]", sockInode), filepath.Join(retiredFDDir, "10")); err != nil {
		t.Fatalf("symlink lower PID socket fd: %v", err)
	}
	if err := os.Symlink(fmt.Sprintf("pipe:[%d]", retiredHdl), filepath.Join(retiredFDDir, "199")); err != nil {
		t.Fatalf("symlink lower PID retired pipe fd: %v", err)
	}
	pid, hdl, ok = inspectLoopbackPeer(fakeProc, 9999, local, remote, []uint64{liveHandle, retiredHdl}, allWritable)
	if !ok || pid != peerPIDNum || hdl != liveHandle {
		t.Fatalf("live holder must beat lower-PID retired holder: got pid=%d hdl=%d ok=%v, want pid=%d hdl=%d", pid, hdl, ok, peerPIDNum, liveHandle)
	}
}

func TestOfPeerExternalResolverFallbackAndFailClosed(t *testing.T) {
	line, err := Open("git ls-remote", "session-d185")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = line.Close() }()
	defer SetPeerResolver(nil)

	local := netip.MustParseAddrPort("127.0.0.1:46281")
	remote := netip.MustParseAddrPort("127.0.0.1:59999")

	// Positive: resolver returns matching handle -> OfPeer returns line.
	SetPeerResolver(func(l, r netip.AddrPort, handles []uint64) (int, uint64, bool) {
		for _, h := range handles {
			if h == line.peer {
				return 27117, h, true
			}
		}
		return 0, 0, false
	})
	got, ok := OfPeer(local, remote)
	if !ok || got != line {
		t.Fatalf("expected OfPeer fallback to resolve lineage, got=%v ok=%v", got, ok)
	}

	// Negative control: resolver returns bogus unrequested handle -> fail closed.
	SetPeerResolver(func(netip.AddrPort, netip.AddrPort, []uint64) (int, uint64, bool) {
		return 27117, line.peer + 999999, true
	})
	if got, ok := OfPeer(local, remote); ok || got != nil {
		t.Fatalf("unrequested handle must fail closed: got=%v ok=%v", got, ok)
	}

	// Negative control: resolver reports no match -> fail closed.
	SetPeerResolver(func(netip.AddrPort, netip.AddrPort, []uint64) (int, uint64, bool) {
		return 0, 0, false
	})
	if got, ok := OfPeer(local, remote); ok || got != nil {
		t.Fatalf("unmatched peer must fail closed: got=%v ok=%v", got, ok)
	}

	// Negative control: once lineage is closed/released, resolver cannot attribute it.
	if err := line.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	SetPeerResolver(func(netip.AddrPort, netip.AddrPort, []uint64) (int, uint64, bool) {
		return 27117, line.peer, true
	})
	if got, ok := OfPeer(local, remote); ok || got != nil {
		t.Fatalf("released lineage must fail closed: got=%v ok=%v", got, ok)
	}
}
