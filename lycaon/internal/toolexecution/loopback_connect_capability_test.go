package toolexecution

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestParseLoopbackConnectShapes(t *testing.T) {
	t.Parallel()
	req, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{
		"loopback_connect": map[string]any{},
	}})
	if reject != nil || req == nil || req.LoopbackConnect == nil || len(req.LoopbackConnect.Ports) != 0 {
		t.Fatalf("empty ask: req=%+v reject=%+v", req, reject)
	}
	req, reject = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{
		"local_listen":     map[string]any{"ports": []any{float64(8123)}},
		"loopback_connect": map[string]any{"ports": []any{float64(8123), float64(8123)}},
	}})
	if reject != nil || req.LocalListen == nil || req.LoopbackConnect == nil ||
		len(req.LoopbackConnect.Ports) != 1 || req.LoopbackConnect.Ports[0] != 8123 {
		t.Fatalf("composed ask: req=%+v reject=%+v", req, reject)
	}
	for name, raw := range map[string]any{
		"non-object": "yes", "unknown": map[string]any{"host": "localhost"},
		"empty-ports":  map[string]any{"ports": []any{}},
		"invalid-port": map[string]any{"ports": []any{float64(0)}},
	} {
		_, got := capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{
			"loopback_connect": raw,
		}})
		if got == nil || got.Code != policycode.SandboxLoopbackConnectRequestInvalid {
			t.Fatalf("%s: reject=%+v", name, got)
		}
	}
}

func TestLoopbackConnectRequestRequiresApprovalBroker(t *testing.T) {
	t.Parallel()
	executor := NewExecutor(nil, nil, "")
	args := map[string]any{"capability_request": map[string]any{
		"loopback_connect": map[string]any{"ports": []any{float64(8000)}},
	}}
	tc := tools.ToolContext{
		Invocation: tools.Invocation{Contract: toolcontract.Contract{
			Capabilities: toolcontract.CapabilityLoopbackConnect,
		}},
	}

	result, err := executor.Capabilities.preflightLoopbackConnectCapability(context.Background(), "command", args, tc)
	var reject *toolrejection.ToolReject
	if result != nil || !errors.As(err, &reject) || reject.Code != policycode.SandboxApprovalUnavailable {
		t.Fatalf("result=%+v error=%v", result, err)
	}
}

func TestReachedHTTPPortReviewKeepsCallerAndLimitsAuthority(t *testing.T) {
	const port uint16 = 8123
	for _, tc := range []struct {
		name        string
		invocation  tools.Invocation
		attribution confine.EgressCommand
		cardTool    string
		cardCommand string
		owned       bool
	}{
		{name: "entry tool", invocation: tools.Invocation{ActionEntry: hitl.ActionEntry{EntryTool: "command"}, ToolName: "python"},
			cardTool: "command", cardCommand: "Python HTTP request", owned: true},
		{name: "direct tool", invocation: tools.Invocation{ToolName: "command"},
			cardTool: "command", cardCommand: "Python HTTP request"},
		{name: "reached tool", invocation: tools.Invocation{ActionEntry: hitl.ActionEntry{EntryTool: "command"}, ToolName: "command"},
			attribution: confine.EgressCommand{SessionID: "session", ToolName: "python", CommandLine: "python -c ..."},
			cardTool:    "python", cardCommand: "python -c ..."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := NewExecutor(nil, nil, "")
			var ask tools.LoopbackConnectAsk
			executor.Capabilities.SetLoopbackConnectGate(answeringLoopbackGate{
				result: tools.LoopbackConnectResult{
					Authorized: true, RequiresOwnedListener: tc.owned, Ports: []uint16{port},
				},
				ask: &ask,
			})
			original := tools.ToolContext{
				Invocation: tc.invocation,
				Identity:   tools.InvocationIdentity{SessionID: tc.attribution.SessionID},
				Local: tools.InvocationLocal{
					OwnedLoopbackPorts: []uint16{7000}, LoopbackConnectPorts: []uint16{8000},
					LoopbackConnectGranted: true,
				},
			}
			ctx := t.Context()
			if tc.attribution.ToolName != "" {
				ctx = egressgate.WithAttribution(ctx, tc.attribution)
			}
			reviewed, err := executor.Capabilities.ReviewHTTPPort(ctx, original, nil, port)
			testutil.FailErr(t, "review reached HTTP port", err)
			if ask.ToolName != tc.cardTool || ask.Command != tc.cardCommand || !slices.Equal(ask.Ports, []uint16{port}) {
				t.Fatalf("review attribution or requested ports: tool=%q command=%q ports=%v", ask.ToolName, ask.Command, ask.Ports)
			}
			var granted, owned []uint16
			if tc.owned {
				owned = []uint16{port}
			} else {
				granted = []uint16{port}
			}
			if reviewed.Local.LoopbackConnectGranted == tc.owned ||
				!slices.Equal(reviewed.Local.LoopbackConnectPorts, granted) ||
				!slices.Equal(reviewed.Local.OwnedLoopbackPorts, owned) {
				t.Fatalf("review carried authority outside the selected port: %+v", reviewed.Local)
			}
		})
	}
}
