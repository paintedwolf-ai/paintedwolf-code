//go:build linux

package confine_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/app/processes"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Linux reports the socket calls its supervisor refuses and the writes a floor
// refuses. Landlock has no stream of its own refusals an unprivileged process
// can read, so the record is never complete.
const liveRefusalWitness = confine.WitnessIncomplete

// A denied directory is hidden by a mount: it stats and lists as an empty one.
const deniedDirectoryIsMasked = true

// The PID namespace bounds a confined process's signals with or without
// process control; the native process_signal tool reaches outside it.
const processControlSignalsOutside = false

// registerResolvableName makes a name only the host's resolver answers: the
// plan's resolver is a local server, since /etc/resolv.conf belongs to the host.
func registerResolvableName(t *testing.T) string {
	t.Helper()
	confine.SetHostResolversForTest(t, fakeResolver(t))
	return "pw-confine-probe.example"
}

// requireLiveBoundary returns the helper that applies the host's real boundary,
// failing where Linux confinement should exist and does not.
func requireLiveBoundary(t *testing.T) string {
	t.Helper()
	return helperBinary(t, requireLinuxSandbox(t))
}

// liveBoundaryRoots adds what a confined helper needs beside roots.
func liveBoundaryRoots(roots ...string) []string { return sandboxRoots(roots...) }

// hostConnectProbe connects to each target with a raw socket so the probe
// sees the connect's own errno: "tcpstart" from a non-blocking socket,
// "tcpblocking" from a blocking one that then reads the greeting.
func hostConnectProbe(mode string) int {
	for _, target := range strings.Split(os.Getenv(linuxProbePathsEnv), "\n") {
		ap := netip.MustParseAddrPort(target)
		flags := unix.SOCK_STREAM | unix.SOCK_CLOEXEC
		if mode == "tcpstart" {
			flags |= unix.SOCK_NONBLOCK
		}
		fd, err := unix.Socket(unix.AF_INET, flags, 0)
		if err != nil {
			fmt.Println("socket:", err)
			return 2
		}
		err = unix.Connect(fd, &unix.SockaddrInet4{Addr: ap.Addr().As4(), Port: int(ap.Port())})
		switch {
		case mode == "tcpstart" && errors.Is(err, unix.EINPROGRESS):
			fmt.Printf("connect %s: EINPROGRESS\n", target)
		case errors.Is(err, unix.ECONNREFUSED):
			fmt.Printf("connect %s: ECONNREFUSED\n", target)
		case err != nil:
			fmt.Printf("connect %s: %s\n", target, errnoName(err))
		default:
			greeting := make([]byte, 64)
			n, _ := unix.Read(fd, greeting)
			fmt.Printf("connect %s: ok %s\n", target, greeting[:max(n, 0)])
		}
		_ = unix.Close(fd)
	}
	return 0
}

// stalledListener listens with a zero backlog and fills its accept queue, so
// the kernel drops every further SYN and a connect to it never completes.
func stalledListener(t *testing.T) string {
	t.Helper()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	testutil.FailErr(t, "socket", err)
	t.Cleanup(func() { _ = unix.Close(fd) })
	testutil.FailErr(t, "bind", unix.Bind(fd, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}))
	testutil.FailErr(t, "listen", unix.Listen(fd, 0))
	sa, err := unix.Getsockname(fd)
	testutil.FailErr(t, "getsockname", err)
	addr := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(sa.(*unix.SockaddrInet4).Port)).String()
	queued, err := net.Dial("tcp", addr)
	testutil.FailErr(t, "fill the accept queue", err)
	t.Cleanup(func() { _ = queued.Close() })
	return addr
}

// closedPort names a loopback port nothing listens on.
func closedPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	testutil.FailErr(t, "listen", err)
	addr := ln.Addr().String()
	testutil.FailErr(t, "close", ln.Close())
	return addr
}

func addrPort(t *testing.T, addr string) uint16 {
	t.Helper()
	ap, err := netip.ParseAddrPort(addr)
	testutil.FailErr(t, "parse "+addr, err)
	return ap.Port()
}

