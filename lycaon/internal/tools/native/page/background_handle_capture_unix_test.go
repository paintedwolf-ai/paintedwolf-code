//go:build unix

package page_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/browser/pagesession"
	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/page"
	"github.com/lycaon/lycaon/internal/toolschema"
)

type unwatchedJobs struct{}

func (unwatchedJobs) WatchCommand(context.Context, tools.ToolContext, string) error { return nil }

func reserveFreeLoopbackPort(t *testing.T, network, addr string) uint16 {
	t.Helper()
	ln, err := net.Listen(network, addr)
	testutil.FailErr(t, "reserve loopback port", err)
	port := uint16(ln.Addr().(*net.TCPAddr).Port)
	_ = ln.Close()
	return port
}

func waitForTCPListener(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("TCP listener at %s did not become reachable in time", addr)
}

func startBackgroundCommand(t *testing.T, f *programtest.Fixture, cmd string, listenPorts ...uint16) string {
	t.Helper()
	f.Configure = func(tc *tools.ToolContext) {
		if len(listenPorts) > 0 {
			tc.Local.LocalListenGranted = true
			tc.Local.LocalListenPorts = listenPorts
		}
	}
	raw, err := f.Call(t, t.Context(), cmd)
	testutil.FailErr(t, "launch background command", err)
	var outcome struct {
		BackgroundJobs []struct {
			Handle string `json:"handle"`
		} `json:"background_jobs"`
	}
	testutil.FailErr(t, "decode command result", json.Unmarshal([]byte(raw), &outcome))
	if len(outcome.BackgroundJobs) == 0 {
		t.Fatalf("expected background job handle from %q, got %s", cmd, raw)
	}
	handle := outcome.BackgroundJobs[len(outcome.BackgroundJobs)-1].Handle
	t.Cleanup(func() {
		_, _ = f.Background.Lifecycle.Stop(f.Session, handle, bgprocess.TerminationStoppedByAgent)
	})
	return handle
}

func TestDocumentedBackgroundCommandYieldsHandleAcceptedByCapturePage(t *testing.T) {
	schemasDir := filepath.Join("..", "..", "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas")
	cfg, err := toolschema.LoadSchemaDir(schemasDir)
	testutil.FailErr(t, "load tool schemas", err)

	cmdMeta, ok := cfg.Tools["command"]
	if !ok {
		t.Fatal("command schema missing")
	}
	if err := tools.ValidateToolArgs(cmdMeta.Schema, map[string]any{
		"command":    "external -- /bin/sh -c 'sleep 5'",
		"background": true,
	}); err == nil {
		t.Fatal("expected command schema to reject unknown background field")
	}

	bgCmd := "external -- /bin/sh -c 'sleep 5' &"
	if err := tools.ValidateToolArgs(cmdMeta.Schema, map[string]any{
		"command": bgCmd,
	}); err != nil {
		testutil.FailErr(t, "command schema rejected documented trailing-& call", err)
	}

	f := programtest.New(t, programtest.Options{})
	f.Runtime.SetDerivedWatches(unwatchedJobs{})
	handle := startBackgroundCommand(t, f, bgCmd)

	captureMeta, ok := cfg.Tools["capture_page"]
	if !ok {
		t.Fatal("capture_page schema missing")
	}
	unusedPort := reserveFreeLoopbackPort(t, "tcp4", "127.0.0.1:0")
	captureArgs := map[string]any{
		"url":            fmt.Sprintf("http://127.0.0.1:%d/", unusedPort),
		"process_handle": handle,
	}
	if err := tools.ValidateToolArgs(captureMeta.Schema, captureArgs); err != nil {
		testutil.FailErr(t, "capture_page schema rejected background handle", err)
	}

	// A running background job that is not listening on the target port must be refused.
	handler := page.CaptureHandler(nil, f.Background, nil)
	tctx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: f.Session}}
	tctx.Local.LoopbackConnectGranted, tctx.Local.LoopbackConnectPorts = true, []uint16{unusedPort}
	_, err = handler(t.Context(), captureArgs, tctx)
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.CaptureProcessNotListening {
		t.Fatalf("capture_page with non-listening handle %q = %v, want %s", handle, err, policycode.CaptureProcessNotListening)
	}

	// After stopping the background job and waiting for it to exit,
	// the same capture_page call must reject with CaptureProcessNotRunning.
	exited := make(chan struct{})
	f.Background.Lifecycle.OnExit(f.Session, handle, func() { close(exited) })
	_, stopErr := f.Background.Lifecycle.Stop(f.Session, handle, bgprocess.TerminationStoppedByAgent)
	testutil.FailErr(t, "stop background command", stopErr)
	select {
	case <-exited:
	case <-t.Context().Done():
		t.Fatalf("background command %q did not exit after stop: %v", handle, t.Context().Err())
	}
	_, err = handler(t.Context(), captureArgs, tctx)
	reject = nil
	if !errors.As(err, &reject) || reject.Code != policycode.CaptureProcessNotRunning {
		t.Fatalf("capture_page after stop = %v, want %s", err, policycode.CaptureProcessNotRunning)
	}
}

