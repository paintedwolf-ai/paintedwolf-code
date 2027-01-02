package toolexecution

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestParseLocalListenShapes accepts {} and narrowed ports; rejects malformed shapes.
func TestParseLocalListenShapes(t *testing.T) {
	t.Parallel()
	req, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{
		"capability_request": map[string]any{"local_listen": map[string]any{}},
	})
	if reject != nil || req == nil || req.LocalListen == nil || len(req.LocalListen.Ports) != 0 {
		t.Fatalf("empty ask: req=%+v reject=%+v", req, reject)
	}

	req, reject = capabilityrequest.ParseCapabilityRequest(map[string]any{
		"capability_request": map[string]any{"local_listen": map[string]any{
			"ports": []any{float64(9000), float64(8000), float64(8000)},
		}},
	})
	if reject != nil || req.LocalListen == nil {
		t.Fatalf("port ask rejected: %+v", reject)
	}
	if p := req.LocalListen.Ports; len(p) != 2 || p[0] != 8000 || p[1] != 9000 {
		t.Fatalf("ports not deduped+sorted: %v", p)
	}

	for name, listen := range map[string]any{
		"non-object":    "yes",
		"unknown-field": map[string]any{"port": float64(80)},
		"port-zero":     map[string]any{"ports": []any{float64(0)}},
		"port-high":     map[string]any{"ports": []any{float64(70000)}},
		"port-frac":     map[string]any{"ports": []any{float64(80.5)}},
		"too-many": map[string]any{"ports": []any{
			float64(1), float64(2), float64(3), float64(4), float64(5),
			float64(6), float64(7), float64(8), float64(9),
		}},
	} {
		if _, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{
			"capability_request": map[string]any{"local_listen": listen},
		}); reject == nil || reject.Code != policycode.SandboxLocalListenRequestInvalid {
			t.Fatalf("%s: expected SANDBOX_LOCAL_LISTEN_REQUEST_INVALID, got %+v", name, reject)
		}
	}
}

func TestAxisPortsCovered(t *testing.T) {
	t.Parallel()
	cases := []struct {
		held, asked []uint16
		want        bool
	}{
		{nil, []uint16{8000}, true},
		{[]uint16{8000}, nil, false},
		{[]uint16{8000, 9000}, []uint16{9000}, true},
		{[]uint16{8000}, []uint16{9000}, false},
	}
	for _, tc := range cases {
		if got := axisPortsCovered(tc.held, tc.asked); got != tc.want {
			t.Fatalf("covered(%v, %v)=%v want %v", tc.held, tc.asked, got, tc.want)
		}
	}
}

func TestLocalListenRequestRequiresApprovalBroker(t *testing.T) {
	t.Parallel()
	executor := NewExecutor(nil, nil, "")
	args := map[string]any{"capability_request": map[string]any{
		"local_listen": map[string]any{"ports": []any{float64(8000)}},
	}}
	tc := tools.ToolContext{
		Invocation: tools.Invocation{Contract: toolcontract.Contract{
			Capabilities: toolcontract.CapabilityLocalListen,
		}},
	}

	result, err := executor.Capabilities.preflightLocalListenCapability(context.Background(), "command", args, tc)
	var reject *toolrejection.ToolReject
	if result != nil || !errors.As(err, &reject) || reject.Code != policycode.SandboxApprovalUnavailable {
		t.Fatalf("result=%+v error=%v", result, err)
	}
}

type answeringListenGate struct{ result tools.LocalListenResult }

func (g answeringListenGate) Await(context.Context, tools.LocalListenAsk) (tools.LocalListenResult, error) {
	return g.result, nil
}

func (answeringListenGate) SessionListenGrant(context.Context, string, string) (bool, []uint16) {
	return false, nil
}

type answeringNetworkGate struct{ result tools.LocalNetworkResult }

func (g answeringNetworkGate) AwaitCombined(context.Context, tools.LocalNetworkAsk) (tools.LocalNetworkResult, error) {
	return g.result, nil
}

func requireRefusalCode(t *testing.T, label string, err error, want policycode.Code) {
	t.Helper()
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != want {
		t.Fatalf("%s refusal = %v, want %s", label, err, want)
	}
}

