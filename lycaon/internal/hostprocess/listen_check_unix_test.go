//go:build (darwin && cgo) || linux

package hostprocess_test

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/testutil"
)

func listenTCPWithOpts(t *testing.T, network, addr string, v6Only *bool, reusePort bool) (*net.TCPListener, error) {
	t.Helper()
	lc := net.ListenConfig{
		Control: func(_, _ string, c syscall.RawConn) error {
			var ctrlErr error
			if err := c.Control(func(fd uintptr) {
				if err := unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err != nil {
					ctrlErr = err
					return
				}
				if reusePort {
					if err := unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1); err != nil {
						ctrlErr = err
						return
					}
				}
				if v6Only != nil {
					val := 0
					if *v6Only {
						val = 1
					}
					if err := unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, val); err != nil {
						ctrlErr = err
						return
					}
				}
			}); err != nil {
				return err
			}
			return ctrlErr
		},
	}
	ln, err := lc.Listen(t.Context(), network, addr)
	if err != nil {
		return nil, err
	}
	return ln.(*net.TCPListener), nil
}

func proveKernelWinner(t *testing.T, dialNet, dialAddr string, a, b *net.TCPListener, wantWinner string) {
	t.Helper()
	for i := range 5 {
		accepted := make(chan string, 2)
		acceptOnce := func(name string, ln *net.TCPListener) {
			_ = ln.SetDeadline(time.Now().Add(500 * time.Millisecond))
			conn, err := ln.Accept()
			if err == nil {
				_ = conn.Close()
				accepted <- name
			}
		}
		go acceptOnce("a", a)
		go acceptOnce("b", b)

		conn, err := net.DialTimeout(dialNet, dialAddr, time.Second)
		testutil.FailErr(t, fmt.Sprintf("dial %s attempt %d", dialAddr, i), err)
		_ = conn.Close()

		select {
		case got := <-accepted:
			if got != wantWinner {
				t.Fatalf("kernel routed %s to %q, want %q", dialAddr, got, wantWinner)
			}
		case <-time.After(time.Second):
			t.Fatalf("neither listener accepted connection to %s", dialAddr)
		}
		_ = a.SetDeadline(time.Time{})
		_ = b.SetDeadline(time.Time{})
	}
}

