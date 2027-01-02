//go:build !race

package promptrender_test

import (
	"slices"
	"strings"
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
		cRep, cErr := executeFuzzRecipientCase(t.Context(), env, cSeed, t.TempDir())
		if cErr != nil || !cRep.PropertyExecuted {
			t.Errorf("coordinator %s: rep=%+v err=%v", r.Qualified(), cRep, cErr)
		}
		wSeed := withItemSel16(encodeWorkerFuzzBytes(
			t, d, "stock", "implementer", api.SessionPostureBuild, api.SessionModeAgent,
			hoststate.BranchIsolatedWorker, hoststate.WorkerLoadingAllLoaded,
			2, 0, 0, 0, 0,
		), i)
		wRep, wErr := executeFuzzRecipientCase(t.Context(), env, wSeed, t.TempDir())
		if wErr != nil || !wRep.PropertyExecuted {
			t.Errorf("worker %s: rep=%+v err=%v", r.Qualified(), wRep, wErr)
		}
		wantContrib := "oar:tool.rejected:" + r.Qualified()
		matched := func(rep FuzzCaseReport) bool {
			return rep.OAROutcome == "matched_selected_rule" && rep.MatchedContribution == wantContrib
		}
		wantsCoord := len(r.Audience) == 0 || slices.Contains(r.Audience, "coordinator")
		wantsWorker := len(r.Audience) == 0 || slices.Contains(r.Audience, "worker")
		coordMatched := matched(cRep)
		if wantsCoord && !coordMatched {
			for _, extra := range []struct {
				surfaceID string
				loading   hoststate.LoadingMode
			}{
				{"implement_overlay_promote", hoststate.LoadingAllLoaded},
				{"recon_reconcile", hoststate.LoadingFloorOnly},
				{"workflow_compose", hoststate.LoadingFloorOnly},
			} {
				extraSeed := withItemSel16(encodeCoordinatorFuzzBytes(
					t, d, "stock", api.SessionPostureBuild, api.SessionModeAgent, extra.surfaceID,
					hoststate.RootsSingleGit, extra.loading, hoststate.WorkflowActivePhase,
					gate.PostureBalanced, hoststate.TempScratchOnly, hoststate.MCPNone,
					2, 0, 1, 1, 0, 0, 0,
				), i)
				eRep, eErr := executeFuzzRecipientCase(t.Context(), env, extraSeed, t.TempDir())
				if eErr != nil || !eRep.PropertyExecuted {
					t.Errorf("coordinator(%s) %s: rep=%+v err=%v", extra.surfaceID, r.Qualified(), eRep, eErr)
					continue
				}
				if matched(eRep) {
					coordMatched = true
					break
				}
			}
		}
		workerMatched := matched(wRep)
		if wantsCoord && !coordMatched && cRep.OAROutcome != "tool_unavailable" {
			t.Errorf("coordinator-applicable rule %s did not match coordinator (%s, %s) or fallback coordinator surfaces",
				r.Qualified(), cRep.OAROutcome, cRep.MatchedContribution)
		}
		if wantsWorker && !workerMatched && wRep.OAROutcome != "tool_unavailable" {
			t.Errorf("worker-applicable rule %s did not match worker (%s, %s)",
				r.Qualified(), wRep.OAROutcome, wRep.MatchedContribution)
		}
		if !coordMatched && !workerMatched {
			t.Errorf("rule %s matched neither coordinator (%s, %s) nor worker (%s, %s) nor fallback coordinator surfaces",
				r.Qualified(), cRep.OAROutcome, cRep.MatchedContribution, wRep.OAROutcome, wRep.MatchedContribution)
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

// Exercise the worker refusal delivery boundary with only Python available on its next request.
func TestPythonOnlyWorkerReceivesHTTPFailure(t *testing.T) {
	env, err := loadFuzzEnvOnce()
	contractcheck.FailErr(t, "load worker guidance fixture", err)
	bundle := env.overlays[0]
	schemas, err := extpacks.LoadEffectiveRegistrySchemas(bundle.overlay.Catalog)
	contractcheck.FailErr(t, "load effective registry schemas", err)
	reach := toolreach.Offered([]string{"python"}).WithSchemas(map[string]map[string]any{"python": schemas.Tools["python"].Schema})
	ctx := curationctx.WithSession(toolreach.WithRequest(t.Context(), reach), curationctx.Session{
		SessionID: "worker", ParentSessionID: "coordinator", Surface: "worker", Mode: string(api.SessionModeAgent), Posture: string(api.SessionPostureBuild),
	})
	pipeline := oar.NewGuardPipeline(bundle.oarRules, bundle.oarLoader, oar.NewCounterStore())
	pipeline.SetDetectors(oar.HostDetectors(nil))
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	plane := toolfeedback.BlockPlane{Pipeline: pipeline, Renderer: bundle.oarRender}
	const reason = "response ended before completion"
	refusalErr := plane.RejectObservation(ctx, "python", "implementer", nil, pyhttpfixture.WorkerHTTPFailure())
	refusal, ok := guidance.RefusalFromError(refusalErr)
	if !ok || refusal == nil {
		t.Fatalf("no worker refusal: %v", refusalErr)
	}
	for _, want := range []string{"The host stopped the requests call.", reason, "portablepython.help", "requests"} {
		if !strings.Contains(refusal.Body, want) {
			t.Fatalf("worker refusal missing %q: %s", want, refusal.Body)
		}
	}
	if strings.Contains(refusal.Body, "curl") {
		t.Fatal("worker received unreachable native curl advice")
	}
}