// Every local-network review answer that does not authorize refuses before
// spawn: a person's decline keeps the axis's denied code, and an answer that
// neither denies nor authorizes is an unavailable approval.
func TestLocalNetworkReviewAnswersThatDoNotAuthorizeRefuse(t *testing.T) {
	t.Parallel()
	answers := []struct {
		denied bool
		cause  isolation.PathDenialCause
	}{
		{denied: true, cause: isolation.PathDenialUserDeclined},
		{denied: false},
	}
	axes := []struct {
		name       string
		deniedCode policycode.Code
		request    map[string]any
		review     func(*Executor, bool, isolation.PathDenialCause, map[string]any, tools.ToolContext) error
	}{
		{
			name: "local_listen", deniedCode: policycode.SandboxLocalListenDenied,
			request: map[string]any{"local_listen": map[string]any{"ports": []any{float64(8000)}}},
			review: func(e *Executor, denied bool, cause isolation.PathDenialCause, args map[string]any, tc tools.ToolContext) error {
				e.Capabilities.SetLocalListenGate(answeringListenGate{result: tools.LocalListenResult{Denied: denied, DenialCause: cause}})
				_, err := e.Capabilities.preflightLocalListenCapability(t.Context(), "command", args, tc)
				return err
			},
		},
		{
			name: "loopback_connect", deniedCode: policycode.SandboxLoopbackConnectDenied,
			request: map[string]any{"loopback_connect": map[string]any{"ports": []any{float64(8000)}}},
			review: func(e *Executor, denied bool, cause isolation.PathDenialCause, args map[string]any, tc tools.ToolContext) error {
				e.Capabilities.SetLoopbackConnectGate(answeringLoopbackGate{result: tools.LoopbackConnectResult{Denied: denied, DenialCause: cause}})
				_, err := e.Capabilities.preflightLoopbackConnectCapability(t.Context(), "command", args, tc)
				return err
			},
		},
		{
			name: "local_listen and loopback_connect", deniedCode: policycode.SandboxLocalNetworkDenied,
			request: map[string]any{
				"local_listen":     map[string]any{"ports": []any{float64(8000)}},
				"loopback_connect": map[string]any{"ports": []any{float64(8001)}},
			},
			review: func(e *Executor, denied bool, cause isolation.PathDenialCause, args map[string]any, tc tools.ToolContext) error {
				e.Capabilities.SetLocalNetworkGate(answeringNetworkGate{result: tools.LocalNetworkResult{Denied: denied, DenialCause: cause}})
				_, _, err := e.Capabilities.preflightLocalNetworkCapability(t.Context(), "command", args, tc)
				return err
			},
		},
	}
	for _, axis := range axes {
		for _, answer := range answers {
			want := policycode.SandboxApprovalUnavailable
			if answer.denied {
				want = axis.deniedCode
			}
			tc := tools.ToolContext{Invocation: tools.Invocation{Contract: toolcontract.Contract{
				Capabilities: toolcontract.CapabilityLocalListen | toolcontract.CapabilityLoopbackConnect,
			}}}
			args := map[string]any{"capability_request": axis.request}
			err := axis.review(NewExecutor(nil, nil, ""), answer.denied, answer.cause, args, tc)
			requireRefusalCode(t, axis.name, err, want)
		}
	}
}

func TestPathCapabilitiesWithoutReviewRefuseAsUnavailable(t *testing.T) {
	t.Parallel()
	executor := NewExecutor(nil, nil, "")
	tc := tools.ToolContext{Invocation: tools.Invocation{Contract: toolcontract.Contract{
		Capabilities: toolcontract.CapabilityWriteRoot | toolcontract.CapabilityReadPath,
	}}}
	target := t.TempDir()
	writeTC, readTC := tc, tc
	requireRefusalCode(t, "write_root", executor.Boundary.preflightWriteRoot(t.Context(), "command",
		map[string]any{"capability_request": map[string]any{"write_root": target}}, &writeTC), policycode.SandboxApprovalUnavailable)
	requireRefusalCode(t, "read_path", executor.Boundary.preflightReadPath(t.Context(), "command",
		map[string]any{"capability_request": map[string]any{"read_path": target}}, &readTC), policycode.SandboxApprovalUnavailable)
}

