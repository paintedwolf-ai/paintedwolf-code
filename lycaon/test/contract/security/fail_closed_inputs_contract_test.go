package contract

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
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

func TestApprovalFilesFollowDeclaredOperands(t *testing.T) {
	schemas, err := toolschema.LoadBundled()
	testutil.FailErr(t, "load bundled tool schemas", err)
	root := fspath.CanonicalPath(t.TempDir())
	subject := filepath.Join(root, "reviewed")
	opaque := filepath.Join(root, "opaque")
	unknown := map[string]any{"nested": []any{opaque}}
	declared := 0
	for name, entry := range schemas.Tools {
		tc := tools.ToolContext{}
		tc.Invocation.PathArguments = entry.PathArguments
		if got := toolexecution.ResolvedApprovalFiles(name, map[string]any{"unknown": unknown}, tc); len(got) != 0 {
			t.Errorf("%s treated opaque data as authority: %q", name, got)
		}
		for _, path := range entry.PathArguments {
			declared++
			args := argumentAt(strings.Split(path, "."), subject).(map[string]any)
			args["unknown"] = unknown
			if got := toolschema.PathArgumentValues(entry.PathArguments, args); !slices.Equal(got, []string{subject}) {
				t.Errorf("%s %s declared review = %q", name, path, got)
			}
			if got := toolschema.PathArgumentValues(nil, args); len(got) != 0 {
				t.Errorf("%s reviewed fields without declarations: %q", name, got)
			}
			want := []string{subject}
			if name == toolcontract.ToolCapturePage || toolcontract.IsClass(name, toolcontract.ClassStaticPageTarget) {
				args["project_dir"] = root
				args["path"] = "reviewed"
				want = []string{root, subject, filepath.Join(subject, "index.html")}
			}
			if got := toolexecution.ResolvedApprovalFiles(name, args, tc); !slices.Equal(got, want) {
				t.Errorf("%s %s resolved approval = %q, want %q", name, path, got, want)
			}
		}
	}
	if declared == 0 {
		t.Fatal("no declared file operands")
	}
	streams := map[string]any{"command": "echo sample", "stdout_to": subject, "unknown": unknown}
	if got := toolexecution.ResolvedApprovalFiles("command", streams, tools.ToolContext{}); !slices.Equal(got, []string{subject}) {
		t.Errorf("command stream review = %q", got)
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
