package toolexecution

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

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
		kind api.ApprovalTargetKind
		want policycode.Code
		path bool
	}{
		{"write_root", policycode.SandboxWriteRootDenied, true},
		{"credential_file", policycode.SandboxWriteRootDenied, true},
		{"key_material", policycode.SandboxWriteRootDenied, true},
		{"read_path", policycode.SandboxReadPathDenied, true},
		{"socket", policycode.SandboxSocketPathDenied, true},
		{"process_control", policycode.SandboxExecutionCapabilityDenied, false},
		{"credential_store", policycode.SandboxExecutionCapabilityDenied, false},
		{"host_execution", policycode.SandboxExecutionCapabilityDenied, false},
		{"direct_ip", policycode.SandboxDirectIpDenied, false},
		{"local_listen", policycode.SandboxLocalNetworkDenied, false},
		{"loopback_connect", policycode.SandboxLocalNetworkDenied, false},
		{"process", policycode.SandboxApprovalUnavailable, false},
	}
	for _, tc := range cases {
		plan := &hitl.ApprovalPlan{Subject: hitl.ApprovalSubject{Targets: []hitl.ApprovalTarget{{Kind: tc.kind, Label: " /srv/target "}}}}
		code, path := capabilityReviewDenialCodeAndPath(plan)
		if code != tc.want || (path == "/srv/target") != tc.path {
			t.Fatalf("%s target = (%s, %q), want %s with path %t", tc.kind, code, path, tc.want, tc.path)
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
