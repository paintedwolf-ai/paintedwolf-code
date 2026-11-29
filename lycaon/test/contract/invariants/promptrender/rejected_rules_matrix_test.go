//go:build !race

package promptrender_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/pkg/api"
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