// An admitted stream connect runs on a host socket the supervisor connects
// for the caller. A non-blocking caller gets EINPROGRESS at once, as it would
// unconfined, even toward a peer that never answers: the supervisor does not
// wait out the kernel's handshake on the caller's behalf.
func TestLinuxAdmittedNonblockingConnectReturnsInProgress(t *testing.T) {
	self := requireLinuxSandbox(t)
	stalled, open := stalledListener(t), greeter(t, "tcp", "127.0.0.1:0").Addr().String()
	c, _ := boundConfinement(t, confine.Confinement{
		Roots: sandboxRoots(t.TempDir()), Network: confine.NetworkDeny, EgressOff: confine.EgressOffOverride,
		LoopbackConnect: true, LoopbackConnectPorts: []uint16{addrPort(t, stalled), addrPort(t, open)},
	})
	out := probeLines(t, self, *c, "tcpstart", stalled, open)
	for _, addr := range []string{stalled, open} {
		if !strings.Contains(out, "connect "+addr+": EINPROGRESS") {
			t.Fatalf("a non-blocking connect to %s did not return EINPROGRESS:\n%s", addr, out)
		}
	}
}

// A blocking caller sees the handshake's outcome from its connect call.
func TestLinuxAdmittedBlockingConnectReportsTheHandshake(t *testing.T) {
	self := requireLinuxSandbox(t)
	open, refused := greeter(t, "tcp", "127.0.0.1:0").Addr().String(), closedPort(t)
	c, _ := boundConfinement(t, confine.Confinement{
		Roots: sandboxRoots(t.TempDir()), Network: confine.NetworkDeny, EgressOff: confine.EgressOffOverride,
		LoopbackConnect: true, LoopbackConnectPorts: []uint16{addrPort(t, open), addrPort(t, refused)},
	})
	out := probeLines(t, self, *c, "tcpblocking", open, refused)
	if !strings.Contains(out, "connect "+open+": ok host") {
		t.Fatalf("a blocking connect did not reach the host listener:\n%s", out)
	}
	if !strings.Contains(out, "connect "+refused+": ECONNREFUSED") {
		t.Fatalf("a blocking connect to a closed port did not report ECONNREFUSED:\n%s", out)
	}
}

type serviceCleanups map[string]func(context.Context) error

func (s serviceCleanups) Track(name string, _ int, release func(context.Context) error) {
	s[name] = release
}

func TestLinuxCommandServicesSurviveInitiallyUnavailableBoundary(t *testing.T) {
	root := t.TempDir()
	services := serviceCleanups{}
	runtime := processes.New(slog.Default(), services)
	t.Cleanup(func() {
		for name, release := range services {
			testutil.FailErr(t, "release "+name, release(context.Background()))
		}
	})
	t.Run("boot", func(t *testing.T) {
		confine.CacheUnavailableBoundaryForTest(t)
		if confine.Available() {
			t.Fatal("expected an unavailable boundary at boot")
		}
		testutil.FailErr(t, "start egress", runtime.StartEgress(root))
		testutil.FailErr(t, "start refusal watch", runtime.StartRefusalWatch(t.Context(), root))
	})

	self := requireLinuxSandbox(t)
	var http, socks string
	for i := 0; i < 2; i++ {
		if !confine.Available() {
			t.Fatal("recovered boundary unavailable")
		}
		box, lease := proxyConfinement(t, root)
		if i == 1 && (box.ProxyAddr != http || box.SocksProxyAddr != socks) {
			t.Fatalf("broker addresses changed from %s, %s to %s, %s", http, socks, box.ProxyAddr, box.SocksProxyAddr)
		}
		http, socks = box.ProxyAddr, box.SocksProxyAddr
		status, out := linuxConfinedRun(t, self, *box, nil, "/bin/echo", "ready")
		if status.ExitStatus() != 0 || out != "ready\n" || lease.Refusals().Witness != confine.WitnessIncomplete {
			t.Fatalf("recovered command: status=%v output=%q refusals=%+v", status, out, lease.Refusals())
		}
		lease.Close(t.Context())
	}
	for _, name := range []string{"refusal-watch", "egress-broker"} {
		release := services[name]
		if release == nil {
			t.Fatalf("missing cleanup for %s", name)
		}
		testutil.FailErr(t, "stop "+name, release(t.Context()))
		delete(services, name)
	}
	for _, addr := range []string{http, socks} {
		listener, err := net.Listen("tcp", addr)
		testutil.FailErr(t, "rebind stopped broker port", err)
		testutil.FailErr(t, "close rebound port", listener.Close())
	}
}

