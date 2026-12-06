package promptrender_test

import (
	"encoding/hex"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/independence"
)

// encodeCoordinatorFuzzBytes encodes a coordinator case with web search on.
func encodeCoordinatorFuzzBytes(
	tb testing.TB,
	d *hoststate.SeedDomains,
	ovID string,
	posture api.SessionPosture,
	mode api.SessionMode,
	surfID string,
	roots hoststate.RootTopology,
	loading hoststate.LoadingMode,
	wf hoststate.WorkflowState,
	app gate.Posture,
	temp hoststate.TempState,
	mcp hoststate.MCPState,
	family, itemSel, numChanges uint8,
	ch1Axis, ch1Val, ch2Axis, ch2Val uint8,
) []byte {
	tb.Helper()
	b, err := d.EncodeCoordinator(hoststate.CoordinatorSeed{
		OverlayIndex:    overlayIndexByID(tb, d, ovID),
		SessionMode:     mode,
		Posture:         posture,
		WorkflowState:   wf,
		SurfaceID:       surfID,
		RootTopology:    roots,
		Loading:         loading,
		WebSearch:       true,
		ApprovalPosture: app,
		TempState:       temp,
		MCPState:        mcp,
	}, hoststate.SeedTail{
		Family: family, Item: uint16(itemSel), ChangeCount: numChanges,
		Changes: [2]hoststate.SeedChange{{Axis: ch1Axis, Value: ch1Val}, {Axis: ch2Axis, Value: ch2Val}},
	})
	if err != nil {
		tb.Fatalf("encode coordinator seed: %v", err)
	}
	return b
}

// encodeWorkerFuzzBytes encodes a one-root worker case with balanced approval
// and web search on.
func encodeWorkerFuzzBytes(
	tb testing.TB,
	d *hoststate.SeedDomains,
	ovID, agentID string,
	posture api.SessionPosture,
	parentMode api.SessionMode,
	branch hoststate.WorkerBranchView,
	loading hoststate.WorkerLoadingMode,
	family, itemSel, numChanges, ch1Axis, ch1Val uint8,
) []byte {
	tb.Helper()
	b, err := d.EncodeWorker(hoststate.WorkerSeed{
		OverlayIndex:      overlayIndexByID(tb, d, ovID),
		AgentID:           agentID,
		Posture:           posture,
		BranchView:        branch,
		RootCount:         1,
		Loading:           loading,
		ParentSessionMode: parentMode,
		WebSearch:         true,
		ApprovalPosture:   gate.PostureBalanced,
		TempState:         hoststate.TempNone,
	}, hoststate.SeedTail{
		Family: family, Item: uint16(itemSel), ChangeCount: numChanges,
		Changes: [2]hoststate.SeedChange{{Axis: ch1Axis, Value: ch1Val}},
	})
	if err != nil {
		tb.Fatalf("encode worker seed: %v", err)
	}
	return b
}

func overlayIndexByID(tb testing.TB, d *hoststate.SeedDomains, id string) int {
	tb.Helper()
	i := slices.IndexFunc(d.Overlays, func(o hoststate.PackOverlay) bool { return o.ID == id })
	if i < 0 {
		tb.Fatalf("no overlay %q", id)
	}
	return i
}

