//go:build !race

package promptrender_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// Every stock tool.rejected rule delivers a true refusal to a coordinator and a
// worker across a two-turn transition, warm and fresh.
func TestRejectedRulesAcrossTwoTurnRecipients(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	env, err := loadFuzzEnvOnce()
	if err != nil {
		t.Fatalf("loadFuzzEnvOnce: %v", err)
	}
	d := env.domains
	stockBundle := env.overlays[0]
	withItemSel16 := func(b []byte, sel int) []byte {
		out := slices.Clone(b)
		out[14] = uint8(sel & 0xFF)
		if sel > 255 {
			out = append(out[:20], uint8(sel>>8))
		}
		return out
	}
	for i, r := range stockBundle.rejRules {
		if i > 65535 {
			t.Fatalf("rule index %d exceeds the selector", i)
		}
		cSeed := withItemSel16(encodeCoordinatorFuzzBytes(
			t, d, "stock", api.SessionPostureBuild, api.SessionModeAgent, "implement_investigate",
			hoststate.RootsSingleGit, hoststate.LoadingAllLoaded, hoststate.WorkflowActivePhase,
			gate.PostureBalanced, hoststate.TempScratchOnly, hoststate.MCPNone,
			2, 0, 1, 1, 0, 0, 0,
		), i)
		if cRep, cErr := executeFuzzRecipientCase(t.Context(), env, cSeed, t.TempDir()); cErr != nil || !cRep.PropertyExecuted {
			t.Errorf("coordinator %s: rep=%+v err=%v", r.Qualified(), cRep, cErr)
		}
		wSeed := withItemSel16(encodeWorkerFuzzBytes(
			t, d, "stock", "implementer", api.SessionPostureBuild, api.SessionModeAgent,
			hoststate.BranchIsolatedWorker, hoststate.WorkerLoadingAllLoaded,
			2, 0, 0, 0, 0,
		), i)
		if wRep, wErr := executeFuzzRecipientCase(t.Context(), env, wSeed, t.TempDir()); wErr != nil || !wRep.PropertyExecuted {
			t.Errorf("worker %s: rep=%+v err=%v", r.Qualified(), wRep, wErr)
		}
	}

	httpIdx := slices.IndexFunc(stockBundle.rejRules, func(r *oar.Rule) bool { return r.ID == "HTTP_REQUEST_FAILED" })
	if httpIdx < 0 {
		t.Fatal("no stock HTTP_REQUEST_FAILED rule")
	}
	stickyIdx := uint8(slices.Index(d.WorkerLoadings, hoststate.WorkerLoadingStickyOnly))
	// Turn A offers fetch_url; sticky-only loading on turn B keeps command and withholds it.
	httpTransSeed := withItemSel16(encodeWorkerFuzzBytes(
		t, d, "stock", "implementer", api.SessionPostureBuild, api.SessionModeAgent,
		hoststate.BranchIsolatedWorker, hoststate.WorkerLoadingAllLoaded,
		2, 0, 1, 3, stickyIdx,
	), httpIdx)
	rep, err := executeFuzzRecipientCase(t.Context(), env, httpTransSeed, t.TempDir())
	if err != nil || rep.OAROutcome != "matched_selected_rule" ||
		rep.MatchedContribution != "oar:tool.rejected:"+stockBundle.rejRules[httpIdx].Qualified() {
		t.Fatalf("HTTP_REQUEST_FAILED on a fetch_url-withholding turn: rep=%+v err=%v", rep, err)
	}
}

func TestCommandWorkerReceivesGuestHTTPFailure(t *testing.T) {
	env, err := loadFuzzEnvOnce()
	contractcheck.FailErr(t, "load worker guidance fixture", err)
	bundle := env.overlays[0]
	schemas, err := extpacks.LoadEffectiveRegistrySchemas(bundle.overlay.Catalog)
	contractcheck.FailErr(t, "load effective registry schemas", err)
	reach := toolreach.Offered([]string{"command"}).WithBundledPythonAvailable(true).
		WithSchemas(map[string]map[string]any{"command": schemas.Tools["command"].Schema})
	ctx := curationctx.WithSession(toolreach.WithRequest(t.Context(), reach), curationctx.Session{
		SessionID: "worker", ParentSessionID: "coordinator", Surface: "worker", Mode: string(api.SessionModeAgent), Posture: string(api.SessionPostureBuild),
	})
	pipeline := oar.NewGuardPipeline(bundle.oarRules, bundle.oarLoader, oar.NewCounterStore())
	pipeline.SetDetectors(oar.HostDetectors(nil))
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	plane := toolfeedback.BlockPlane{Pipeline: pipeline, Renderer: bundle.oarRender}
	reject := pyhttpfixture.WorkerHTTPFailure()
	err = oarproducers.RejectObservation(ctx, &plane, "command", "implementer", "worker", nil, reject)
	refusal, ok := guidance.RefusalFromError(err)
	if !ok || !errors.Is(refusal, reject) {
		t.Fatalf("lost guest failure: %v", err)
	}
	obs := oarproducers.ObserveDeliveredRefusal(refusal)
	if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.PolicyAnchor != oar.AnchorToolRejected || obs.Code != reject.Code {
		t.Fatalf("guest failure did not select its declared policy: %+v", obs)
	}
	if len(obs.NextCalls) != 1 || obs.NextCalls[0].Tool != "command" || obs.NextCalls[0].Args["python_runtime"] != "bundled" {
		t.Fatalf("guest failure did not retain bundled runtime in recovery: %+v", obs.NextCalls)
	}
}