func handoffListener(t *testing.T, ln *net.TCPListener, line *lineage.Lineage, keepInParent bool) *exec.Cmd {
	t.Helper()
	file, err := ln.File()
	testutil.FailErr(t, "dup listener fd", err)
	child := exec.Command("/bin/sleep", "60")
	child.ExtraFiles = []*os.File{file}
	if line != nil {
		child.ExtraFiles = append(child.ExtraFiles, line.ChildFile())
	}
	testutil.FailErr(t, "start listener holder", child.Start())
	if line != nil {
		line.Started()
	}
	testutil.FailErr(t, "close duplicated listener fd", file.Close())
	if !keepInParent {
		testutil.FailErr(t, "close parent listener", ln.Close())
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	return child
}

func TestKernelPrecedenceAndCheckProcessListenerLive(t *testing.T) {
	reusePort := runtime.GOOS == "linux"
	v6True := true
	v6False := false
	svc := hostprocess.New()

	t.Run("exact ipv4 beats wildcard ipv4", func(t *testing.T) {
		wild, err := listenTCPWithOpts(t, "tcp4", "0.0.0.0:0", nil, reusePort)
		testutil.FailErr(t, "listen 0.0.0.0", err)
		port := uint16(wild.Addr().(*net.TCPAddr).Port)

		exact, err := listenTCPWithOpts(t, "tcp4", fmt.Sprintf("127.0.0.1:%d", port), nil, reusePort)
		testutil.FailErr(t, "listen 127.0.0.1", err)

		proveKernelWinner(t, "tcp4", fmt.Sprintf("127.0.0.1:%d", port), wild, exact, "b")

		line, err := lineage.Open("command:exact-v4", "sess-prec")
		testutil.FailErr(t, "open lineage", err)
		t.Cleanup(func() { _ = line.Close() })

		handoffListener(t, wild, nil, false)
		handoffListener(t, exact, line, false)

		target, _ := egress.ParseLocalTargetAddr("127.0.0.1")
		got := hostprocess.CheckProcessListener(t.Context(), svc, "sess-prec", target, port, hostprocess.ProcessOwnership{
			Lineages: []string{"command:exact-v4"},
		})
		if got.Status != hostprocess.ListenerOwned {
			t.Fatalf("exact ipv4 ours vs wildcard foreign: got %+v, want %q", got, hostprocess.ListenerOwned)
		}
	})

	t.Run("foreign exact ipv4 beats ours wildcard ipv4", func(t *testing.T) {
		wild, err := listenTCPWithOpts(t, "tcp4", "0.0.0.0:0", nil, reusePort)
		testutil.FailErr(t, "listen 0.0.0.0", err)
		port := uint16(wild.Addr().(*net.TCPAddr).Port)

		exact, err := listenTCPWithOpts(t, "tcp4", fmt.Sprintf("127.0.0.1:%d", port), nil, reusePort)
		testutil.FailErr(t, "listen 127.0.0.1", err)

		proveKernelWinner(t, "tcp4", fmt.Sprintf("127.0.0.1:%d", port), wild, exact, "b")

		line, err := lineage.Open("command:wild-v4", "sess-prec")
		testutil.FailErr(t, "open lineage", err)
		t.Cleanup(func() { _ = line.Close() })

		handoffListener(t, wild, line, false)
		handoffListener(t, exact, nil, false)

		target, _ := egress.ParseLocalTargetAddr("127.0.0.1")
		got := hostprocess.CheckProcessListener(t.Context(), svc, "sess-prec", target, port, hostprocess.ProcessOwnership{
			Lineages: []string{"command:wild-v4"},
		})
		if got.Status != hostprocess.ListenerConflict || got.HolderKind != hostprocess.HolderForeignProcess {
			t.Fatalf("wildcard ours vs exact foreign: got %+v, want foreign conflict", got)
		}
	})

	t.Run("exact ipv4 beats dual-stack ipv6 wildcard", func(t *testing.T) {
		dual, err := listenTCPWithOpts(t, "tcp6", "[::]:0", &v6False, reusePort)
		if err != nil {
			t.Skipf("dual-stack IPv6 unavailable on this host: %v", err)
		}
		port := uint16(dual.Addr().(*net.TCPAddr).Port)

		exact, err := listenTCPWithOpts(t, "tcp4", fmt.Sprintf("127.0.0.1:%d", port), nil, reusePort)
		if err != nil {
			_ = dual.Close()
			t.Skipf("exact IPv4 alongside dual-stack IPv6 unavailable on this host: %v", err)
		}

		proveKernelWinner(t, "tcp4", fmt.Sprintf("127.0.0.1:%d", port), dual, exact, "b")

		line, err := lineage.Open("command:exact-vs-dual", "sess-prec")
		testutil.FailErr(t, "open lineage", err)
		t.Cleanup(func() { _ = line.Close() })

		handoffListener(t, dual, nil, false)
		handoffListener(t, exact, line, false)

		own := hostprocess.ProcessOwnership{Lineages: []string{"command:exact-vs-dual"}}
		target4, _ := egress.ParseLocalTargetAddr("127.0.0.1")
		got4 := hostprocess.CheckProcessListener(t.Context(), svc, "sess-prec", target4, port, own)
		if got4.Status != hostprocess.ListenerOwned {
			t.Fatalf("127.0.0.1 exact ours vs dual-stack foreign: got %+v, want %q", got4, hostprocess.ListenerOwned)
		}

		// localhost can also resolve to ::1, which hits the foreign dual-stack listener.
		targetLocal, _ := egress.ParseLocalTargetAddr("localhost")
		gotLocal := hostprocess.CheckProcessListener(t.Context(), svc, "sess-prec", targetLocal, port, own)
		if gotLocal.Status != hostprocess.ListenerConflict || gotLocal.HolderKind != hostprocess.HolderForeignProcess {
			t.Fatalf("localhost exact ours vs dual-stack foreign: got %+v, want foreign conflict", gotLocal)
		}
		if !slices.Equal(gotLocal.AnswerAddresses, []string{"127.0.0.1"}) {
			t.Fatalf("localhost answer_addresses = %v, want [127.0.0.1]", gotLocal.AnswerAddresses)
		}
	})

	t.Run("wildcard ipv4 beats dual-stack ipv6 wildcard", func(t *testing.T) {
		wild, err := listenTCPWithOpts(t, "tcp4", "0.0.0.0:0", nil, reusePort)
		testutil.FailErr(t, "listen 0.0.0.0", err)
		port := uint16(wild.Addr().(*net.TCPAddr).Port)

		dual, err := listenTCPWithOpts(t, "tcp6", fmt.Sprintf("[::]:%d", port), &v6False, reusePort)
		if err != nil {
			_ = wild.Close()
			t.Skipf("dual-stack IPv6 alongside 0.0.0.0 unavailable on this host: %v", err)
		}

		proveKernelWinner(t, "tcp4", fmt.Sprintf("127.0.0.1:%d", port), wild, dual, "a")

		line, err := lineage.Open("command:wild-vs-dual", "sess-prec")
		testutil.FailErr(t, "open lineage", err)
		t.Cleanup(func() { _ = line.Close() })

		handoffListener(t, wild, line, false)
		handoffListener(t, dual, nil, false)

		target4, _ := egress.ParseLocalTargetAddr("127.0.0.1")
		got := hostprocess.CheckProcessListener(t.Context(), svc, "sess-prec", target4, port, hostprocess.ProcessOwnership{
			Lineages: []string{"command:wild-vs-dual"},
		})
		if got.Status != hostprocess.ListenerOwned {
			t.Fatalf("0.0.0.0 ours vs dual-stack foreign: got %+v, want %q", got, hostprocess.ListenerOwned)
		}
	})

	t.Run("exact ipv6 beats ipv6 wildcard", func(t *testing.T) {
		wild6, err := listenTCPWithOpts(t, "tcp6", "[::]:0", &v6True, reusePort)
		if err != nil {
			t.Skipf("IPv6 unavailable on this host: %v", err)
		}
		port := uint16(wild6.Addr().(*net.TCPAddr).Port)

		exact6, err := listenTCPWithOpts(t, "tcp6", fmt.Sprintf("[::1]:%d", port), &v6True, reusePort)
		if err != nil {
			_ = wild6.Close()
			t.Skipf("exact IPv6 alongside [::] unavailable on this host: %v", err)
		}

		proveKernelWinner(t, "tcp6", fmt.Sprintf("[::1]:%d", port), wild6, exact6, "b")

		line, err := lineage.Open("command:exact-v6", "sess-prec")
		testutil.FailErr(t, "open lineage", err)
		t.Cleanup(func() { _ = line.Close() })

		handoffListener(t, wild6, nil, false)
		handoffListener(t, exact6, line, false)

		target6, _ := egress.ParseLocalTargetAddr("::1")
		got := hostprocess.CheckProcessListener(t.Context(), svc, "sess-prec", target6, port, hostprocess.ProcessOwnership{
			Lineages: []string{"command:exact-v6"},
		})
		if got.Status != hostprocess.ListenerOwned {
			t.Fatalf("exact ipv6 ours vs wildcard ipv6 foreign: got %+v, want %q", got, hostprocess.ListenerOwned)
		}
	})
}

func TestEquallyExactRealSocketsConflictLive(t *testing.T) {
	svc := hostprocess.New()
	s1, err := listenTCPWithOpts(t, "tcp4", "127.0.0.1:0", nil, true)
	testutil.FailErr(t, "listen reuseport 1", err)
	port := uint16(s1.Addr().(*net.TCPAddr).Port)

	s2, err := listenTCPWithOpts(t, "tcp4", fmt.Sprintf("127.0.0.1:%d", port), nil, true)
	testutil.FailErr(t, "listen reuseport 2", err)

	line, err := lineage.Open("command:reuseport-ours", "sess-tie")
	testutil.FailErr(t, "open lineage", err)
	t.Cleanup(func() { _ = line.Close() })

	handoffListener(t, s1, line, false)
	handoffListener(t, s2, nil, false)

	target := netip.MustParseAddr("127.0.0.1")
	got := hostprocess.CheckProcessListener(t.Context(), svc, "sess-tie", target, port, hostprocess.ProcessOwnership{
		Lineages: []string{"command:reuseport-ours"},
	})
	if got.Status != hostprocess.ListenerConflict || got.HolderKind != hostprocess.HolderForeignProcess {
		t.Fatalf("SO_REUSEPORT tie: got %+v, want foreign conflict", got)
	}
	if len(got.AnswerAddresses) != 0 {
		t.Fatalf("SO_REUSEPORT tie must not suggest conflicted address as answer, got %v", got.AnswerAddresses)
	}
}

func TestSharedSocketHeldByMultipleProcessesIsOursLive(t *testing.T) {
	svc := hostprocess.New()
	ln, err := listenTCPWithOpts(t, "tcp4", "127.0.0.1:0", nil, false)
	testutil.FailErr(t, "listen shared", err)
	t.Cleanup(func() { _ = ln.Close() })
	port := uint16(ln.Addr().(*net.TCPAddr).Port)

	line, err := lineage.Open("command:shared-ours", "sess-shared")
	testutil.FailErr(t, "open lineage", err)
	t.Cleanup(func() { _ = line.Close() })

	// Keep ln open in this foreign test process AND hand a duplicate fd to the
	// owned child so two processes hold the exact same kernel socket.
	handoffListener(t, ln, line, true)

	table, err := svc.PortHolders(t.Context(), "sess-shared", lineage.ListenerQuery{
		Protocols: []lineage.Protocol{lineage.ProtocolTCP},
		Port:      port,
	})
	testutil.FailErr(t, "port holders", err)
	if len(table.Holders) < 2 {
		t.Fatalf("expected >=2 holders for shared socket, got %+v", table.Holders)
	}
	if table.Holders[0].SocketHandle == 0 || table.Holders[0].SocketHandle != table.Holders[1].SocketHandle {
		t.Fatalf("expected shared socket holders to share non-zero SocketHandle, got %+v", table.Holders)
	}

	target := netip.MustParseAddr("127.0.0.1")
	got := hostprocess.CheckProcessListener(t.Context(), svc, "sess-shared", target, port, hostprocess.ProcessOwnership{
		Lineages: []string{"command:shared-ours"},
	})
	if got.Status != hostprocess.ListenerOwned {
		t.Fatalf("shared socket with ours among holders: got %+v, want %q", got, hostprocess.ListenerOwned)
	}
}
