//go:build darwin

package confine_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sandboxmark"
	"github.com/lycaon/lycaon/internal/socketref"
	confinefixture "github.com/lycaon/lycaon/internal/testsetup/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

const ownSocketServerPerl = `
use strict;
use warnings;
use IO::Socket::UNIX;
use IO::Select;
$| = 1;
my $tag = shift @ARGV;
my $sel = IO::Select->new();
for my $path (@ARGV) {
    unlink $path if -e $path;
    my $srv = IO::Socket::UNIX->new(Type => SOCK_STREAM, Local => $path, Listen => 16)
        or die "listen $path: $!";
    $sel->add($srv);
}
print "READY\n";
while (my @ready = $sel->can_read()) {
    for my $srv (@ready) {
        my $client = $srv->accept() or next;
        print $client "OK:$tag\n";
        close $client;
    }
}
`

const ownSocketClientPerl = `
use strict;
use warnings;
use IO::Socket::UNIX;
my $path = $ENV{PW_TEST_SOCK} // $ARGV[0];
my $sock = IO::Socket::UNIX->new(Type => SOCK_STREAM, Peer => $path)
    or die "connect $path: $!";
my $line = <$sock>;
close $sock;
die "empty reply" unless defined $line;
print $line;
`

type confinedServerHandle struct {
	cmd     *exec.Cmd
	mark    sandboxmark.Launch
	lease   *confine.ActionLease
	cleanup func()
	stopped atomic.Bool
}

func (h *confinedServerHandle) stop(ctx context.Context) {
	if !h.stopped.CompareAndSwap(false, true) {
		return
	}
	if h.cmd != nil && h.cmd.Process != nil {
		_ = h.cmd.Process.Kill()
		_ = h.cmd.Wait()
	}
	_ = h.mark.Settle()
	h.mark.Remove()
	if h.cleanup != nil {
		h.cleanup()
	}
	if h.lease != nil {
		h.lease.Close(ctx)
	}
}

func startConfinedSocketServer(t *testing.T, self string, c confine.Confinement, projectID, chatID, tag string, paths ...string) *confinedServerHandle {
	t.Helper()
	c.ProjectID = projectID
	lease, err := confine.BindAction(&c, confine.EgressCommand{
		ProjectID:     projectID,
		SessionID:     chatID,
		RootSessionID: chatID,
		ToolName:      "command",
		CommandLine:   "perl server",
	})
	testutil.FailErr(t, "bind server action", err)
	mark, err := sandboxmark.NewLaunch()
	testutil.FailErr(t, "create server launch mark", err)
	args := append([]string{"-e", ownSocketServerPerl, tag}, paths...)
	cmd, cleanup, err := confine.CommandWithLaunchMark(t.Context(), self, "/usr/bin/perl", args, c, mark)
	if err != nil {
		mark.Remove()
		lease.Close(t.Context())
		testutil.FailErr(t, "build confined server command", err)
	}
	stdout, err := cmd.StdoutPipe()
	testutil.FailErr(t, "server stdout pipe", err)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	testutil.FailErr(t, "start confined server", cmd.Start())
	handle := &confinedServerHandle{cmd: cmd, mark: mark, lease: lease, cleanup: cleanup}
	t.Cleanup(func() { handle.stop(context.Background()) })

	ready := make(chan error, 1)
	go func() {
		line, readErr := bufio.NewReader(stdout).ReadString('\n')
		if readErr != nil {
			ready <- fmt.Errorf("read server readiness: %w (stderr=%s)", readErr, stderr.String())
			return
		}
		if strings.TrimSpace(line) != "READY" {
			ready <- fmt.Errorf("unexpected server readiness %q (stderr=%s)", line, stderr.String())
			return
		}
		ready <- nil
	}()
	select {
	case err := <-ready:
		testutil.FailErr(t, "wait for confined server", err)
	case <-time.After(10 * time.Second):
		t.Fatalf("confined server did not become ready (stderr=%s)", stderr.String())
	}
	return handle
}