func TestPageToolsVerifyRealLineageListenersLive(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is required to open a real TCP listener")
	}

	f := programtest.New(t, programtest.Options{})
	f.Runtime.SetDerivedWatches(unwatchedJobs{})
	pages := pagesession.NewRegistry(pagesession.DefaultConfig())
	t.Cleanup(func() { pages.Close(t.Context()) })

	captureHandler := page.CaptureHandler(nil, f.Background, nil)
	openHandler := page.OpenHandler(nil, pages, f.Background, nil)
	measureHandler := page.MeasureHandler(nil, pages, f.Background)

	assertPassesListenerCheck := func(t *testing.T, urlStr, handle string, port uint16) {
		t.Helper()
		tctx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: f.Session}}
		tctx.Local.LoopbackConnectGranted, tctx.Local.LoopbackConnectPorts = true, []uint16{port}
		for _, item := range []struct {
			name    string
			handler tools.ToolHandler
			args    map[string]any
		}{
			{"capture_page", captureHandler, map[string]any{"url": urlStr, "process_handle": handle}},
			{"page_open", openHandler, map[string]any{"url": urlStr, "process_handle": handle}},
			{"measure_page", measureHandler, map[string]any{"url": urlStr, "process_handle": handle, "selectors": []string{"body"}}},
		} {
			_, err := item.handler(t.Context(), item.args, tctx)
			var rej *toolrejection.ToolReject
			if !errors.As(err, &rej) || rej.Code != policycode.BrowserUnavailable {
				t.Fatalf("%s(%s, %s) = %v, want %s (passing listener check)", item.name, urlStr, handle, err, policycode.BrowserUnavailable)
			}
		}
	}

	assertRefusesConflict := func(t *testing.T, urlStr, handle string, port uint16) {
		t.Helper()
		tctx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: f.Session}}
		tctx.Local.LoopbackConnectGranted, tctx.Local.LoopbackConnectPorts = true, []uint16{port}
		for _, item := range []struct {
			name    string
			handler tools.ToolHandler
			args    map[string]any
		}{
			{"capture_page", captureHandler, map[string]any{"url": urlStr, "process_handle": handle}},
			{"page_open", openHandler, map[string]any{"url": urlStr, "process_handle": handle}},
			{"measure_page", measureHandler, map[string]any{"url": urlStr, "process_handle": handle, "selectors": []string{"body"}}},
		} {
			_, err := item.handler(t.Context(), item.args, tctx)
			var rej *toolrejection.ToolReject
			if !errors.As(err, &rej) || rej.Code != policycode.CaptureProcessPortConflict {
				t.Fatalf("%s(%s, %s) = %v, want %s", item.name, urlStr, handle, err, policycode.CaptureProcessPortConflict)
			}
			if rej.Data["port"] != strconv.Itoa(int(port)) || rej.Data["holder_kind"] != string(hostprocess.HolderForeignProcess) {
				t.Fatalf("%s conflict data = %+v", item.name, rej.Data)
			}
		}
	}

	t.Run("port held only by ours", func(t *testing.T) {
		port := reserveFreeLoopbackPort(t, "tcp4", "127.0.0.1:0")
		pyCode := fmt.Sprintf("import socket, time; s=socket.socket(socket.AF_INET, socket.SOCK_STREAM); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); s.bind(('127.0.0.1', %d)); s.listen(5); time.sleep(30)", port)
		handle := startBackgroundCommand(t, f, fmt.Sprintf("external -- %s -c %q &", python, pyCode), port)
		waitForTCPListener(t, fmt.Sprintf("127.0.0.1:%d", port))
		assertPassesListenerCheck(t, fmt.Sprintf("http://127.0.0.1:%d/", port), handle, port)
		assertPassesListenerCheck(t, fmt.Sprintf("http://localhost:%d/", port), handle, port)
	})

	t.Run("port held by child of ours", func(t *testing.T) {
		port := reserveFreeLoopbackPort(t, "tcp4", "127.0.0.1:0")
		pyCode := fmt.Sprintf("import socket, time; s=socket.socket(socket.AF_INET, socket.SOCK_STREAM); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); s.bind(('127.0.0.1', %d)); s.listen(5); time.sleep(30)", port)
		// /bin/sh spawns python3 as a child process without exec, so the child holds the socket.
		shScript := fmt.Sprintf("%s -c %q & wait", python, pyCode)
		handle := startBackgroundCommand(t, f, fmt.Sprintf("external -- /bin/sh -c %q &", shScript), port)
		waitForTCPListener(t, fmt.Sprintf("127.0.0.1:%d", port))
		assertPassesListenerCheck(t, fmt.Sprintf("http://127.0.0.1:%d/", port), handle, port)
	})

	t.Run("foreign program on other address family conflicts", func(t *testing.T) {
		// Foreign listener (this test process, outside the session's lineage) holds IPv4 127.0.0.1:port.
		foreignLn, err := net.Listen("tcp4", "127.0.0.1:0")
		testutil.FailErr(t, "listen foreign ipv4", err)
		t.Cleanup(func() { _ = foreignLn.Close() })
		port := uint16(foreignLn.Addr().(*net.TCPAddr).Port)

		// Verify IPv6 loopback is available on this host for the cross-family bind.
		probe6, err6 := net.Listen("tcp6", fmt.Sprintf("[::1]:%d", port))
		if err6 != nil {
			t.Skipf("IPv6 loopback [::1]:%d unavailable alongside IPv4 on this host: %v", port, err6)
		}
		_ = probe6.Close()

		pyCode := fmt.Sprintf("import socket, time; s=socket.socket(socket.AF_INET6, socket.SOCK_STREAM); s.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); s.bind(('::1', %d)); s.listen(5); time.sleep(30)", port)
		handle := startBackgroundCommand(t, f, fmt.Sprintf("external -- %s -c %q &", python, pyCode), port)
		waitForTCPListener(t, fmt.Sprintf("[::1]:%d", port))

		// localhost and 127.0.0.1 can hit the foreign IPv4 listener -> must refuse!
		assertRefusesConflict(t, fmt.Sprintf("http://localhost:%d/", port), handle, port)
		assertRefusesConflict(t, fmt.Sprintf("http://127.0.0.1:%d/", port), handle, port)
		// Explicit [::1] reaches only our IPv6 listener -> allowed!
		assertPassesListenerCheck(t, fmt.Sprintf("http://[::1]:%d/", port), handle, port)
	})
}

