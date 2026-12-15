package toolexecution

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestDispatchRequiresOfferedBindingBeforePolicyAndAtOwner(t *testing.T) {
	wireFixtureGuidanceRenderer(t)
	for _, tc := range []struct{ label, name, from, to string }{
		{"provider", "mcp_lookup", "first", "second"},
		{"native to provider", "lookup", "", "first"},
		{"provider to native", "lookup", "first", ""},
		{"missing native binding", "lookup", "", ""},
	} {
		t.Run(tc.label, func(t *testing.T) {
			reg := tools.NewDefaultRegistry()
			var invoked []string
			publish := func(provider string) tools.ToolMeta {
				meta := tools.ToolMeta{Name: tc.name, ArgsSchema: map[string]any{"type": "object"}}
				if provider != "" {
					meta.Source, meta.SourceID = tools.ToolSourceMCP, provider
				}
				def := tools.Definition{Meta: meta, Contract: toolcontract.External("lookup"), Handler: func(context.Context, map[string]any, tools.ToolContext) (string, error) {
					invoked = append(invoked, provider)
					return "", nil
				}}
				testutil.FailErr(t, "publish", reg.RegisterDefinition(def))
				return meta
			}
			before, known := publish(tc.from).BindingIdentity()
			if !known {
				t.Fatal("no initial binding")
			}
			offer := tools.ToolContext{Turn: tools.InvocationTurn{TurnOfferedToolNames: []string{tc.name}, TurnOfferedToolBindings: map[string]string{tc.name: before}}}
			_, err := reg.Run(t.Context(), tc.name, nil, offer)
			testutil.FailErr(t, "initial grant", err)
			after, known := publish(tc.to).BindingIdentity()
			if !known {
				t.Fatal("no replacement binding")
			}
			if tc.name == "mcp_lookup" {
				publish("")
				_, err := reg.Run(t.Context(), tc.name, nil, tools.ToolContext{Turn: tools.InvocationTurn{TurnOfferedToolNames: []string{tc.name}, TurnOfferedToolBindings: map[string]string{tc.name: ""}}})
				if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != "TOOL_NOT_OFFERED" {
					t.Fatalf("unknown provider dispatched: %v", err)
				}
				publish(tc.to)
			}
			if tc.from == tc.to {
				delete(offer.Turn.TurnOfferedToolBindings, tc.name)
			}
			offer.Effects.ArgsTruncated = true
			exec := NewExecutor(nil, reg, "implement")
			_, err = exec.Invoke(t.Context(), tc.name, nil, offer)
			if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != "TOOL_NOT_OFFERED" {
				t.Fatalf("binding was not checked before argument validation: %v", err)
			}
			offer.Effects.ArgsTruncated = false
			_, err = reg.Run(t.Context(), tc.name, nil, offer)
			if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != "TOOL_NOT_OFFERED" || len(invoked) != 1 {
				t.Fatalf("stale dispatch err=%v invoked=%v", err, invoked)
			}
			offer.Turn.TurnOfferedToolBindings[tc.name] = after
			_, err = reg.Run(t.Context(), tc.name, nil, offer)
			testutil.FailErr(t, "fresh grant", err)
			if len(invoked) != 2 || invoked[0] != tc.from || invoked[1] != tc.to {
				t.Fatalf("invoked %v", invoked)
			}
		})
	}
}