func runConfinedSocketClient(t *testing.T, self string, c *confine.Confinement, args, env []string) (int, string) {
	t.Helper()
	resolvedArgs, resolvedEnv, err := confine.ResolveSocketArguments(c, args, env)
	testutil.FailErr(t, "resolve socket arguments", err)
	mark, err := sandboxmark.NewLaunch()
	testutil.FailErr(t, "create client launch mark", err)
	defer func() {
		_ = mark.Settle()
		mark.Remove()
	}()
	cmd, cleanup, err := confine.CommandWithLaunchMark(t.Context(), self, "/usr/bin/perl", resolvedArgs, *c, mark)
	testutil.FailErr(t, "build confined client command", err)
	defer cleanup()
	if len(resolvedEnv) > 0 {
		cmd.Env = append(os.Environ(), resolvedEnv...)
	}
	out, runErr := cmd.CombinedOutput()
	if runErr == nil {
		return 0, string(out)
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		return exitErr.ExitCode(), string(out)
	}
	t.Fatalf("run confined client: %v (%s)", runErr, string(out))
	return -1, string(out)
}

func hasOwnSocket(own []confine.OwnSocket, path string) bool {
	canonical := fspath.CanonicalPath(path)
	for _, s := range own {
		if s.Path == path || (canonical != "" && s.Path == canonical) {
			return true
		}
	}
	return false
}

func TestDarwinOwnSocketsSameChatByReference(t *testing.T) {
	self := requireLiveBoundary(t)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(shortTempDir(t), "state"))

	for _, tc := range []struct {
		name         string
		useScratch   bool
		useEnv       bool
		project, chat string
	}{
		{"session scratch arg", true, false, "proj-own-1", "chat-a"},
		{"write grant arg", false, false, "proj-own-2", "chat-a"},
		{"write grant env", false, true, "proj-own-3", "chat-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := shortTempDir(t)
			sockPath := filepath.Join(dir, "srv.sock")
			canonical := fspath.CanonicalPath(sockPath)
			var base confine.Confinement
			if tc.useScratch {
				base = confine.Confinement{
					ProjectID:  tc.project,
					Workspaces: confine.WorkspaceRoots{SessionScratch: dir},
					Network:    confine.NetworkDeny,
				}
			} else {
				base = confine.Confinement{
					ProjectID:         tc.project,
					Roots:             []string{shortTempDir(t)},
					GrantedWriteRoots: []string{dir},
					Network:           confine.NetworkDeny,
				}
			}

			srv := startConfinedSocketServer(t, self, base, tc.project, tc.chat, "same-chat", sockPath)
			defer srv.stop(t.Context())

			clientConf := base
			lease, err := confine.BindAction(&clientConf, confine.EgressCommand{
				ProjectID:     tc.project,
				SessionID:     tc.chat,
				RootSessionID: tc.chat,
				ToolName:      "command",
				CommandLine:   "perl client",
			})
			testutil.FailErr(t, "bind client action", err)
			defer lease.Close(t.Context())

			if len(clientConf.SocketGrants) != 0 {
				t.Fatalf("expected 0 reviewed socket grants, got %d", len(clientConf.SocketGrants))
			}
			if !hasOwnSocket(clientConf.OwnSockets, sockPath) {
				t.Fatalf("OwnSockets = %+v, want %s", clientConf.OwnSockets, canonical)
			}

			profile, err := confine.BuildSeatbeltProfile(clientConf)
			testutil.FailErr(t, "render client seatbelt profile", err)
			if strings.Contains(profile, "(allow network-outbound (literal \""+canonical+"\"))") {
				t.Fatalf("profile illegally contains raw pathname connect rule for %s", canonical)
			}

			ref, _ := confine.SocketEndpointReferences(canonical)
			if ref == "" {
				t.Fatalf("empty socket reference for %s", canonical)
			}
			var args, env []string
			if tc.useEnv {
				args = []string{"-e", ownSocketClientPerl}
				env = []string{"PW_TEST_SOCK=" + ref}
			} else {
				args = []string{"-e", ownSocketClientPerl, ref}
			}
			code, out := runConfinedSocketClient(t, self, &clientConf, args, env)
			if code != 0 || strings.TrimSpace(out) != "OK:same-chat" {
				t.Fatalf("client exit=%d out=%q, want 0 / OK:same-chat", code, out)
			}
		})
	}
}