func TestHeldSessionRefusesOneActionDirectNetwork(t *testing.T) {
	t.Parallel()
	tc := tools.ToolContext{Invocation: tools.Invocation{Contract: toolcontract.Contract{
		Capabilities: toolcontract.CapabilitySocket,
	}}}
	_, err := NewExecutor(nil, nil, "").Capabilities.preflightSocketCapability(t.Context(), "terminal_open",
		map[string]any{"capability_request": map[string]any{"direct_ip": true}}, tc)
	requireRefusalCode(t, "direct_ip on a held session", err, policycode.SandboxDirectIpRequestInvalid)
}

// A refused combined review raises the denied code of the first reviewed
// target's capability; a plan without a known target is an unavailable approval.
func TestCombinedCapabilityDenialRaisesTheTargetsCode(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		kind    string
		details map[string]any
		want    policycode.Code
		path    bool
	}{
		{"write_root", "write_root", nil, policycode.SandboxWriteRootDenied, true},
		{"credential_file", "credential_file", nil, policycode.SandboxWriteRootDenied, true},
		{"key_material", "key_material", nil, policycode.SandboxWriteRootDenied, true},
		{"read_path", "read_path", nil, policycode.SandboxReadPathDenied, true},
		{"socket", "socket", nil, policycode.SandboxSocketPathDenied, true},
		{"process_control", "process_control", nil, policycode.SandboxExecutionCapabilityDenied, false},
		{"credential_store", "credential_store", nil, policycode.SandboxExecutionCapabilityDenied, false},
		{"host_execution", "host_execution", nil, policycode.SandboxExecutionCapabilityDenied, false},
		{"direct_ip", "direct_ip", nil, policycode.SandboxDirectIpDenied, false},
		{"local_port_both", "local_port", map[string]any{"listen": true, "connect": true}, policycode.SandboxLocalNetworkDenied, false},
		{"local_port_listen", "local_port", map[string]any{"listen": true}, policycode.SandboxLocalListenDenied, false},
		{"local_port_connect", "local_port", map[string]any{"connect": true}, policycode.SandboxLoopbackConnectDenied, false},
		{"process", "process", nil, policycode.SandboxApprovalUnavailable, false},
	}
	for _, tc := range cases {
		plan := &hitl.ApprovalPlan{Subject: hitl.ApprovalSubject{Targets: []hitl.ApprovalTarget{{Kind: api.ApprovalTargetKind(tc.kind), Label: " /srv/target ", Details: tc.details}}}}
		code, path := capabilityReviewDenialCodeAndPath(plan)
		if code != tc.want || (path == "/srv/target") != tc.path {
			t.Fatalf("%s target = (%s, %q), want %s with path %t", tc.name, code, path, tc.want, tc.path)
		}
	}
	if code, path := capabilityReviewDenialCodeAndPath(nil); code != policycode.SandboxApprovalUnavailable || path != "" {
		t.Fatalf("missing plan = (%s, %q)", code, path)
	}
}

func TestSecretReferenceFailuresRaiseTheirCode(t *testing.T) {
	t.Parallel()
	for err, want := range map[error]policycode.Code{
		errSecretReferenceUnavailable: policycode.SecretReferenceUnavailable,
		errSecretReferenceMalformed:   policycode.SecretReferenceMalformed,
		errors.New("resolver failed"): policycode.SecretReferenceFailed,
	} {
		if got := secretReferenceReject(err); got.Code != want {
			t.Fatalf("secret reference failure %v = %s, want %s", err, got.Code, want)
		}
	}
}

type stubPortInventory struct {
	table hostprocess.PortHolderTable
	err   error
}

func (s stubPortInventory) PortHolders(context.Context, string, lineage.ListenerQuery) (hostprocess.PortHolderTable, error) {
	return s.table, s.err
}

