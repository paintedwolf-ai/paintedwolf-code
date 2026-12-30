package httpaction

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolprofiles"

	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubLoopbackObserver struct {
	facts []*api.LoopbackListenerFact
	calls int
}

func (s *stubLoopbackObserver) ObserveLoopbackEndpoint(_ context.Context, _, _ string, _ netip.AddrPort) *api.LoopbackListenerFact {
	if len(s.facts) == 0 {
		return nil
	}
	idx := s.calls
	s.calls++
	if idx >= len(s.facts) {
		idx = len(s.facts) - 1
	}
	return s.facts[idx]
}

func TestHTTPRequestLoopbackListenerAttributionOtherSessionAndReplacement(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(server.Close)

	registry := tools.NewDefaultRegistry()
	if err := registerPerform(registry, Deps{Boundary: testBoundary()}); err != nil {
		t.Fatalf("register http_request: %v", err)
	}

	for _, scenario := range []struct {
		name string
		run  func(*testing.T, *tools.DefaultRegistry, string)
	}{
		{"other_session_holder_raises_guidance_code", assertOtherSessionListenerGuidance},
		{"listener_replaced_between_pre_and_post_is_marked_ambiguous", assertReplacedListenerAmbiguity},
		{"container_mismatch_raises_guidance_code", assertContainerMismatchGuidance},
	} {
		t.Run(scenario.name, func(t *testing.T) { scenario.run(t, registry, server.URL) })
	}
}

func assertOtherSessionListenerGuidance(t *testing.T, registry *tools.DefaultRegistry, serverURL string) {
	t.Helper()
	obs := &stubLoopbackObserver{
		facts: []*api.LoopbackListenerFact{
			{
				Kind:             "other_session",
				Address:          "127.0.0.1:8000",
				ConnectedAddress: "127.0.0.1:8000",
				PID:              401,
				ProcessName:      "python3",
				SessionID:        "session-ttt",
				SessionTitle:     "Tic Tac Toe Game with AI",
				ProjectID:        "proj-ttt",
				ProjectName:      "Tic-Tac-Toe",
				Handle:           "bg-1",
				Command:          "python3 -m http.server 8000",
				Background:       true,
				Description:      "Port 8000 is served by `python3 -m http.server 8000`, a background command in the chat 'Tic Tac Toe Game with AI' in the project 'Tic-Tac-Toe'.",
				Holders: []api.LoopbackListenerHolder{
					{
						Kind:         "other_session",
						Address:      "127.0.0.1:8000",
						PID:          401,
						ProcessName:  "python3",
						SessionID:    "session-ttt",
						SessionTitle: "Tic Tac Toe Game with AI",
						ProjectID:    "proj-ttt",
						ProjectName:  "Tic-Tac-Toe",
						Handle:       "bg-1",
						Command:      "python3 -m http.server 8000",
						Background:   true,
					},
				},
			},
		},
	}
	outcome := &tools.ToolInvocationOut{}
	raw, err := registry.Run(t.Context(), "http_request", map[string]any{
		"url":                serverURL,
		"capability_request": loopbackCapability(t, serverURL),
	}, tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID: "session-current",
			Agent:     toolprofiles.DefaultToolProfileID,
		},
		Local:   tools.InvocationLocal{LoopbackObserver: obs},
		Effects: tools.InvocationEffects{Out: outcome},
	})
	if err != nil {
		t.Fatalf("run http_request: %v", err)
	}
	var parsed result
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if parsed.Listener == nil || parsed.Listener.Kind != "other_session" || parsed.Listener.SessionTitle != "Tic Tac Toe Game with AI" {
		t.Fatalf("unexpected listener in result JSON: %+v", parsed.Listener)
	}
	if outcome.Listener == nil || outcome.Listener.Handle != "bg-1" {
		t.Fatalf("unexpected sidecar listener: %+v", outcome.Listener)
	}
	if !outcome.Facts.HasCode(policycode.HttpRequestLoopbackOtherSession) {
		t.Fatalf("expected %s to be raised, got %+v", policycode.HttpRequestLoopbackOtherSession, outcome.Facts)
	}
}

