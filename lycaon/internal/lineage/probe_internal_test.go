//go:build linux || (darwin && cgo)

package lineage

import (
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Peer resolution reads kernel socket tables whose returned sizes are not
// guaranteed to match the declared structs. This pins the behaviour the broker
// depends on for every attribution.
func TestPeerResolutionFindsTheProcessOnTheOtherEnd(t *testing.T) {
	if port := os.Getenv("LINEAGE_PEER_HELPER_PORT"); port != "" {
		// The test binary itself is the peer, so no shell feature is assumed.
		conn, err := net.Dial("tcp", "127.0.0.1:"+port)
		if err != nil {
			os.Exit(1)
		}
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		_, _ = io.Copy(io.Discard, conn)
		_ = conn.Close()
		os.Exit(0)
	}
	testutil.RequireLineage(t, Supported())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	testutil.FailErr(t, "net.Listen failed", err)
	defer ln.Close()
	testutil.FailErr(t, "set accept deadline", ln.(*net.TCPListener).SetDeadline(time.Now().Add(10*time.Second)))
	addr := ln.Addr().(*net.TCPAddr)
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPeerResolutionFindsTheProcessOnTheOtherEnd$")
	cmd.Env = append(os.Environ(), "LINEAGE_PEER_HELPER_PORT="+strconv.Itoa(addr.Port))
	testutil.FailErr(t, "start the peer", cmd.Start())
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	conn, err := ln.Accept()
	testutil.FailErr(t, "ln.Accept failed", err)
	defer conn.Close()
	local, err := netip.ParseAddrPort(conn.LocalAddr().String())
	testutil.FailErr(t, "parse local addr", err)
	remote, err := netip.ParseAddrPort(conn.RemoteAddr().String())
	testutil.FailErr(t, "parse remote addr", err)
	gotPID, ok := peerPID(local, remote)
	if !ok {
		t.Fatal("the process on the other end of a loopback connection was not resolved")
	}
	if gotPID != cmd.Process.Pid {
		t.Fatalf("peerPID(%s, %s) = %d, want connecting child pid %d (self=%d)", local, remote, gotPID, cmd.Process.Pid, os.Getpid())
	}
}

// A retired lineage gives back its descriptor and registry entry once its last
// descendant exits, rather than waiting for Close or capacity eviction.
func TestRetiredLineageIsReclaimedWhenItsSurvivorsExit(t *testing.T) {
	testutil.RequireLineage(t, Supported())
	l, err := Open("command:call_1", "")
	testutil.FailErr(t, "open lineage", err)
	t.Cleanup(func() { _ = l.Close() })

	l.mu.Lock()
	savedReader := l.read
	l.mu.Unlock()
	if savedReader == nil {
		t.Fatal("new lineage has nil reader")
	}

	cmd := exec.Command("/bin/sleep", "30")
	cmd.ExtraFiles = []*os.File{l.ChildFile()}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	testutil.FailErr(t, "start descendant", cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	l.Started()

	pid := cmd.Process.Pid
	survivors, err := l.Survivors()
	testutil.FailErr(t, "survivors while live", err)
	if !slices.Contains(survivors, pid) {
		t.Fatalf("survivors %v omit started descendant %d", survivors, pid)
	}

	l.Retire()
	owner, ok := Of(pid)
	if !ok || owner.ID() != l.ID() {
		t.Fatalf("retired lineage stopped naming its survivor too early: owner=%v ok=%v", owner, ok)
	}
	registry.mu.Lock()
	inRetiredBefore := slices.Contains(registry.retired, l)
	registry.mu.Unlock()
	if !inRetiredBefore {
		t.Fatal("retired lineage missing from registry while survivor is still running")
	}
	if _, err := savedReader.Stat(); err != nil {
		t.Fatalf("retired lineage closed reader while survivor is still running: %v", err)
	}

	_ = cmd.Process.Kill()
	_, _ = cmd.Process.Wait()
	testutil.WaitFor(t, "retired lineage pipe sees EOF", func() bool {
		return !l.Live()
	})
	testutil.FailErr(t, "refresh lineage scan", scanAll())

	if _, ok := Of(pid); ok {
		t.Fatalf("spent retired lineage still attributes exited pid %d", pid)
	}
	registry.mu.Lock()
	inRetiredAfter := slices.Contains(registry.retired, l)
	registry.mu.Unlock()
	if inRetiredAfter {
		t.Fatal("spent retired lineage remained in registry.retired after refresh")
	}
	l.mu.Lock()
	released, curReader := l.released, l.read
	l.mu.Unlock()
	if !released || curReader != nil {
		t.Fatalf("spent retired lineage not released before cleanup: released=%v read=%v", released, curReader)
	}
	if _, statErr := savedReader.Stat(); !errors.Is(statErr, os.ErrClosed) {
		t.Fatalf("saved reader Stat after reclamation = %v, want os.ErrClosed", statErr)
	}
}
