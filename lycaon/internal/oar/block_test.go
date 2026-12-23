package oar

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestEvaluateBlockSchemaObservation(t *testing.T) {
	ensureCatalog(t)
	l, err := NewLoader(schemaDir(t))
	testutil.FailErr(t, "loader", err)
	rs, err := l.LoadDir(hintsDir(t))
	testutil.FailErr(t, "load", err)
	p := NewGuardPipeline(rs, l, NewCounterStore())
	p.EnableAnchor(AnchorToolRejected)

	gc := NewGuardContext()
	gc.Invocation.Tool = "command_output"
	gc.ObservedRejectCode = policycode.CommandOutputNoLiveJob
	gc.Invocation.ArgValidationErrors = []string{"no_live_job"}
	gc.PutRejectData(policycode.CommandOutputNoLiveJob.String(), map[string]any{"handle": "job-1"})
	res, err := p.EvaluateBlock(context.Background(), AnchorToolRejected, gc)
	testutil.FailErr(t, "EvaluateBlock", err)
	if !res.Enforced || res.Decision == nil {
		t.Fatalf("want 1 enforced decision, got %#v", res)
	}
	if res.Decision.Code != policycode.CommandOutputNoLiveJob {
		t.Fatalf("got %s", res.Decision.Code)
	}
	if res.Decision.Data["handle"] != "job-1" {
		t.Fatalf("data=%#v", res.Decision.Data)
	}
}

// Rejection data is attached before rule evaluation.
func TestEvaluateBlockRejectDataBeforeEval(t *testing.T) {
	ensureCatalog(t)
	l, err := NewLoader(schemaDir(t))
	testutil.FailErr(t, "loader", err)
	rs, err := l.LoadDir(hintsDir(t))
	testutil.FailErr(t, "load", err)
	p := NewGuardPipeline(rs, l, NewCounterStore())
	p.EnableAnchor(AnchorToolRejected)

	gc := NewGuardContext()
	gc.Invocation.Tool = "read"
	gc.ObservedRejectCode = policycode.ReadPathNotFound
	gc.Rejection.NotFound = true
	gc.PutRejectData("READ_PATH_NOT_FOUND", map[string]any{"path": "weather_cli/cli.py"})
	res, err := p.EvaluateBlock(context.Background(), AnchorToolRejected, gc)
	testutil.FailErr(t, "EvaluateBlock", err)
	if !res.Enforced || res.Decision == nil {
		t.Fatalf("want 1 enforced decision, got %#v", res)
	}
	if res.Decision.Code != policycode.ReadPathNotFound {
		t.Fatalf("got %s", res.Decision.Code)
	}
	if res.Decision.Data["path"] != "weather_cli/cli.py" {
		t.Fatalf("Decision.Data must carry path; got %#v", res.Decision.Data)
	}
	if res.Decision.Data["tool"] != "read" {
		t.Fatalf("Decision.Data must merge tool; got %#v", res.Decision.Data)
	}
}

// EvaluateBlock stays dormant on an anchor until EnableAnchor, even when a
// selected rule would fire there.
func TestEvaluateBlockDormantUntilAnchorEnabled(t *testing.T) {
	ensureCatalog(t)
	l, err := NewLoader(schemaDir(t))
	testutil.FailErr(t, "loader", err)
	r := &Rule{
		ID: "ALWAYS", Kind: KindPolicy, Anchor: AnchorToolPreInvoke,
		Effect: oarcore.EffectWarn, Enforcement: "enforce",
	}
	p := NewGuardPipeline(NewRuleSet([]*Rule{r}), l, NewCounterStore())
	res, err := p.EvaluateBlock(context.Background(), AnchorToolPreInvoke, NewGuardContext())
	testutil.FailErr(t, "eval dormant", err)
	if res.Enforced || res.Decision != nil {
		t.Fatalf("dormant anchor decided: %#v", res)
	}
	p.EnableAnchor(AnchorToolPreInvoke)
	res, err = p.EvaluateBlock(context.Background(), AnchorToolPreInvoke, NewGuardContext())
	testutil.FailErr(t, "eval enabled", err)
	if res.Decision == nil || res.Decision.Rule != "ALWAYS" {
		t.Fatalf("enabled anchor did not decide: %#v", res)
	}
}

func TestEvaluateBlockEmptyWhenFires(t *testing.T) {
	// : a selected rule with neither when nor flow fires.
	ensureCatalog(t)
	l, err := NewLoader(schemaDir(t))
	testutil.FailErr(t, "loader", err)
	r := &Rule{
		ID: "ALWAYS", Kind: KindPolicy, Anchor: AnchorToolPreInvoke,
		Effect: oarcore.EffectWarn, Enforcement: "enforce",
	}
	p := NewGuardPipeline(NewRuleSet([]*Rule{r}), l, NewCounterStore())
	p.EnableAnchor(AnchorToolPreInvoke)
	res, err := p.EvaluateBlock(context.Background(), AnchorToolPreInvoke, NewGuardContext())
	testutil.FailErr(t, "eval", err)
	if res.Decision == nil || res.Decision.Effect != oarcore.EffectWarn || res.Decision.Rule != "ALWAYS" {
		t.Fatalf("empty when must fire: %#v", res.Decision)
	}
}