func TestHostCapabilityProbeProcess(t *testing.T) {
	req, ok := readParentHostCapProbeRequest(os.Stdin)
	if !ok {
		return
	}
	switch req.Probe {
	case "reboot":
		// Harmless invalid magic arguments: unconfined the kernel returns
		// EINVAL/EPERM without rebooting; confined seccomp kills with SIGSYS
		// before the kernel ever evaluates the arguments.
		_, _, errno := unix.Syscall6(unix.SYS_REBOOT, 0, 0, 0, 0, 0, 0)
		fmt.Printf("os-refused:%d\n", int(errno))
		os.Exit(0)
	case "mount":
		// Empty source and target: unconfined the kernel returns an errno;
		// confined seccomp kills with SIGSYS before reaching the mount handler.
		err := unix.Mount("", "", "", 0, "")
		fmt.Printf("os-refused:%v\n", err)
		os.Exit(0)
	case "no-new-privs":
		v, err := unix.PrctlRetInt(unix.PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0)
		if err != nil {
			fmt.Fprintf(os.Stderr, "prctl: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("no-new-privs:%d\n", v)
		os.Exit(0)
	default:
		fmt.Fprintf(os.Stderr, "unknown probe %q\n", req.Probe)
		os.Exit(2)
	}
}

func runLinuxHostCapProbe(t *testing.T, self string, c confine.Confinement, confined bool, probe string) (syscall.WaitStatus, string) {
	t.Helper()
	testBin, err := os.Executable()
	testutil.FailErr(t, "locate test executable", err)
	payload := encodeHostCapProbeRequest(t, hostCapProbeRequest{Probe: probe})

	var cmd *exec.Cmd
	var cleanup func()
	if !confined {
		cmd = exec.CommandContext(t.Context(), testBin, hostCapProbeTestFlag)
		cleanup = func() {}
	} else {
		c.Roots = liveBoundaryRoots(c.Roots...)
		cmd, cleanup, err = confinetest.Command(t.Context(), self, testBin, []string{hostCapProbeTestFlag}, c)
		testutil.FailErr(t, "build confined host capability probe", err)
	}
	defer cleanup()
	cmd.Env = append(cmd.Environ(), hostCapProbeStdinEnv+"=1")
	cmd.Stdin = bytes.NewReader(payload)
	out, _ := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		t.Fatalf("linux host capability probe %q (confined=%v) did not start: %s", probe, confined, string(out))
	}
	return cmd.ProcessState.Sys().(syscall.WaitStatus), string(out)
}

func verifyPlatformHostCapabilities(t *testing.T, self string, c confine.Confinement, _ string) {
	t.Helper()
	for _, probe := range []string{"reboot", "mount"} {
		t.Run("seccomp/"+probe, func(t *testing.T) {
			unconfinedStatus, unconfinedOut := runLinuxHostCapProbe(t, self, c, false, probe)
			if !unconfinedStatus.Exited() || unconfinedStatus.ExitStatus() != 0 || !strings.Contains(unconfinedOut, "os-refused:") {
				t.Fatalf("unconfined %s control did not reach OS refusal: status=%v out=%q", probe, unconfinedStatus, unconfinedOut)
			}
			confinedStatus, confinedOut := runLinuxHostCapProbe(t, self, c, true, probe)
			if !confinedStatus.Signaled() || confinedStatus.Signal() != unix.SIGSYS {
				t.Fatalf("confined %s: want death by SIGSYS, got status=%v out=%q", probe, confinedStatus, confinedOut)
			}
			if strings.Contains(confinedOut, "os-refused:") {
				t.Fatalf("confined %s reached OS refusal instead of sandbox seccomp kill: status=%v out=%q", probe, confinedStatus, confinedOut)
			}
		})
	}

	t.Run("no-new-privs", func(t *testing.T) {
		status, out := runLinuxHostCapProbe(t, self, c, true, "no-new-privs")
		if !status.Exited() || status.ExitStatus() != 0 || !strings.Contains(out, "no-new-privs:1") {
			t.Fatalf("confined process must have PR_SET_NO_NEW_PRIVS=1: status=%v out=%q", status, out)
		}
	})
}