func TestPageToolsPrecedenceAndExternalServiceLive(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is required to open a real TCP listener")
	}

	f := programtest.New(t, programtest.Options{})
	f.Runtime.SetDerivedWatches(unwatchedJobs{})
	pages := pagesession.NewRegistry(pagesession.DefaultConfig())
	t.Cleanup(func() { pages.Close(t.Context()) })

	captureHandler := page.CaptureHandler(nil, f.Background, nil)
	openHandler := page.OpenHandler(nil, pages, f.Background, nil)
	measureHandler := page.MeasureHandler(nil, pages, f.Background)

	t.Run("exact ipv4 ours passes beside foreign wildcard ipv4 listener", func(t *testing.T) {
		reusePort := runtime.GOOS == "linux"
		lc := net.ListenConfig{
			Control: func(_, _ string, c syscall.RawConn) error {
				var ctrlErr error
				if err := c.Control(func(fd uintptr) {
					if err := unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err != nil {
						ctrlErr = err
						return
					}
					if reusePort {
						ctrlErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
					}
				}); err != nil {
					return err
				}
				return ctrlErr
			},
		}
		foreignWild, err := lc.Listen(t.Context(), "tcp4", "0.0.0.0:0")
		testutil.FailErr(t, "listen foreign 0.0.0.0", err)
		t.Cleanup(func() { _ = foreignWild.Close() })
		go func() {
			for {
				c, err := foreignWild.Accept()
				if err != nil {
					return
				}
				_, _ = c.Write([]byte("foreign\n"))
				_ = c.Close()
			}
		}()
		port := uint16(foreignWild.Addr().(*net.TCPAddr).Port)

		reuseLine := ""
		if reusePort {
			reuseLine = "s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEPORT, 1); "
		}
		pyCode := fmt.Sprintf("import socket; s=socket.socket(socket.AF_INET, socket.SOCK_STREAM); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); %ss.bind(('127.0.0.1', %d)); s.listen(5); [c.sendall(b'ours') or c.close() for c,_ in iter(s.accept, None)]", reuseLine, port)
		handle := startBackgroundCommand(t, f, fmt.Sprintf("external -- %s -c %q &", python, pyCode), port)

		addr := fmt.Sprintf("127.0.0.1:%d", port)
		deadline := time.Now().Add(5 * time.Second)
		reachedOurs := false
		for time.Now().Before(deadline) {
			conn, err := net.DialTimeout("tcp4", addr, 100*time.Millisecond)
			if err == nil {
				_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
				buf := make([]byte, 16)
				n, _ := conn.Read(buf)
				_ = conn.Close()
				if string(buf[:n]) == "ours" {
					reachedOurs = true
					break
				}
			}
			time.Sleep(25 * time.Millisecond)
		}
		if !reachedOurs {
			t.Fatalf("our exact listener at %s never answered", addr)
		}

		// http://127.0.0.1:port reaches our exact listener over the foreign wildcard -> allowed!
		urlStr := fmt.Sprintf("http://127.0.0.1:%d/", port)
		tctx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: f.Session}}
		tctx.Local.LoopbackConnectGranted, tctx.Local.LoopbackConnectPorts = true, []uint16{port}
		for _, item := range []struct {
			name    string
			handler tools.ToolHandler
			args    map[string]any
		}{
			{"capture_page", captureHandler, map[string]any{"url": urlStr, "process_handle": handle}},
			{"page_open", openHandler, map[string]any{"url": urlStr, "process_handle": handle}},
			{"measure_page", measureHandler, map[string]any{"url": urlStr, "process_handle": handle, "selectors": []string{"body"}}},
		} {
			_, err := item.handler(t.Context(), item.args, tctx)
			var rej *toolrejection.ToolReject
			if !errors.As(err, &rej) || rej.Code != policycode.BrowserUnavailable {
				t.Fatalf("%s(%s, %s) = %v, want %s (passing listener check)", item.name, urlStr, handle, err, policycode.BrowserUnavailable)
			}
		}
	})

	t.Run("external service holds port while ours listens nowhere", func(t *testing.T) {
		foreignLn, err := net.Listen("tcp4", "127.0.0.1:0")
		testutil.FailErr(t, "listen foreign service", err)
		t.Cleanup(func() { _ = foreignLn.Close() })
		port := uint16(foreignLn.Addr().(*net.TCPAddr).Port)

		// Running background handle that does not bind the port itself (like a wrapper
		// whose port is served by another service).
		handle := startBackgroundCommand(t, f, "external -- /bin/sh -c 'sleep 30' &")
		urlStr := fmt.Sprintf("http://127.0.0.1:%d/", port)

		tctx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: f.Session}}
		tctx.Local.LoopbackConnectGranted, tctx.Local.LoopbackConnectPorts = true, []uint16{port}
		_, err = captureHandler(t.Context(), map[string]any{"url": urlStr, "process_handle": handle}, tctx)
		var rej *toolrejection.ToolReject
		if !errors.As(err, &rej) || rej.Code != policycode.CaptureProcessPortConflict {
			t.Fatalf("capture_page with external service = %v, want %s", err, policycode.CaptureProcessPortConflict)
		}
		if _, hasOwned := rej.Data["owned_addresses"]; hasOwned {
			t.Fatalf("expected no owned_addresses when ours listens nowhere, got %+v", rej.Data)
		}
		// Calling without process_handle is allowed by the host.
		_, err = captureHandler(t.Context(), map[string]any{"url": urlStr}, tctx)
		rej = nil
		if !errors.As(err, &rej) || rej.Code != policycode.BrowserUnavailable {
			t.Fatalf("capture_page without process_handle = %v, want %s", err, policycode.BrowserUnavailable)
		}
	})
}