func TestDarwinOwnSocketsRawPathRefusedWithReferenceFact(t *testing.T) {
	self := requireLiveBoundary(t)
	confinefixture.RequireRefusalReports(t)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(shortTempDir(t), "state"))

	dir := shortTempDir(t)
	sockPath := filepath.Join(dir, "raw.sock")
	canonical := fspath.CanonicalPath(sockPath)
	base := confine.Confinement{
		ProjectID:  "proj-raw",
		Workspaces: confine.WorkspaceRoots{SessionScratch: dir},
		Network:    confine.NetworkDeny,
	}

	srv := startConfinedSocketServer(t, self, base, "proj-raw", "chat-raw", "raw", sockPath)
	defer srv.stop(t.Context())

	clientConf := base
	lease, err := confine.BindAction(&clientConf, confine.EgressCommand{
		ProjectID:     "proj-raw",
		SessionID:     "chat-raw",
		RootSessionID: "chat-raw",
		ToolName:      "command",
		CommandLine:   "perl raw client",
	})
	testutil.FailErr(t, "bind raw client action", err)
	defer lease.Close(t.Context())

	if !hasOwnSocket(clientConf.OwnSockets, sockPath) {
		t.Fatalf("OwnSockets = %+v, want %s", clientConf.OwnSockets, canonical)
	}

	code, out := runConfinedSocketClient(t, self, &clientConf, []string{"-e", ownSocketClientPerl, canonical}, nil)
	if code == 0 {
		t.Fatalf("raw-path connect unexpectedly succeeded: %s", out)
	}

	refusals := lease.SettledRefusals(t.Context())
	refused, ok := findRefusal(refusals, "network-outbound", canonical)
	if !ok {
		t.Fatalf("raw-path refusal for %s did not reach action: %+v", canonical, refusals.Refusals)
	}
	wantRef, _ := confine.SocketEndpointReferences(canonical)
	if !refused.OwnSocketReferenceAvailable || refused.OwnSocketReference != wantRef {
		t.Fatalf("refusal = %+v, want OwnSocketReferenceAvailable=true and OwnSocketReference=%q", refused, wantRef)
	}
}

func TestDarwinOwnSocketsAnotherChatGetsNoReference(t *testing.T) {
	self := requireLiveBoundary(t)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(shortTempDir(t), "state"))

	sharedDir := shortTempDir(t)
	sockPath := filepath.Join(sharedDir, "chat-a.sock")
	canonical := fspath.CanonicalPath(sockPath)
	base := confine.Confinement{
		ProjectID:         "proj-cross-chat",
		Roots:             []string{shortTempDir(t)},
		GrantedWriteRoots: []string{sharedDir},
		Network:           confine.NetworkDeny,
	}

	srv := startConfinedSocketServer(t, self, base, "proj-cross-chat", "chat-a", "chat-a", sockPath)
	defer srv.stop(t.Context())

	chatBConf := base
	leaseB, err := confine.BindAction(&chatBConf, confine.EgressCommand{
		ProjectID:     "proj-cross-chat",
		SessionID:     "chat-b",
		RootSessionID: "chat-b",
		ToolName:      "command",
		CommandLine:   "perl chat-b client",
	})
	testutil.FailErr(t, "bind chat-b action", err)
	defer leaseB.Close(t.Context())

	if hasOwnSocket(chatBConf.OwnSockets, sockPath) {
		t.Fatalf("chat B unexpectedly received OwnSockets entry for chat A's socket: %+v", chatBConf.OwnSockets)
	}
	ref, _ := confine.SocketEndpointReferences(canonical)
	_, _, err = confine.ResolveSocketArguments(&chatBConf, []string{"-e", ownSocketClientPerl, ref}, nil)
	var resolveErr *confine.SocketResolveError
	if !errors.As(err, &resolveErr) || resolveErr.Code != confine.SocketResolveChanged {
		t.Fatalf("chat B ResolveSocketArguments = %v, want SocketResolveChanged", err)
	}
}

