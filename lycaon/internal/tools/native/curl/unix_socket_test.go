//go:build darwin || linux

package curl

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func listenSocket(t *testing.T, handler http.HandlerFunc) (string, net.Listener) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "pw-curl-sock-") //nolint:usetesting // Unix socket addresses have a kernel byte limit.
	testutil.FailErr(t, "create socket dir", err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "d.sock")
	listener, err := net.Listen("unix", path)
	testutil.FailErr(t, "listen", err)
	listener.(*net.UnixListener).SetUnlinkOnClose(false)
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: handler}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return path, listener
}

// The socket is the request's destination: it is reviewed as the operation's
// socket argument, the URL host derives no loopback port, and no file target
// names it.
func TestCurlUnixSocketIsReviewedAsTheDestination(t *testing.T) {
	h := newHarness(t)
	for operand, want := range map[string]string{
		"/run/daemon.sock": "/run/daemon.sock",
		"daemon.sock":      filepath.Join(h.program.Paths.Cwd().Abs, "daemon.sock"),
	} {
		prepared, _, err := h.prepare("--unix-socket", operand, "http://localhost/version")
		testutil.FailErr(t, "prepare "+operand, err)
		if len(prepared.LoopbackPorts) != 0 {
			t.Errorf("%s: loopback ports %v for a socket request", operand, prepared.LoopbackPorts)
		}
		for _, target := range prepared.Review.PathTargets {
			if filepath.Base(target.Path) == "daemon.sock" {
				t.Errorf("%s: socket listed as a file target", operand)
			}
		}
		if got := prepared.Review.Arguments()["unix_socket"]; got != want {
			t.Errorf("%s: reviewed unix_socket = %v, want %s", operand, got, want)
		}
	}
	if prepared, _, err := h.prepare("http://localhost/version"); err != nil || len(prepared.LoopbackPorts) != 1 {
		t.Fatalf("a loopback URL without a socket lost its port: %v %v", prepared.LoopbackPorts, err)
	}
}

// reviewSocket gives h the socket as the executor retains a reviewed argument.
func (h *harness) reviewSocket(path string) context.Context {
	h.t.Helper()
	ctx, scope := socketref.WithScope(h.t.Context())
	h.t.Cleanup(scope.Close)
	h.t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(filepath.Dir(path), "state"))
	grant, err := confine.ResolveSocketRequest(path)
	testutil.FailErr(h.t, "resolve socket", err)
	grant.Binding.Enforcement = socketref.RetainedObject
	grant, err = confine.CaptureSocketGrant(ctx, grant)
	testutil.FailErr(h.t, "retain reviewed socket", err)
	h.tc.Socket.SocketGrants = []confine.SocketGrant{grant}
	h.tc.Socket.DurableSocketGrants = []confine.SocketGrant{grant}
	return ctx
}

// A service that goes away after it answered a redirect leaves the answered
// request behind; one that was never there leaves nothing.
func TestCurlUnixSocketGoneAfterARedirectKeepsTheAnsweredRequest(t *testing.T) {
	h := newHarness(t)
	service := make(chan net.Listener, 1)
	path, listener := listenSocket(t, func(w http.ResponseWriter, r *http.Request) {
		_ = (<-service).Close()
		w.Header().Set("Connection", "close")
		http.Redirect(w, r, "/next", http.StatusTemporaryRedirect)
	})
	service <- listener
	ctx := h.reviewSocket(path)
	args := []string{"-sS", "-L", "-X", http.MethodDelete, "--unix-socket", path, "http://localhost/item"}
	for _, want := range []toolcontract.EffectCertainty{toolcontract.EffectCompleted, toolcontract.EffectNone} {
		r := h.curl(ctx, args...)
		if r.result.Terminal != toolcontract.ProducerRefused || r.result.StopCode != policycode.SandboxSocketPathChanged || r.result.EffectCertainty != want {
			t.Fatalf("settled %+v %v, want %s", r.result, r.err, want)
		}
	}
}

func TestCurlUnixSocketReachesItsReviewedService(t *testing.T) {
	h := newHarness(t)
	path, _ := listenSocket(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "daemon "+r.Host+r.URL.Path)
	})
	refused := h.curl(t.Context(), "-s", "--unix-socket", path, "http://localhost/version")
	if reject := toolrejection.AsToolReject(refused.err); reject == nil || reject.Code != policycode.SandboxSocketPermitRequired {
		t.Fatalf("unreviewed socket: %v", refused.err)
	}
	ctx := h.reviewSocket(path)
	r := h.curl(ctx, "-s", "--max-time", "5", "--unix-socket", path, "http://localhost/version")
	testutil.FailErr(t, "reviewed socket request", r.err)
	if r.result.Status != 0 || r.stdout != "daemon localhost/version" {
		t.Fatalf("socket request = %+v stdout %q", r.result, r.stdout)
	}
}