// fuzzSeeds are the fuzz target's named seeds: reachable coordinator and
// worker states and the transitions its properties compare.
func fuzzSeeds(tb testing.TB, d *hoststate.SeedDomains) [][]byte {
	return [][]byte{
		// Reachable coordinator standing + live-job warm-cache control (0 changes).
		encodeCoordinatorFuzzBytes(
			tb, d, "stock", api.SessionPostureBuild, api.SessionModeAgent, "implement_investigate",
			hoststate.RootsSingleGit, hoststate.LoadingAllLoaded, hoststate.WorkflowActivePhase,
			gate.PostureBalanced, hoststate.TempScratchOnly, hoststate.MCPNone,
			0, 0, 0, 0, 0, 0, 0,
		),
		// Reachable worker persona + live-job check.
		encodeWorkerFuzzBytes(
			tb, d, "stock", "implementer", api.SessionPostureBuild, api.SessionModeAgent,
			hoststate.BranchIsolatedWorker, hoststate.WorkerLoadingAllLoaded,
			0, 0, 0, 0, 0,
		),
		// Coordinator two-turn transition changing projected capability (Ask -> Agent, axisSel=0).
		encodeCoordinatorFuzzBytes(
			tb, d, "stock", api.SessionPostureBuild, api.SessionModeAsk, "implement_investigate",
			hoststate.RootsSingleGit, hoststate.LoadingFloorOnly, hoststate.WorkflowActivePhase,
			gate.PostureBalanced, hoststate.TempScratchOnly, hoststate.MCPNone,
			0, 0, 1, 0, 0, 0, 0,
		),
		// Skill body render across loading transition (LoadingFloorOnly -> LoadingAllLoaded, axisSel=4, valSel=0).
		encodeCoordinatorFuzzBytes(
			tb, d, "stock", api.SessionPostureBuild, api.SessionModeAgent, "implement_investigate",
			hoststate.RootsSingleGit, hoststate.LoadingFloorOnly, hoststate.WorkflowActivePhase,
			gate.PostureBalanced, hoststate.TempNone, hoststate.MCPNone,
			1, 0, 1, 4, 0, 0, 0,
		),
		// OAR tool.rejected recovery across posture transition (build -> spec).
		encodeCoordinatorFuzzBytes(
			tb, d, "stock", api.SessionPostureBuild, api.SessionModeAgent, "implement_investigate",
			hoststate.RootsSingleGit, hoststate.LoadingAllLoaded, hoststate.WorkflowActivePhase,
			gate.PostureBalanced, hoststate.TempNone, hoststate.MCPNone,
			2, 0, 1, 1, 0, 0, 0,
		),
		// Coordinator inject transition across root topology flip (family=3).
		encodeCoordinatorFuzzBytes(
			tb, d, "stock", api.SessionPostureBuild, api.SessionModeAgent, "implement_investigate",
			hoststate.RootsSingleGit, hoststate.LoadingAllLoaded, hoststate.WorkflowActivePhase,
			gate.PostureBalanced, hoststate.TempScratchOnly, hoststate.MCPNone,
			3, 0, 1, 3, 0, 0, 0,
		),
		// Coordinator kick transition across root topology flip (family=4, RootsChangedKickData).
		encodeCoordinatorFuzzBytes(
			tb, d, "stock", api.SessionPostureBuild, api.SessionModeAgent, "implement_investigate",
			hoststate.RootsSingleGit, hoststate.LoadingAllLoaded, hoststate.WorkflowActivePhase,
			gate.PostureBalanced, hoststate.TempNone, hoststate.MCPNone,
			4, 0, 1, 3, 2, 0, 0,
		),
		// Compaction/recall continuation across loading flip (family=5).
		encodeCoordinatorFuzzBytes(
			tb, d, "stock", api.SessionPostureBuild, api.SessionModeAgent, "implement_investigate",
			hoststate.RootsSingleGit, hoststate.LoadingFloorOnly, hoststate.WorkflowActivePhase,
			gate.PostureBalanced, hoststate.TempNone, hoststate.MCPNone,
			5, 0, 1, 4, 0, 0, 0,
		),
		// Worker inject transition with forwarded attachments & elision (family=3, itemSel=2).
		encodeWorkerFuzzBytes(
			tb, d, "stock", "implementer", api.SessionPostureBuild, api.SessionModeAgent,
			hoststate.BranchIsolatedWorker, hoststate.WorkerLoadingAllLoaded,
			3, 2, 1, 2, 0,
		),
		// Worker kick transition across posture flip (family=4).
		encodeWorkerFuzzBytes(
			tb, d, "stock", "repo-researcher", api.SessionPostureBuild, api.SessionModeAgent,
			hoststate.BranchMainGit, hoststate.WorkerLoadingAllLoaded,
			4, 0, 1, 1, 0,
		),
		// Worker compaction/recall transition across loading flip (family=5).
		encodeWorkerFuzzBytes(
			tb, d, "stock", "implementer", api.SessionPostureBuild, api.SessionModeAgent,
			hoststate.BranchIsolatedWorker, hoststate.WorkerLoadingStickyOnly,
			5, 0, 1, 3, 0,
		),
	}
}

// FuzzRecipientGuidanceAcrossHostStates fuzzes recipient guidance over
// deterministic byte-decoded two-turn coordinator and worker states.
func FuzzRecipientGuidanceAcrossHostStates(f *testing.F) {
	f.Cleanup(hoststate.HoldAuthorityMemos())
	env, err := loadFuzzEnvOnce()
	if err != nil {
		f.Fatalf("loadFuzzEnvOnce: %v", err)
	}
	d := env.domains

	for _, seed := range fuzzSeeds(f, d) {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		tracker := hoststate.NewCoverageTracker()
		tracker.ObserveConditions(nil, nil)
		restore := tracker.Install()
		rep, runErr := executeFuzzRecipientCase(t.Context(), env, data, t.TempDir())
		restore()
		if runErr != nil {
			t.Fatalf("fuzz recipient guidance failed (property=%s, recipient=%s, A=%s, B=%s, contrib=%s, corpus=%s): %v",
				rep.FailedProperty, rep.Recipient, rep.TurnACoords, rep.TurnBCoords, rep.SelectedContribution, rep.CorpusHex, runErr)
		}
		// An OAR condition's atoms come from the evaluator's own parse, so
		// fully known atoms always recompose the decision it took.
		for _, c := range tracker.Conditions() {
			for _, v := range c.Vectors {
				if c.Family == "oar" && !slices.Contains(v.Atoms, independence.Unknown) && !v.Recomposes {
					t.Fatalf("OAR condition %s %q: atoms %v do not recompose decision %t (A=%s, B=%s, corpus=%s)",
						c.Site, c.Source, v.Atoms, v.Decision, rep.TurnACoords, rep.TurnBCoords, rep.CorpusHex)
				}
			}
		}
	})
}