func TestDarwinOwnSocketsForeignSocketMovedOntoNameRefused(t *testing.T) {
	self := requireLiveBoundary(t)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(shortTempDir(t), "state"))

	dir := shortTempDir(t)
	ownPath := filepath.Join(dir, "own.sock")
	foreignPath := filepath.Join(dir, "foreign.sock")
	canonicalOwn := fspath.CanonicalPath(ownPath)
	base := confine.Confinement{
		ProjectID:         "proj-foreign-move",
		Roots:             []string{shortTempDir(t)},
		GrantedWriteRoots: []string{dir},
		Network:           confine.NetworkDeny,
	}

	// Start an unconfined foreign listener inside the chat's writable folder.
	foreignListener, err := net.Listen("unix", foreignPath)
	testutil.FailErr(t, "listen foreign socket", err)
	defer foreignListener.Close()
	var foreignBytes atomic.Int64
	go func() {
		for {
			conn, acceptErr := foreignListener.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				n, _ := io.Copy(io.Discard, c)
				foreignBytes.Add(n)
				_, _ = c.Write([]byte("FOREIGN\n"))
			}(conn)
		}
	}()

	// Start chat's own server at ownPath.
	srv := startConfinedSocketServer(t, self, base, "proj-foreign-move", "chat-a", "own", ownPath)
	defer srv.stop(t.Context())

	// A confined command renames foreignPath onto ownPath before the client launch.
	code, out := confinedRun(t, self, base, "/bin/mv", "-f", foreignPath, ownPath)
	if code != 0 {
		t.Fatalf("confined rename failed: code=%d out=%s", code, out)
	}

	// Bind client launch: the chat's server is still listening (kernel sun_path still says ownPath),
	// so BindAction captures ownPath (now pointing to the foreign socket inode).
	clientConf := base
	lease, err := confine.BindAction(&clientConf, confine.EgressCommand{
		ProjectID:     "proj-foreign-move",
		SessionID:     "chat-a",
		RootSessionID: "chat-a",
		ToolName:      "command",
		CommandLine:   "perl client after foreign move",
	})
	testutil.FailErr(t, "bind client action", err)
	defer lease.Close(t.Context())

	if !hasOwnSocket(clientConf.OwnSockets, ownPath) {
		t.Fatalf("OwnSockets = %+v, want %s", clientConf.OwnSockets, canonicalOwn)
	}

	ref, _ := confine.SocketEndpointReferences(canonicalOwn)
	code, out = runConfinedSocketClient(t, self, &clientConf, []string{"-e", ownSocketClientPerl, ref}, nil)
	if code == 0 || strings.Contains(out, "FOREIGN") {
		t.Fatalf("client reached foreign listener: code=%d out=%q", code, out)
	}
	if foreignBytes.Load() != 0 {
		t.Fatalf("foreign listener received %d bytes, want 0", foreignBytes.Load())
	}

	refusals := lease.Refusals()
	foundPeerRefusal := false
	for _, r := range refusals.Refusals {
		if r.Target == canonicalOwn && r.PeerRefusal == socketref.PeerRefusalNotOwned {
			foundPeerRefusal = true
			break
		}
	}
	if !foundPeerRefusal {
		t.Fatalf("expected typed PeerRefusalNotOwned refusal for %s, got %+v", canonicalOwn, refusals.Refusals)
	}
}

func TestDarwinOwnSocketsReplacedListenerDuringLaunchRefused(t *testing.T) {
	self := requireLiveBoundary(t)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(shortTempDir(t), "state"))

	dir := shortTempDir(t)
	sockPath := filepath.Join(dir, "replace.sock")
	canonical := fspath.CanonicalPath(sockPath)
	base := confine.Confinement{
		ProjectID:         "proj-replace",
		Roots:             []string{shortTempDir(t)},
		GrantedWriteRoots: []string{dir},
		Network:           confine.NetworkDeny,
	}

	srv := startConfinedSocketServer(t, self, base, "proj-replace", "chat-a", "original", sockPath)

	clientConf := base
	lease, err := confine.BindAction(&clientConf, confine.EgressCommand{
		ProjectID:     "proj-replace",
		SessionID:     "chat-a",
		RootSessionID: "chat-a",
		ToolName:      "command",
		CommandLine:   "perl replace client",
	})
	testutil.FailErr(t, "bind client action", err)
	defer lease.Close(t.Context())

	ref, _ := confine.SocketEndpointReferences(canonical)

	// First connection succeeds against the chat's original server.
	code, out := runConfinedSocketClient(t, self, &clientConf, []string{"-e", ownSocketClientPerl, ref}, nil)
	if code != 0 || strings.TrimSpace(out) != "OK:original" {
		t.Fatalf("initial connect failed: code=%d out=%q", code, out)
	}

	// Stop the chat's server and have an outside process bind the same path while the client's launch is live.
	srv.stop(t.Context())
	_ = os.Remove(sockPath)
	replacement, err := net.Listen("unix", sockPath)
	testutil.FailErr(t, "listen replacement socket", err)
	defer replacement.Close()
	go func() {
		for {
			conn, acceptErr := replacement.Accept()
			if acceptErr != nil {
				return
			}
			_, _ = conn.Write([]byte("REPLACEMENT\n"))
			_ = conn.Close()
		}
	}()

	// Next connection through the reference must be refused and never reach replacement.
	code, out = runConfinedSocketClient(t, self, &clientConf, []string{"-e", ownSocketClientPerl, ref}, nil)
	if code == 0 || strings.Contains(out, "REPLACEMENT") {
		t.Fatalf("client reached replacement listener: code=%d out=%q", code, out)
	}
}