func assertReplacedListenerAmbiguity(t *testing.T, registry *tools.DefaultRegistry, serverURL string) {
	t.Helper()
	obs := &stubLoopbackObserver{
		facts: []*api.LoopbackListenerFact{
			{
				Kind: "this_session",
				PID:  500,
				Holders: []api.LoopbackListenerHolder{
					{Kind: "this_session", Address: "127.0.0.1:8000", PID: 500, SessionID: "session-current", Command: "node server.js"},
				},
			},
			{
				Kind: "other_session",
				PID:  600,
				Holders: []api.LoopbackListenerHolder{
					{Kind: "other_session", Address: "127.0.0.1:8000", PID: 600, SessionID: "session-other", Command: "python3 -m http.server 8000"},
				},
			},
		},
	}
	outcome := &tools.ToolInvocationOut{}
	raw, err := registry.Run(t.Context(), "http_request", map[string]any{
		"url":                serverURL,
		"capability_request": loopbackCapability(t, serverURL),
	}, tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID: "session-current",
			Agent:     toolprofiles.DefaultToolProfileID,
		},
		Local:   tools.InvocationLocal{LoopbackObserver: obs},
		Effects: tools.InvocationEffects{Out: outcome},
	})
	if err != nil {
		t.Fatalf("run http_request: %v", err)
	}
	var parsed result
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if parsed.Listener == nil || !parsed.Listener.Ambiguous || !parsed.Listener.Replaced {
		t.Fatalf("expected ambiguous=true and replaced=true, got %+v", parsed.Listener)
	}
	if parsed.Listener.Kind != "" || parsed.Listener.PID != 0 || len(parsed.Listener.Holders) != 2 {
		t.Fatalf("expected 2 holders without guessing single identity, got %+v", parsed.Listener)
	}
	if !outcome.Facts.HasCode(policycode.HttpRequestLoopbackOtherSession) {
		t.Fatalf("expected %s when replaced holder includes other_session", policycode.HttpRequestLoopbackOtherSession)
	}
}

func assertContainerMismatchGuidance(t *testing.T, registry *tools.DefaultRegistry, serverURL string) {
	t.Helper()
	obs := &stubLoopbackObserver{
		facts: []*api.LoopbackListenerFact{
			{
				Kind:              "external_process",
				Address:           "[::1]:8000",
				PID:               777,
				ProcessName:       "caddy",
				ContainerMismatch: true,
				PublishedContainer: &api.LoopbackPublishedContainer{
					ContainerID:   "cid-1",
					ContainerName: "web-1",
					HostIP:        "127.0.0.1",
					HostPort:      8000,
					LoopbackOnly:  true,
				},
				Description: "Port 8000 is served by an external process `caddy` (PID 777). Container `web-1` from this chat publishes 127.0.0.1:8000->8000/tcp, while another listener also holds port 8000.",
				Holders: []api.LoopbackListenerHolder{
					{Kind: "external_process", Address: "[::1]:8000", PID: 777, ProcessName: "caddy"},
				},
			},
		},
	}
	outcome := &tools.ToolInvocationOut{}
	if _, err := registry.Run(t.Context(), "http_request", map[string]any{
		"url":                serverURL,
		"capability_request": loopbackCapability(t, serverURL),
	}, tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID: "session-current",
			Agent:     toolprofiles.DefaultToolProfileID,
		},
		Local:   tools.InvocationLocal{LoopbackObserver: obs},
		Effects: tools.InvocationEffects{Out: outcome},
	}); err != nil {
		t.Fatalf("run http_request: %v", err)
	}
	if outcome.Listener == nil || !outcome.Listener.ContainerMismatch || outcome.Listener.PublishedContainer == nil {
		t.Fatalf("expected container_mismatch on listener fact, got %+v", outcome.Listener)
	}
	if !outcome.Facts.HasCode(policycode.HttpRequestLoopbackOtherSession) {
		t.Fatalf("expected %s on container mismatch", policycode.HttpRequestLoopbackOtherSession)
	}
}

