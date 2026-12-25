package toolfeedback

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every block decision refuses the call under a declared code: each stock
// block rule's own code, and the generic rule denial for a rule that carries
// none.
func TestEveryBlockDecisionRefuses(t *testing.T) {
	testutil.FailErr(t, "install catalogue", anchorcatalog.InstallBundled())
	loader, err := oar.NewLoader("")
	testutil.FailErr(t, "create loader", err)
	stock, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load stock policy", err)
	cases := []*oar.Rule{{ID: "HAND_BUILT_BLOCK", Effect: oarcore.EffectBlock}}
	for _, rule := range stock.All() {
		if rule.Effect == oarcore.EffectBlock {
			cases = append(cases, rule)
		}
	}
	if len(cases) == 1 {
		t.Fatal("stock policy declares no block rule")
	}
	renderer := oar.NewRenderer(nil, nil)
	for _, source := range cases {
		want := source.Code
		if want.IsZero() {
			want = policycode.ApprovalRuleDenied
		}
		for _, anchor := range []string{oar.AnchorToolPreInvoke, oar.AnchorToolRejected} {
			for _, render := range []*oar.Renderer{nil, renderer} {
				rule := &oar.Rule{ID: source.ID, Code: source.Code, Kind: oar.KindPolicy, Anchor: anchor, Effect: oarcore.EffectBlock, Enforcement: "enforce"}
				pipeline := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{rule}), nil, nil)
				pipeline.EnableAnchor(anchor)
				bp := &BlockPlane{Pipeline: pipeline, Renderer: render}
				got := evaluateAt(t.Context(), bp, anchor)
				var refusal *guidance.Refusal
				if !errors.As(got, &refusal) || refusal.Code() != want {
					t.Fatalf("%s at %s (renderer %t): want refusal %s, got %v", source.ID, anchor, render != nil, want, got)
				}
			}
		}
	}
}

func evaluateAt(ctx context.Context, bp *BlockPlane, anchor string) error {
	if anchor == oar.AnchorToolRejected {
		return bp.RejectObservation(ctx, "read", "implement", nil, &toolrejection.ToolReject{})
	}
	return bp.Evaluate(ctx, anchor, "read", "implement", nil, nil)
}

// A call is refused while the rules of its session cannot be read, and a
// refusal that was already made keeps its own reason.
func TestUnreadRulesRefuseTheCall(t *testing.T) {
	testutil.FailErr(t, "install catalogue", anchorcatalog.InstallBundled())
	pipeline := oar.NewGuardPipeline(oar.NewRuleSet(nil), nil, nil)
	outage := errors.New("catalog is unreadable")
	pipeline.SetRuleSetFor(func(context.Context, string) (*oar.RuleSet, error) { return nil, outage })
	bp := &BlockPlane{Pipeline: pipeline}
	for _, anchor := range []string{oar.AnchorToolPreInvoke, oar.AnchorToolHandler, oar.AnchorToolRejected} {
		pipeline.EnableAnchor(anchor)
	}
	for _, anchor := range []string{oar.AnchorToolPreInvoke, oar.AnchorToolHandler} {
		reject := toolrejection.AsToolReject(evaluateAt(t.Context(), bp, anchor))
		if reject == nil || reject.Code != policycode.PolicyRulesUnreadable {
			t.Fatalf("%s: refusal = %+v", anchor, reject)
		}
	}
	if err := evaluateAt(t.Context(), bp, oar.AnchorToolRejected); err != nil {
		t.Fatalf("unread rules replaced a refusal: %v", err)
	}
	// A turn that asks outside a call is held with the same reason.
	_, err := pipeline.Evaluate(t.Context(), oar.StageFromAnchor(oar.AnchorToolPreInvoke), nil)
	var unread *noticeerr.UnreadError
	if !errors.As(err, &unread) || unread.Notice != api.NoticeCodePolicyRulesUnreadable {
		t.Fatalf("evaluation without rules = %v", err)
	}
	outage = nil
	testutil.FailErr(t, "call after the rules were read", evaluateAt(t.Context(), bp, oar.AnchorToolPreInvoke))
}