func TestDarwinOwnSocketsServerEndsRemovesFromOwnSockets(t *testing.T) {
	self := requireLiveBoundary(t)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(shortTempDir(t), "state"))

	dir := shortTempDir(t)
	sockPath := filepath.Join(dir, "ephemeral.sock")
	base := confine.Confinement{
		ProjectID:  "proj-end",
		Workspaces: confine.WorkspaceRoots{SessionScratch: dir},
		Network:    confine.NetworkDeny,
	}

	srv := startConfinedSocketServer(t, self, base, "proj-end", "chat-a", "ephemeral", sockPath)
	srv.stop(t.Context())

	clientConf := base
	lease, err := confine.BindAction(&clientConf, confine.EgressCommand{
		ProjectID:     "proj-end",
		SessionID:     "chat-a",
		RootSessionID: "chat-a",
		ToolName:      "command",
		CommandLine:   "perl after-exit",
	})
	testutil.FailErr(t, "bind client after server exit", err)
	defer lease.Close(t.Context())

	if hasOwnSocket(clientConf.OwnSockets, sockPath) {
		t.Fatalf("ended server socket still present in OwnSockets: %+v", clientConf.OwnSockets)
	}
}

func TestDarwinOwnSocketsPreExistingOutsideSocketExcluded(t *testing.T) {
	requireLiveBoundary(t)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(shortTempDir(t), "state"))

	dir := shortTempDir(t)
	outsideSock := filepath.Join(dir, "preexisting.sock")
	listenUnix(t, outsideSock)

	clientConf := confine.Confinement{
		ProjectID:  "proj-preexist",
		Workspaces: confine.WorkspaceRoots{SessionScratch: dir},
		Network:    confine.NetworkDeny,
	}
	lease, err := confine.BindAction(&clientConf, confine.EgressCommand{
		ProjectID:     "proj-preexist",
		SessionID:     "chat-a",
		RootSessionID: "chat-a",
		ToolName:      "command",
		CommandLine:   "perl preexisting",
	})
	testutil.FailErr(t, "bind client with preexisting outside socket", err)
	defer lease.Close(t.Context())

	if hasOwnSocket(clientConf.OwnSockets, outsideSock) {
		t.Fatalf("outside socket unexpectedly in OwnSockets: %+v", clientConf.OwnSockets)
	}
}

func TestDarwinOwnSocketsNineSocketsDoNotHitMaxSocketGrants(t *testing.T) {
	self := requireLiveBoundary(t)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(shortTempDir(t), "state"))

	dir := shortTempDir(t)
	const count = confine.MaxSocketGrants + 1
	paths := make([]string, count)
	for i := range count {
		paths[i] = filepath.Join(dir, fmt.Sprintf("s%d.sock", i))
	}
	base := confine.Confinement{
		ProjectID:  "proj-nine",
		Workspaces: confine.WorkspaceRoots{SessionScratch: dir},
		Network:    confine.NetworkDeny,
	}

	srv := startConfinedSocketServer(t, self, base, "proj-nine", "chat-nine", "nine", paths...)
	defer srv.stop(t.Context())

	clientConf := base
	lease, err := confine.BindAction(&clientConf, confine.EgressCommand{
		ProjectID:     "proj-nine",
		SessionID:     "chat-nine",
		RootSessionID: "chat-nine",
		ToolName:      "command",
		CommandLine:   "perl nine client",
	})
	testutil.FailErr(t, "bind client with nine own sockets", err)
	defer lease.Close(t.Context())

	if len(clientConf.SocketGrants) != 0 {
		t.Fatalf("SocketGrants = %d, want 0", len(clientConf.SocketGrants))
	}
	if len(clientConf.OwnSockets) != count {
		t.Fatalf("OwnSockets = %d, want %d (%+v)", len(clientConf.OwnSockets), count, clientConf.OwnSockets)
	}

	for _, p := range paths {
		ref, _ := confine.SocketEndpointReferences(fspath.CanonicalPath(p))
		code, out := runConfinedSocketClient(t, self, &clientConf, []string{"-e", ownSocketClientPerl, ref}, nil)
		if code != 0 || strings.TrimSpace(out) != "OK:nine" {
			t.Fatalf("socket %s failed: code=%d out=%q", p, code, out)
		}
	}
}
