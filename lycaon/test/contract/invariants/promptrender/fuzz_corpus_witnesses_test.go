package promptrender_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	sessionprofiles "github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// The committed fuzz corpus found three defects. Each stays a regression by
// what it names, built from production domain members, so a codec change that
// moves a corpus byte to another row keeps the named condition and outcome.
func TestFuzzCorpusSemanticWitnesses(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	env, err := loadFuzzEnvOnce()
	if err != nil {
		t.Fatalf("loadFuzzEnvOnce: %v", err)
	}
	d := env.domains
	run := func(t *testing.T, seed []byte) FuzzCaseReport {
		t.Helper()
		rep, err := executeFuzzRecipientCase(t.Context(), env, seed, t.TempDir())
		if err != nil || !rep.PropertyExecuted {
			t.Fatalf("rep=%+v err=%v", rep, err)
		}
		return rep
	}

	// 7a8c30225a082d3d: worker personas with web search off, which withholds
	// the web tools.
	t.Run("worker_personas_with_web_search_disabled", func(t *testing.T) {
		for _, agent := range []string{"implementer", "web-researcher", "security-reviewer", "repo-researcher"} {
			seed := hoststate.WorkerSeed{
				OverlayIndex: overlayIndexByID(t, d, "stock"), AgentID: agent, Posture: api.SessionPostureBuild,
				BranchView: hoststate.BranchMainGit, RootCount: 1, Loading: hoststate.WorkerLoadingAllLoaded,
				ParentSessionMode: api.SessionModeAgent, ApprovalPosture: gate.PostureBalanced, TempState: hoststate.TempNone,
			}
			if agent == "implementer" {
				seed.BranchView = hoststate.BranchIsolatedWorker
			}
			ws, err := hoststate.ResolveWorkerSeed(t.Context(), d, seed)
			if err != nil || ws.WebSearch {
				t.Fatalf("%s: resolved %s err=%v, want a web-off worker", agent, ws.ID, err)
			}
			raw, err := d.EncodeWorker(seed, hoststate.SeedTail{})
			if err != nil {
				t.Fatalf("%s: encode: %v", agent, err)
			}
			if !ws.Excluded {
				run(t, raw)
				continue
			}
			// Production withholds this agent without web search; the case
			// reports that exclusion with its production reason.
			rep, err := executeFuzzRecipientCase(t.Context(), env, raw, t.TempDir())
			if err != nil || !rep.Excluded || rep.ExcludedReason == "" {
				t.Fatalf("%s: rep=%+v err=%v, want an exclusion with a production reason", agent, rep, err)
			}
		}
	})

	// 028e1c4e90279a32 and f8ffc935d6763379: every surface the matrix admits
	// for a coordinator whose catalog has the implement or the hitl pack
	// removed still renders true guidance; neither pack may hold a template a
	// platform surface includes.
	for _, overlay := range []string{"without-implement", "without-hitl"} {
		t.Run("coordinator_"+overlay, func(t *testing.T) {
			states, err := hoststate.CoordinatorStates(t.Context())
			contractcheck.FailErr(t, "hoststate.CoordinatorStates failed", err)
			ran := map[string]bool{}
			for _, st := range states {
				if st.Excluded || st.PackOverlayID != overlay || ran[st.TurnProfile.SurfaceID] {
					continue
				}
				ran[st.TurnProfile.SurfaceID] = true
				bundle := env.overlays[overlayIndexByID(t, d, st.PackOverlayID)]
				for family := range fuzzTransitionFamilyCount {
					rep, err := runCoordinatorTwoTurnProperties(t.Context(), env, bundle, st, st, family, 0, t.TempDir(),
						FuzzCaseReport{Recipient: "coordinator", TurnACoords: st.ID, TurnBCoords: st.ID})
					if err != nil {
						t.Fatalf("family %d on %s (property=%s): %v", family, st.ID, rep.FailedProperty, err)
					}
				}
			}
			if len(ran) == 0 {
				t.Fatalf("the matrix admits no coordinator on %s", overlay)
			}
		})
	}

	// build_git_to_spec_nongit: the masked two-axis interaction, a live job
	// across a turn whose posture and primary-root Git both change.
	t.Run("posture_and_primary_git_change_together", func(t *testing.T) {
		spec := slices.IndexFunc(d.Postures, func(p sessionprofiles.PostureSpec) bool { return p.ID == api.SessionPostureSpec })
		nonGit := slices.Index(d.RootTopologies, hoststate.RootsSingleNonGit)
		if spec < 0 || nonGit < 0 {
			t.Fatal("spec posture or single non-Git topology missing from the seed domains")
		}
		raw := encodeCoordinatorFuzzBytes(
			t, d, "stock", api.SessionPostureBuild, api.SessionModeAgent, "implement_investigate",
			hoststate.RootsSingleGit, hoststate.LoadingAllLoaded, hoststate.WorkflowActivePhase,
			gate.PostureBalanced, hoststate.TempScratchOnly, hoststate.MCPNone,
			0, 0, 2, 1, uint8(spec), 3, uint8(nonGit),
		)
		rep := run(t, raw)
		decoded, err := d.Decode(raw)
		contractcheck.FailErr(t, "d.Decode failed", err)
		b := decoded.Coordinator
		for _, ch := range decoded.Tail.Changes[:2] {
			b = mutateCoordinatorSeed(d, b, ch.Axis, ch.Value)
		}
		stB, err := hoststate.ResolveCoordinatorSeed(d, b)
		if err != nil || stB.Posture != api.SessionPostureSpec || stB.HasGit {
			t.Fatalf("turn B %s (rep B %s) err=%v, want spec posture without primary-root Git", stB.ID, rep.TurnBCoords, err)
		}
	})
}