func TestNoteLocalListenConflicts_LiveForeignListener(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	testutil.FailErr(t, "listen foreign tcp", err)
	t.Cleanup(func() { _ = ln.Close() })
	port := uint16(ln.Addr().(*net.TCPAddr).Port)

	caps := &Capabilities{}
	out := &tools.ToolInvocationOut{}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-live"},
		Effects:  tools.InvocationEffects{Out: out},
	}
	caps.noteLocalListenConflicts(t.Context(), &tc, &tools.LocalListenResult{Authorized: true, Ports: []uint16{port}}, nil)

	if !out.Facts.HasCode(policycode.LocalListenPortConflict) {
		t.Fatalf("expected %s feedback for live foreign listener on port %d, got %+v", policycode.LocalListenPortConflict, port, out.Facts.Codes)
	}
	fb := out.Facts.FeedbackFor(policycode.LocalListenPortConflict)
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load stock hint config", err)
	enricher := guidance.NewToolOutputEnricher(hints, nil, nil)
	enriched := enricher.Enrich(t.Context(), guidance.EnrichInput{
		SessionID: "sess-live",
		Session:   &api.Session{ID: "sess-live"},
		Tool:      "command",
		Output:    `{"state":"running"}`,
		Facts:     out.Facts,
	})
	portStr := strconv.Itoa(int(port))
	if !strings.Contains(enriched.Facts.HostNote, portStr) || !strings.Contains(enriched.Facts.HostNote, "outside this session") {
		t.Fatalf("banner did not report port %s and holder kind: %q (details=%+v)", portStr, enriched.Facts.HostNote, fb.Details)
	}
}

func TestNoteLocalListenConflicts_FreePortAndHolderKinds(t *testing.T) {
	t.Run("free port emits no notice", func(t *testing.T) {
		caps := &Capabilities{}
		caps.SetPortInventory(stubPortInventory{table: hostprocess.PortHolderTable{Complete: true}})
		out := &tools.ToolInvocationOut{}
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "sess"},
			Effects:  tools.InvocationEffects{Out: out},
		}
		caps.noteLocalListenConflicts(t.Context(), &tc, &tools.LocalListenResult{Authorized: true, Ports: []uint16{8090}}, nil)
		if out.Facts.HasCode(policycode.LocalListenPortConflict) {
			t.Fatalf("unexpected conflict feedback on free port: %+v", out.Facts.Codes)
		}
	})

	t.Run("other session and unreadable holders render cleanly", func(t *testing.T) {
		caps := &Capabilities{}
		caps.SetPortInventory(stubPortInventory{table: hostprocess.PortHolderTable{
			Complete: true,
			Holders: []hostprocess.PortHolder{
				{
					Socket:  hostprocess.ListeningSocket{Protocol: lineage.ProtocolTCP, Address: netip.MustParseAddr("127.0.0.1"), Port: 8091},
					Process: &hostprocess.CapturedProcess{Process: hostprocess.Process{PID: 101, Owned: true}},
				},
				{
					Socket: hostprocess.ListeningSocket{Protocol: lineage.ProtocolTCP, Address: netip.MustParseAddr("::1"), Port: 8092, IPv6Only: true},
				},
			},
		}})
		out := &tools.ToolInvocationOut{}
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "sess"},
			Effects:  tools.InvocationEffects{Out: out},
		}
		caps.noteLocalListenConflicts(t.Context(), &tc, &tools.LocalListenResult{Authorized: true, Ports: []uint16{8091, 8092}}, nil)
		if !out.Facts.HasCode(policycode.LocalListenPortConflict) {
			t.Fatalf("expected %s feedback, got %+v", policycode.LocalListenPortConflict, out.Facts.Codes)
		}
		hints, err := guidance.LoadHintConfigStock()
		testutil.FailErr(t, "load stock hint config", err)
		enricher := guidance.NewToolOutputEnricher(hints, nil, nil)
		enriched := enricher.Enrich(t.Context(), guidance.EnrichInput{
			SessionID: "sess",
			Session:   &api.Session{ID: "sess"},
			Tool:      "terminal_open",
			Output:    `{"id":"term-1"}`,
			Facts:     out.Facts,
		})
		for _, want := range []string{"8091", "another process in this session", "8092", "holder could not be read"} {
			if !strings.Contains(enriched.Facts.HostNote, want) {
				t.Fatalf("banner missing %q:\n%s", want, enriched.Facts.HostNote)
			}
		}
	})
}
