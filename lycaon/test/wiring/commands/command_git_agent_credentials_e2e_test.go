//go:build unix

package commands

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/test/wiring"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gitengine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"

	wire "github.com/lycaon/lycaon/pkg/api"
)

// authenticatedUploadPack serves a repository's refs only to the fixture
// user and records whether any request carried its credentials.
func authenticatedUploadPack(t *testing.T, repo string) (*httptest.Server, func() bool) {
	t.Helper()
	bin, err := gitengine.BinaryPath()
	testutil.FailErr(t, "resolve git", err)
	var mu sync.Mutex
	authenticated := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, password, ok := r.BasicAuth(); !ok || user != "alice" || password != "remote-secret" {
			w.Header().Set("WWW-Authenticate", `Basic realm="fixture"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		authenticated = true
		mu.Unlock()
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		pkt := "# service=git-upload-pack\n"
		_, _ = fmt.Fprintf(w, "%04x%s0000", len(pkt)+4, pkt)
		cmd := exec.Command(bin, "upload-pack", "--stateless-rpc", "--advertise-refs", repo)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		cmd.Stdout = w
		_ = cmd.Run()
	}))
	t.Cleanup(server.Close)
	return server, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return authenticated
	}
}

// An agent's Git authenticates through the host credential service from
// inside its real confinement: the confined helper reaches the service, the
// service verifies it as the served Git's own helper, and a saved credential
// leaves only once the person reviews its release to that recipient. A
// declined release settles as the outbound secret refusal; a release
// remembered for the chat covers the next command without a card or a
// capability request.
func TestAgentGitAuthenticatesFromInsideItsConfinement(t *testing.T) {
	p := newProgramHost(t)
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	gittest.UserCredentials(t, "alice", "remote-secret")
	remote := t.TempDir()
	testutil.FailErr(t, "seed remote", os.WriteFile(filepath.Join(remote, "README"), []byte("remote\n"), 0o644))
	gittest.InitCommit(t, remote, "seed")
	head := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "HEAD"))
	server, authenticated := authenticatedUploadPack(t, remote)
	parsed, err := url.Parse(server.URL)
	testutil.FailErr(t, "parse server", err)
	port, err := strconv.ParseUint(parsed.Port(), 10, 16)
	testutil.FailErr(t, "parse port", err)
	grantLoopback := func(s *commandProgramSession) {
		gittest.InitCommit(t, s.dir, "work")
		if !grantLoopbackConnect(s.h, s.session, []uint16{uint16(port)}, "git-fixture") {
			t.Fatal("loopback grant failed")
		}
	}
	program := "git ls-remote " + server.URL + "/repo.git"

	declined := p.program(t, program, "")
	grantLoopback(declined)
	runCommandWithApprovals(t, declined, "decline")
	if got := declined.outcome(t, "program-1"); got.Status == 0 || authenticated() {
		t.Fatalf("credentials released after a declined review: %+v", got)
	}
	if !declined.resultNames(t, policycode.OutboundSecretDenied.String()) {
		t.Fatalf("the result does not name the kept credential: %s", declined.result(t))
	}

	mock := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
		{Pattern: "run the program", ToolCalls: []llm.MockToolCall{{ID: "program-1", Name: "command", Args: map[string]any{"command": program}}}, FollowUpText: "Program finished."},
		{Pattern: "list it again", ToolCalls: []llm.MockToolCall{{ID: "program-2", Name: "command", Args: map[string]any{"command": program}}}, FollowUpText: "Listed again."},
	}})
	released := p.withClient(t, mock, wire.CreateSessionRequest{}, "")
	released.h.SeedProgress(t, t.Context(), released.session)
	grantLoopback(released)
	runCommandWithApprovals(t, released, "recommended")
	if got := released.outcome(t, "program-1"); got.Status != 0 || !strings.Contains(got.Stdout, head) {
		t.Fatalf("ls-remote under confinement = %+v", got)
	}
	if !authenticated() {
		t.Fatal("the remote never saw the stored credentials")
	}
	done := make(chan error, 1)
	go func() {
		_, err := released.h.Sessions.Manager.Submissions.Prompt(t.Context(), released.session, "list it again")
		done <- err
	}()
	kind := wire.CheckpointKindToolApproval
	testutil.WaitFor(t, "the second ls-remote ends or asks", func() bool {
		select {
		case err := <-done:
			testutil.FailErr(t, "second ls-remote", err)
			return true
		default:
		}
		if pending, _ := released.h.Sessions.Checkpoints.ListPending(t.Context(), released.session, &kind); len(pending) > 0 {
			t.Fatalf("the chat release asked again: %+v", pending[0].ToolApproval.Plan)
		}
		return false
	})
	if got := released.outcome(t, "program-2"); got.Status != 0 || !strings.Contains(got.Stdout, head) {
		t.Fatalf("second ls-remote under the chat release = %+v", got)
	}
}

// fakeSSHAgent answers identity requests with no keys and counts them.
func fakeSSHAgent(t *testing.T) (string, func() int) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "pwa-") //nolint:usetesting // A socket path must stay short.
	testutil.FailErr(t, "agent dir", err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "agent.sock")
	listener, err := net.Listen("unix", path)
	testutil.FailErr(t, "listen agent", err)
	t.Cleanup(func() { _ = listener.Close() })
	var requests atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			header := make([]byte, 5)
			if _, err := io.ReadFull(conn, header); err == nil && header[4] == 11 {
				requests.Add(1)
				_, _ = conn.Write([]byte{0, 0, 0, 5, 12, 0, 0, 0, 0})
			}
			_ = conn.Close()
		}
	}()
	return path, func() int { return int(requests.Load()) }
}

// An agent's Git reaches the user's SSH agent from inside its confinement
// when the call requests the session's socket capability for it, and not
// otherwise.
func TestAgentGitReachesTheGrantedSSHAgentFromInsideItsConfinement(t *testing.T) {
	p := newProgramHost(t)
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	agent, requests := fakeSSHAgent(t)
	t.Setenv("SSH_AUTH_SOCK", agent)
	self, err := os.Executable()
	testutil.FailErr(t, "resolve test binary", err)
	shims := t.TempDir()
	testutil.FailErr(t, "write ssh shim", os.WriteFile(filepath.Join(shims, "ssh"), []byte("#!/bin/sh\nexec '"+self+"' "+wiring.SSHAgentProbeVerb+" \"$@\"\n"), 0o755))
	remote := "ssh://git@ssh.example.test/org/repo.git"
	// Launches take the engine's resolved PATH; the stand-in goes first.
	shimFirst := func() {
		base := lycexec.EffectivePathValue()
		lycexec.SetResolvedPathSource(func() string { return shims + string(os.PathListSeparator) + base })
		t.Cleanup(func() { lycexec.SetResolvedPathSource(nil) })
	}

	ungranted := p.program(t, "git ls-remote "+remote, "")
	shimFirst()
	gittest.InitCommit(t, ungranted.dir, "work")
	runCommandWithApprovals(t, ungranted)
	if got := ungranted.outcome(t, "program-1"); strings.Contains(got.Stderr, wiring.SSHAgentAnswered) || requests() != 0 {
		t.Fatalf("SSH agent reached Git without a capability: %d requests, stderr %q", requests(), got.Stderr)
	}
	if ungranted.resultNames(t, policycode.SandboxTrySocketPath.String()) || ungranted.resultNames(t, policycode.SshAgentIdentitiesRequested.String()) {
		t.Fatalf("Git offered an agent socket without a witnessed SSH handshake: %s", ungranted.result(t))
	}

	granted := p.programWithArgs(t, map[string]any{
		"command":            "git ls-remote " + remote,
		"capability_request": map[string]any{"socket_paths": []any{agent}},
	}, wire.CreateSessionRequest{}, "")
	shimFirst()
	gittest.InitCommit(t, granted.dir, "work")
	lease, err := socketref.Capture(agent)
	testutil.FailErr(t, "capture agent", err)
	t.Cleanup(lease.Close)
	grant := confine.SocketGrant{ApprovedPath: agent, ResolvedPath: fspath.CanonicalPath(agent), Binding: lease.Binding()}
	target := hitl.ApprovalSocketTarget{ApprovedPath: grant.ApprovedPath, ResolvedPath: grant.ResolvedPath, Binding: grant.Binding}
	if created, err := granted.h.Server.Admin.Capabilities.Installation.Gate.ApplyGrant(hitl.ApprovalGrant{
		ID:               "ssh-agent",
		Scope:            hitl.ApprovalGrantScopeChat,
		ChatSessionID:    granted.session,
		Predicate:        hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategorySocketPath, Pattern: grant.ApprovedPath, Socket: &hitl.SocketSubject{Targets: []hitl.ApprovalSocketTarget{target}}},
		ApprovedPath:     grant.ApprovedPath,
		ResolvedPath:     grant.ResolvedPath,
		Binding:          grant.Binding,
		OwnerOperationID: "test-agent",
	}); err != nil || !created {
		t.Fatalf("socket grant failed: created=%v err=%v", created, err)
	}
	runCommandWithApprovals(t, granted)
	got := granted.outcome(t, "program-1")
	if !strings.Contains(got.Stderr, wiring.SSHAgentAnswered) || requests() == 0 {
		t.Fatalf("granted SSH agent unreachable from the confined Git: %d requests, stderr %q", requests(), got.Stderr)
	}
}

// resultNames reports whether the command's result raises code, as feedback
// or in its guidance.
func (s *commandProgramSession) resultNames(t *testing.T, code string) bool {
	t.Helper()
	msgs, err := s.h.Store.Transcript.GetMessages(t.Context(), s.session)
	testutil.FailErr(t, "read transcript", err)
	for _, raw := range msgs {
		msg := messageview.RedactMessage(raw)
		if msg.Role != wire.MessageRoleTool || msg.ToolResult == nil || msg.ToolResult.ToolCallID != "program-1" {
			continue
		}
		for _, feedback := range msg.ToolResult.Feedback {
			if feedback.Code == code {
				return true
			}
		}
		return strings.Contains(msg.Content, code)
	}
	return false
}
