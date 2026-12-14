package contract

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// Every block decision refuses the call under a declared code, at both block
// anchors and with or without a renderer: each stock block rule under its own
// code, and a block rule that carries no code under the generic rule denial.
func TestBlockDecisionsRefuseUnderADeclaredCode(t *testing.T) {
	testutil.FailErr(t, "install catalogue", anchorcatalog.InstallBundled())
	loader, err := oar.NewLoader("")
	testutil.FailErr(t, "create loader", err)
	stock, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load stock policy", err)
	rules := []*oar.Rule{{ID: "CODELESS_BLOCK", Effect: oarcore.EffectBlock}}
	for _, rule := range stock.All() {
		if rule.Effect == oarcore.EffectBlock {
			rules = append(rules, rule)
		}
	}
	if len(rules) == 1 {
		t.Fatal("stock policy declares no block rule")
	}
	renderer := oar.NewRenderer(nil, nil)
	for _, source := range rules {
		want := source.Code
		if want.IsZero() {
			want = policycode.ApprovalRuleDenied
		}
		for _, anchor := range []string{oar.AnchorToolPreInvoke, oar.AnchorToolRejected} {
			for _, render := range []*oar.Renderer{nil, renderer} {
				rule := &oar.Rule{ID: source.ID, Code: source.Code, Kind: oar.KindPolicy, Anchor: anchor, Effect: oarcore.EffectBlock, Enforcement: "enforce"}
				pipeline := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{rule}), nil, nil)
				pipeline.EnableAnchor(anchor)
				plane := &toolfeedback.BlockPlane{Pipeline: pipeline, Renderer: render}
				got := blockAt(t.Context(), plane, anchor)
				var refusal *guidance.Refusal
				if !errors.As(got, &refusal) || refusal.Code() != want {
					t.Fatalf("%s at %s (renderer %t): want refusal %s, got %v", source.ID, anchor, render != nil, want, got)
				}
			}
		}
	}
}

func blockAt(ctx context.Context, plane *toolfeedback.BlockPlane, anchor string) error {
	if anchor == oar.AnchorToolRejected {
		return plane.RejectObservation(ctx, "read", "implement", nil, &toolrejection.ToolReject{})
	}
	return plane.Evaluate(ctx, anchor, "read", "implement", nil, nil)
}

// Approval path review reads as a file every value under a declared path
// argument and every value under a key the tool's schema does not define, for
// every bundled tool; a tool with no declaration has every string value read.
func TestUndeclaredArgumentsAreReviewedAsPaths(t *testing.T) {
	schemas, err := toolschema.LoadBundled()
	testutil.FailErr(t, "load bundled tool schemas", err)
	if len(schemas.Tools) == 0 {
		t.Fatal("no bundled tool schema")
	}
	const undeclaredKey = "argument_no_schema_defines"
	declaredPaths := 0
	for name, entry := range schemas.Tools {
		for _, path := range entry.PathArguments {
			declaredPaths++
			value := name + ":" + path
			args := argumentAt(strings.Split(path, "."), value).(map[string]any)
			if got := toolschema.PathArgumentValues(&entry, args); !slices.Contains(got, value) {
				t.Errorf("%s: value under declared path argument %s is not reviewed: %q", name, path, got)
			}
		}
		undeclared := map[string]any{undeclaredKey: map[string]any{"nested": []any{name + ":undeclared"}}}
		if got := toolschema.PathArgumentValues(&entry, undeclared); !slices.Equal(got, []string{name + ":undeclared"}) {
			t.Errorf("%s: value under an undeclared key is not reviewed: %q", name, got)
		}
		bare := entry
		bare.PathArguments = nil
		every := map[string]any{"a": name + ":a", "b": []any{name + ":b"}}
		if got := toolschema.PathArgumentValues(&bare, every); len(got) != 2 {
			t.Errorf("%s without path_arguments reviews %q, want every string value", name, got)
		}
	}
	if declaredPaths == 0 {
		t.Fatal("no bundled tool declares a path argument")
	}
	if got := toolschema.PathArgumentValues(nil, map[string]any{"a": "x", "b": map[string]any{"c": "y"}}); len(got) != 2 {
		t.Errorf("a tool without a schema reviews %q, want every string value", got)
	}
}

// argumentAt nests value under a declared argument path, whose [] segments
// stand for array elements.
func argumentAt(path []string, value any) any {
	if len(path) == 0 {
		return value
	}
	child := argumentAt(path[1:], value)
	if path[0] == toolschema.EgressItems {
		return []any{child}
	}
	return map[string]any{path[0]: child}
}