// A feasible coordinator state outside the enumerated matrix, resolved through
// the same production identities, satisfies the recipient properties.
func TestRecipientGuidanceOnOffMatrixCoordinatorState(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	env, err := loadFuzzEnvOnce()
	if err != nil {
		t.Fatalf("loadFuzzEnvOnce: %v", err)
	}
	d := env.domains
	nonStockIdx := slices.IndexFunc(d.Overlays, func(ov hoststate.PackOverlay) bool {
		return ov.ID != "stock" && ov.ID != "without-implement"
	})
	if nonStockIdx < 0 {
		t.Fatal("no site overlay in the seed domains")
	}
	st, err := hoststate.ResolveCoordinatorSeed(d, hoststate.CoordinatorSeed{
		OverlayIndex:          nonStockIdx,
		SessionMode:           api.SessionModeAsk,
		Posture:               api.SessionPostureSpec,
		WorkflowState:         hoststate.WorkflowWorkersInFlight,
		SurfaceID:             "implement_investigate",
		RootTopology:          hoststate.RootsDualNonGitFirst,
		Loading:               hoststate.LoadingPartlyLoaded,
		WebSearch:             true,
		Vision:                true,
		CommandExternalHidden: true,
		ApprovalPosture:       gate.PostureStrict,
		TempState:             hoststate.TempScratchOnly,
		MCPState:              hoststate.MCPReadOnlyHint,
	})
	if err != nil || st.Excluded {
		t.Fatalf("off-matrix state failed or excluded: st=%+v err=%v", st, err)
	}
	for family := range fuzzTransitionFamilyCount {
		rep, err := runCoordinatorTwoTurnProperties(
			t.Context(), env, env.overlays[nonStockIdx], st, st, family, 0, t.TempDir(),
			FuzzCaseReport{Recipient: "coordinator", TurnACoords: st.ID, TurnBCoords: st.ID},
		)
		if err != nil {
			t.Fatalf("family %d on %s (property=%s): %v", family, st.ID, rep.FailedProperty, err)
		}
	}
}

// TestWorkerCloseoutKicksFollowOverlayRegistration witnesses both the negative
// overlay (without-security: no security-pack binding registered, omitted
// delivery with zero fallback) and the positive neighboring overlay (stock:
// binding registered and full worker closeout guidance rendered cleanly) for
// both worker.closeout and worker.cancel.closeout.
func TestWorkerCloseoutKicksFollowOverlayRegistration(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	env, err := loadFuzzEnvOnce()
	if err != nil {
		t.Fatalf("loadFuzzEnvOnce: %v", err)
	}
	for _, tc := range []struct {
		overlayID   string
		wantOmitted bool
	}{
		{overlayID: "without-security", wantOmitted: true},
		{overlayID: "stock", wantOmitted: false},
	} {
		ovIdx := slices.IndexFunc(env.domains.Overlays, func(ov hoststate.PackOverlay) bool {
			return ov.ID == tc.overlayID
		})
		if ovIdx < 0 {
			t.Fatalf("%s overlay not found in seed domains", tc.overlayID)
		}
		bundle := env.overlays[ovIdx]
		if len(bundle.overlay.WorkerAgents) == 0 {
			t.Fatalf("%s overlay has no worker agents", tc.overlayID)
		}
		st, err := hoststate.ResolveWorkerSeed(t.Context(), env.domains, hoststate.WorkerSeed{
			OverlayIndex:      ovIdx,
			AgentID:           bundle.overlay.WorkerAgents[0].ID,
			ParentSessionMode: api.SessionModeAgent,
			Posture:           api.SessionPostureBuild,
			ApprovalPosture:   gate.PostureStrict,
			TempState:         hoststate.TempNone,
			RootCount:         1,
		})
		if err != nil || st.Excluded {
			t.Fatalf("%s ResolveWorkerSeed failed: st=%+v err=%v", tc.overlayID, st, err)
		}
		auth, err := hoststate.FreezeWorkerAuthority(t.Context(), st)
		if err != nil {
			t.Fatalf("%s FreezeWorkerAuthority: %v", tc.overlayID, err)
		}
		for itemSel := range 2 {
			rep, err := runWorkerKickTwoTurnFuzzCheck(
				t.Context(), env, bundle, st, st, auth, auth, itemSel,
				FuzzCaseReport{Recipient: "worker", TurnACoords: st.ID, TurnBCoords: st.ID},
			)
			if err != nil {
				t.Fatalf("%s itemSel=%d failed (contrib=%s property=%s): %v",
					tc.overlayID, itemSel, rep.SelectedContribution, rep.FailedProperty, err)
			}
			if !rep.PropertyExecuted || rep.OmittedOutcome != tc.wantOmitted {
				t.Fatalf("%s itemSel=%d (%s): PropertyExecuted=%t OmittedOutcome=%t, want omitted=%t",
					tc.overlayID, itemSel, rep.SelectedContribution, rep.PropertyExecuted, rep.OmittedOutcome, tc.wantOmitted)
			}
		}
	}
}