// The other-session warning follows the holder kind, whether the fact states
// it for its single holder or one of several holders carries it.
func TestReportLoopbackListenerWarnsForEveryOtherSessionHolder(t *testing.T) {
	for _, kind := range api.AllLoopbackHolderKindValues() {
		for _, onFact := range []bool{true, false} {
			fact := &api.LoopbackListenerFact{
				ConnectedAddress: "127.0.0.1:8000",
				Holders: []api.LoopbackListenerHolder{
					{Kind: api.LoopbackHolderKindExternalProcess, Address: "127.0.0.1:8000"},
					{Kind: kind, Address: "[::1]:8000"},
				},
			}
			if onFact {
				fact.Kind, fact.Holders = kind, fact.Holders[1:]
			}
			outcome := &tools.ToolInvocationOut{}
			ReportLoopbackListener(tools.ToolContext{Effects: tools.InvocationEffects{Out: outcome}}, fact)
			if outcome.Listener != fact {
				t.Errorf("kind %q on fact %v: listener not attached", kind, onFact)
			}
			want := kind == api.LoopbackHolderKindOtherSession
			if got := outcome.Facts.HasCode(policycode.HttpRequestLoopbackOtherSession); got != want {
				t.Errorf("kind %q on fact %v: warned %v, want %v", kind, onFact, got, want)
			}
		}
	}
}

func runLoopbackFallbackHelper() int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "listen: %v\n", err)
		return 2
	}
	defer func() { _ = ln.Close() }()
	_, _ = fmt.Fprintln(os.Stdout, ln.Addr().String())
	_, _ = io.Copy(io.Discard, os.Stdin)
	return 0
}

func TestLoopbackFallbackHelperProcess(t *testing.T) {
	if os.Getenv("PW_TEST_LOOPBACK_HELPER") != "1" {
		return
	}
	os.Exit(runLoopbackFallbackHelper())
}

func TestObserveLoopbackEndpointFallbackClassifiesSessionHolderKinds(t *testing.T) {
	if !lineage.Supported() {
		return
	}
	lin, err := lineage.Open("httpaction-fallback-test", "session-owner")
	testutil.FailErr(t, "open lineage", err)
	t.Cleanup(func() { _ = lin.Close() })

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLoopbackFallbackHelperProcess$")
	cmd.Env = append(os.Environ(), "PW_TEST_LOOPBACK_HELPER=1")
	cmd.ExtraFiles = []*os.File{lin.ChildFile()}
	stdin, err := cmd.StdinPipe()
	testutil.FailErr(t, "helper stdin", err)
	stdout, err := cmd.StdoutPipe()
	testutil.FailErr(t, "helper stdout", err)
	testutil.FailErr(t, "start helper", cmd.Start())
	lin.Started()
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	})

	line, err := bufio.NewReader(stdout).ReadString('\n')
	testutil.FailErr(t, "read helper address", err)
	addrPort, err := netip.ParseAddrPort(strings.TrimSpace(line))
	testutil.FailErr(t, "parse helper address", err)

	sameFact := observeLoopbackEndpointFallback(tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "session-owner"},
	}, addrPort)
	if sameFact == nil || sameFact.Kind != api.LoopbackHolderKindThisSession {
		t.Fatalf("same-session fallback fact = %+v, want kind %q", sameFact, api.LoopbackHolderKindThisSession)
	}

	child := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "nested", ParentSessionID: "worker", RootSessionID: "session-owner"},
	}
	own := observeLoopbackEndpointFallback(child, addrPort)
	if own == nil || own.Kind != api.LoopbackHolderKindThisSession || own.SessionID != "session-owner" {
		t.Fatalf("worker calling its chat's listener = %+v", own)
	}
	child.Identity.ParentSessionID = "session-owner"
	child.Identity.RootSessionID = "chat"
	unresolved := observeLoopbackEndpointFallback(child, addrPort)
	if unresolved == nil || unresolved.Kind != api.LoopbackHolderKindUnknown || unresolved.SessionID != "" {
		t.Fatalf("launch with unknown chat = %+v", unresolved)
	}
}