// Worker inject bindings (inject.worker_board, inject.worker_leg,
// inject.worker_task_assignment, inject.worker_task_preamble) live in
// painted-wolf/security. Production resolves each session's overlay-scoped
// anchor.Registry via anchor.SetAnchorsFor (app/build_oar.go): on
// without-security, anchor.RenderInformWithReader fails closed with no inform
// binding and emits no fallback; on the neighboring stock overlay, all four
// worker injects render cleanly with zero claim violations.
func TestWorkerInjectsFollowOverlayRegistration(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	env, err := loadFuzzEnvOnce()
	if err != nil {
		t.Fatalf("loadFuzzEnvOnce: %v", err)
	}
	d := env.domains

	t.Run("wave3_worker_leg_corpus_without_security", func(t *testing.T) {
		raw, err := hex.DecodeString("0101393030373030303030303039313030303030303030")
		if err != nil {
			t.Fatalf("decode corpus: %v", err)
		}
		rep, err := executeFuzzRecipientCase(t.Context(), env, raw, t.TempDir())
		if err != nil {
			t.Fatalf("executeFuzzRecipientCase failed (property=%s, contrib=%s): %v", rep.FailedProperty, rep.SelectedContribution, err)
		}
		if !rep.PropertyExecuted || !rep.OmittedOutcome || rep.SelectedContribution != "inject:worker:worker-leg" {
			t.Fatalf("unexpected report: %+v", rep)
		}
	})

	cases := []struct {
		overlayID   string
		wantOmitted bool
	}{
		{overlayID: "without-security", wantOmitted: true},
		{overlayID: "stock", wantOmitted: false},
	}
	injectNames := []string{"worker-board", "worker-leg", "worker-task-assignment", "worker-task-preamble"}

	for _, tc := range cases {
		t.Run(tc.overlayID, func(t *testing.T) {
			ovIdx := overlayIndexByID(t, d, tc.overlayID)
			st, err := hoststate.ResolveWorkerSeed(t.Context(), d, hoststate.WorkerSeed{
				OverlayIndex:      ovIdx,
				AgentID:           "implementer",
				Posture:           api.SessionPostureBuild,
				BranchView:        hoststate.BranchIsolatedWorker,
				RootCount:         1,
				Loading:           hoststate.WorkerLoadingAllLoaded,
				ParentSessionMode: api.SessionModeAgent,
				WebSearch:         true,
				ApprovalPosture:   gate.PostureBalanced,
				TempState:         hoststate.TempNone,
			})
			if err != nil || st.Excluded {
				t.Fatalf("resolve worker state on %s: st=%+v err=%v", tc.overlayID, st, err)
			}
			auth, err := hoststate.FreezeWorkerAuthority(t.Context(), st)
			if err != nil {
				t.Fatalf("freeze worker authority on %s: %v", tc.overlayID, err)
			}
			for itemSel, name := range injectNames {
				t.Run(name, func(t *testing.T) {
					rep, err := runWorkerInjectTwoTurnFuzzCheck(
						t.Context(), env, env.overlays[ovIdx], st, st, auth, auth, itemSel,
						FuzzCaseReport{Recipient: "worker", TurnACoords: st.ID, TurnBCoords: st.ID},
					)
					if err != nil {
						t.Fatalf("worker inject %s on %s failed (property=%s): %v", name, tc.overlayID, rep.FailedProperty, err)
					}
					if !rep.PropertyExecuted {
						t.Fatalf("worker inject %s on %s did not execute property: %+v", name, tc.overlayID, rep)
					}
					if rep.OmittedOutcome != tc.wantOmitted {
						t.Fatalf("worker inject %s on %s: OmittedOutcome=%t, want %t (report=%+v)", name, tc.overlayID, rep.OmittedOutcome, tc.wantOmitted, rep)
					}
				})
			}
		})
	}
}
