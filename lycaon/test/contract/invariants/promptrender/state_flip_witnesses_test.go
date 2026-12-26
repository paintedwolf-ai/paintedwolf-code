package promptrender_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/invariants/promptrender"
)

func mustStock(t *testing.T) *promptrender.Stock {
	t.Helper()
	s, err := promptrender.LoadStock(t.Context())
	if err != nil {
		t.Fatalf("LoadStock: %v", err)
	}
	return s
}

func pickCoordState(t *testing.T, states []hoststate.CoordinatorState, pred func(hoststate.CoordinatorState) bool) hoststate.CoordinatorState {
	t.Helper()
	for _, st := range states {
		if !st.Excluded && st.PackOverlayID == "stock" && pred(st) {
			return st
		}
	}
	t.Fatal("no matching CoordinatorState found")
	return hoststate.CoordinatorState{}
}

// Each single host-state flip changes the action a recipient is given: the
// fact, offered tool or parsed call follows the flipped state.
func TestGuidanceFollowsSingleHostStateFlips(t *testing.T) {
	t.Parallel()
	t.Cleanup(hoststate.HoldAuthorityMemos())
	s := mustStock(t)
	states, err := hoststate.CoordinatorStates(t.Context())
	if err != nil {
		t.Fatalf("CoordinatorStates: %v", err)
	}
	investigate := func(mode api.SessionMode, posture api.SessionPosture, loading hoststate.LoadingMode, roots hoststate.RootTopology) hoststate.CoordinatorState {
		return pickCoordState(t, states, func(c hoststate.CoordinatorState) bool {
			return c.SessionMode == mode && c.Posture == posture && c.TurnProfile.SurfaceID == "implement_investigate" &&
				c.Loading == loading && c.RootTopology == roots
		})
	}

	t.Run("git_commit_follows_primary_root_and_posture", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			st         hoststate.CoordinatorState
			commit     bool
			anyGitRead bool
		}{
			{investigate(api.SessionModeAgent, api.SessionPostureBuild, hoststate.LoadingAllLoaded, hoststate.RootsDualGitFirst), true, true},
			{investigate(api.SessionModeAgent, api.SessionPostureBuild, hoststate.LoadingAllLoaded, hoststate.RootsDualNonGitFirst), false, true},
			{investigate(api.SessionModeAgent, api.SessionPostureSpec, hoststate.LoadingAllLoaded, hoststate.RootsDualGitFirst), false, true},
		} {
			facts := freezeCoord(t, tc.st).Reader.Facts()
			if facts["can_git_commit"] != tc.commit || facts["can_any_git_read"] != tc.anyGitRead {
				t.Errorf("%s: can_git_commit=%v can_any_git_read=%v, want %t %t", tc.st.ID, facts["can_git_commit"], facts["can_any_git_read"], tc.commit, tc.anyGitRead)
			}
		}
	})

	t.Run("verification_call_follows_loading_and_posture", func(t *testing.T) {
		t.Parallel()
		type offer struct{ commandVerify, verify, load bool }
		for _, tc := range []struct {
			st   hoststate.CoordinatorState
			want func(offer) bool
		}{
			{investigate(api.SessionModeAgent, api.SessionPostureBuild, hoststate.LoadingAllLoaded, hoststate.RootsSingleGit), func(o offer) bool { return o.commandVerify || o.verify }},
			{investigate(api.SessionModeAgent, api.SessionPostureBuild, hoststate.LoadingFloorOnly, hoststate.RootsSingleGit), func(o offer) bool { return !o.verify }},
			{investigate(api.SessionModeAgent, api.SessionPostureSpec, hoststate.LoadingAllLoaded, hoststate.RootsSingleGit), func(o offer) bool { return !o.commandVerify && o.verify }},
			{investigate(api.SessionModeAgent, api.SessionPostureSpec, hoststate.LoadingFloorOnly, hoststate.RootsSingleGit), func(o offer) bool { return !o.commandVerify && !o.verify }},
		} {
			text := renderStandingForWitness(t, s, tc.st, "./task test:digest")
			calls := toolvocabtest.ParseCallExamples(s.Names, text)
			got := offer{
				commandVerify: slices.ContainsFunc(calls, func(c toolvocabtest.CallExample) bool { return c.Tool == "command" && c.Args["verification"] == true }),
				verify:        slices.ContainsFunc(calls, func(c toolvocabtest.CallExample) bool { return c.Tool == "verify" }),
				load:          slices.Contains(toolvocab.ToolsIn(s.Names, text), "request_tools"),
			}
			if !tc.want(got) {
				t.Errorf("%s: parsed verification calls %+v", tc.st.ID, got)
			}
		}
	})

	t.Run("pack_board_follows_attached_folders", func(t *testing.T) {
		t.Parallel()
		park := func(roots hoststate.RootTopology) hoststate.CoordinatorState {
			return pickCoordState(t, states, func(c hoststate.CoordinatorState) bool {
				return c.SessionMode == api.SessionModeAgent && c.Posture == api.SessionPostureBuild &&
					c.WorkflowState == hoststate.WorkflowWorkersInFlight && c.RootTopology == roots
			})
		}
		oneRoot, zeroRoot := park(hoststate.RootsSingleGit), park(hoststate.RootsNone)
		if zeroRoot.TurnProfile.SurfaceID != "implement_park" {
			t.Fatalf("folderless workers-in-flight surface = %q, want implement_park", zeroRoot.TurnProfile.SurfaceID)
		}
		if !slices.Contains(toolvocab.ToolsIn(s.Names, renderStandingForWitness(t, s, oneRoot, "")), "pack_board") {
			t.Errorf("%s: pack_board not named with one folder attached", oneRoot.ID)
		}
		if slices.Contains(toolvocab.ToolsIn(s.Names, renderStandingForWitness(t, s, zeroRoot, "")), "pack_board") {
			t.Errorf("%s: pack_board named with no folder attached", zeroRoot.ID)
		}
	})

	t.Run("compaction_texts_name_the_route_their_reader_has", func(t *testing.T) {
		t.Parallel()
		gr := prompts.NewGuidanceRenderer(s.Engine())
		withheld := recordrelations.Reach{DeniedKinds: recordrelations.AllKinds()}
		for ref, occ := range map[string]map[string]any{
			"compaction/continuation-record": {
				"level": "references", "omitted_through_ord": 8, "through_ord": 10,
				"compacted_sources": []map[string]any{{"tool": "command", "handles": []string{"read#1"}, "message_id": "m-1"}},
			},
			"compaction/tool-result-reference":      {"tool": "command", "outcome": "completed", "message_id": "m-1"},
			"compaction/command-exchange-reference": {"message_id": "m-1", "records_json": "[]"},
			"compaction/context-trimmed":            nil,
		} {
			for _, tc := range []struct {
				name            string
				reach           toolreach.Request
				records, recall bool
			}{
				{"records and recall", promptstest.RecordsReach(t, recordrelations.Reach{}, "command", "recall"), true, false},
				{"records withheld", promptstest.RecordsReach(t, withheld, "command", "recall"), false, false},
				{"neither", toolreach.Offered(nil), false, false},
			} {
				out, err := gr.RenderWithReach(t.Context(), tc.reach, ref, occ)
				if err != nil {
					t.Fatalf("%s, %s: %v", ref, tc.name, err)
				}
				records, recall := strings.Contains(out, "sqlite3 -readonly"), slices.Contains(toolvocab.ToolsIn(s.Names, out), "recall")
				if records != tc.records || recall != tc.recall {
					t.Errorf("%s, %s: records named=%t recall named=%t", ref, tc.name, records, recall)
				}
			}
		}
	})

	t.Run("standing_texts_follow_what_a_rule_leaves_readable", func(t *testing.T) {
		t.Parallel()
		// The tool that answers what a relation of the session records answers.
		answers := map[recordrelations.Name]string{
			recordrelations.Workers: "pack_board", recordrelations.Workflows: "workflow_catalog_summaries", recordrelations.Secrets: "secret_list",
		}
		names := func(text string, relation recordrelations.Name) bool {
			return strings.Contains(text, "FROM "+string(relation)+" ") || strings.Contains(text, "FROM "+string(relation)+`"`)
		}
		compared, workers := map[string]bool{}, map[bool]bool{}
		for _, denied := range states {
			if denied.Excluded || !denied.RecordsDenied {
				continue
			}
			workers[denied.ImplementState.WorkersInFlight > 0] = true
			allowed := denied
			allowed.RecordsDenied = false
			with, without := renderStandingForWitness(t, s, allowed, ""), renderStandingForWitness(t, s, denied, "")
			auth := freezeCoord(t, denied)
			for relation, tool := range answers {
				reads := auth.Reach.RecordRelation(string(relation), "", nil)
				if told := auth.Reader.CanQueryTable(string(relation)); told != reads {
					t.Errorf("%s: the prompt takes %s as readable = %t, a call reads it = %t", denied.ID, relation, told, reads)
				}
				if names(without, relation) && !reads {
					t.Errorf("%s: a query of %s is named and refused", denied.ID, relation)
				}
				if !names(with, relation) || reads || !auth.Reader.Held()[tool] {
					continue
				}
				compared[tool] = true
				if !slices.Contains(toolvocab.ToolsIn(s.Names, without), tool) {
					t.Errorf("%s: %s is offered and not named in place of the records", denied.ID, tool)
				}
			}
		}
		if !compared["pack_board"] || !compared["secret_list"] || !workers[true] || !workers[false] {
			t.Errorf("states compared for %v, with and without workers %v", compared, workers)
		}
	})

	t.Run("temporary_storage_follows_session_scratch", func(t *testing.T) {
		t.Parallel()
		temp := func(ts hoststate.TempState) hoststate.CoordinatorState {
			return pickCoordState(t, states, func(c hoststate.CoordinatorState) bool {
				return c.SessionMode == api.SessionModeAgent && c.Posture == api.SessionPostureBuild &&
					c.TurnProfile.SurfaceID == "implement_investigate" && c.RootCount > 0 && c.TempState == ts
			})
		}
		for _, ts := range []hoststate.TempState{hoststate.TempNone, hoststate.TempScratchOnly} {
			st := temp(ts)
			out := renderStandingForWitness(t, s, st, "")
			if got, want := strings.Contains(out, "$scratch"), st.SessionScratchDir != ""; got != want {
				t.Errorf("%s: scratch label delivered=%t, scratch granted=%t", st.ID, got, want)
			}

		}
	})

	t.Run("ask_user_secret_follows_session_mode", func(t *testing.T) {
		t.Parallel()
		agentWf := pickCoordState(t, states, func(c hoststate.CoordinatorState) bool {
			return c.SessionMode == api.SessionModeAgent && c.Posture == api.SessionPostureBuild &&
				c.TurnProfile.SurfaceID == "orchestrate_plan"
		})
		askWf := pickCoordState(t, states, func(c hoststate.CoordinatorState) bool {
			return c.SessionMode == api.SessionModeAsk && c.Posture == api.SessionPostureBuild &&
				c.WorkflowState == hoststate.WorkflowActivePhase && c.RequestedSurfaceID == "observe_plan"
		})
		for _, tc := range []struct {
			st   hoststate.CoordinatorState
			want bool
		}{{agentWf, true}, {askWf, false}} {
			vars, err := prompts.SkillVars(freezeCoord(t, tc.st).Reader)
			if err != nil {
				t.Fatalf("SkillVars(%s): %v", tc.st.ID, err)
			}
			if vars["can_ask_user_secret"] != tc.want {
				t.Errorf("%s: can_ask_user_secret=%v, want %t", tc.st.ID, vars["can_ask_user_secret"], tc.want)
			}
		}
	})

	t.Run("command_operation_recovery_follows_command_reach", func(t *testing.T) {
		t.Parallel()
		dispatchFloor := pickCoordState(t, states, func(c hoststate.CoordinatorState) bool {
			return c.SessionMode == api.SessionModeAgent && c.Posture == api.SessionPostureBuild &&
				c.TurnProfile.SurfaceID == "implement_dispatch" && c.Loading == hoststate.LoadingFloorOnly &&
				c.RootTopology == hoststate.RootsSingleGit
		})
		for _, tc := range []struct {
			st      hoststate.CoordinatorState
			command bool
		}{
			{investigate(api.SessionModeAgent, api.SessionPostureBuild, hoststate.LoadingAllLoaded, hoststate.RootsSingleGit), true},
			{investigate(api.SessionModeAgent, api.SessionPostureSpec, hoststate.LoadingAllLoaded, hoststate.RootsSingleGit), false},
			{dispatchFloor, false},
		} {
			calls := toolvocabtest.ParseCallExamples(s.Names, resolveToolCommandOperationForWitness(t, s, tc.st, "edit"))
			command := slices.ContainsFunc(calls, func(c toolvocabtest.CallExample) bool { return c.Tool == "command" })
			load := slices.ContainsFunc(calls, func(c toolvocabtest.CallExample) bool { return c.Tool == "request_tools" })
			if command != tc.command || (tc.command && load) {
				t.Errorf("%s: TOOL_COMMAND_OPERATION command call=%t request_tools=%t, want command=%t", tc.st.ID, command, load, tc.command)
			}
		}
	})

	t.Run("web_search_follows_toggle", func(t *testing.T) {
		t.Parallel()
		for _, webOn := range []bool{true, false} {
			st := pickCoordState(t, states, func(c hoststate.CoordinatorState) bool {
				return c.SessionMode == api.SessionModeAgent && c.Posture == api.SessionPostureBuild &&
					c.RootTopology == hoststate.RootsNone && c.WebSearch == webOn && c.Loading == hoststate.LoadingAllLoaded
			})
			auth := freezeCoord(t, st)
			hasWeb := slices.Contains(auth.Offered, "web_search")
			if hasWeb != webOn {
				t.Errorf("%s: offered web_search=%t, want %t", st.ID, hasWeb, webOn)
			}
			text := renderStandingForWitness(t, s, st, "")
			if got := strings.Contains(text, "and web research"); got != webOn {
				t.Errorf("%s: 0-root standing prompt web-research clause=%t, want %t", st.ID, got, webOn)
			}
			if viols := promptrender.EvaluateClaimsForTest(s, "flip/web-search ("+st.ID+")", text, auth, st.SessionMode, st.Posture, toolvocabtest.SubjectSelfNow(), false); len(viols) > 0 {
				t.Errorf("%s: claim violations: %v", st.ID, viols[0])
			}
		}
	})

	t.Run("approval_posture_follows_light_balanced_strict", func(t *testing.T) {
		t.Parallel()
		if prompts.PostureChangedKickNeeded(gate.PostureLight, gate.PostureBalanced) {
			t.Error("PostureChangedKickNeeded(light, balanced) = true, want false")
		}
		if !prompts.PostureChangedKickNeeded(gate.PostureBalanced, gate.PostureStrict) {
			t.Error("PostureChangedKickNeeded(balanced, strict) = false, want true")
		}
		engine := s.Engine()
		for _, ap := range []gate.Posture{gate.PostureLight, gate.PostureBalanced, gate.PostureStrict} {
			st := pickCoordState(t, states, func(c hoststate.CoordinatorState) bool {
				return c.SessionMode == api.SessionModeAgent && c.Posture == api.SessionPostureBuild &&
					c.TurnProfile.SurfaceID == "implement_investigate" && c.RootTopology == hoststate.RootsSingleGit &&
					c.ApprovalPosture == ap
			})
			auth := freezeCoord(t, st)
			text := renderStandingForWitness(t, s, st, "")
			if viols := promptrender.EvaluateClaimsForTest(s, "flip/approval-standing ("+st.ID+")", text, auth, st.SessionMode, st.Posture, toolvocabtest.SubjectSelfNow(), false); len(viols) > 0 {
				t.Errorf("%s: standing claim violations: %v", st.ID, viols[0])
			}
			kick, err := engine.RenderKick(t.Context(), auth.Reader, "coordinator-posture-changed", map[string]any{})
			if err != nil {
				t.Fatalf("RenderKick(%s): %v", st.ID, err)
			}
			if viols := promptrender.EvaluateClaimsForTest(s, "flip/approval-kick ("+st.ID+")", kick, auth, st.SessionMode, st.Posture, toolvocabtest.SubjectSelfNow(), false); len(viols) > 0 {
				t.Errorf("%s: posture-changed kick claim violations: %v", st.ID, viols[0])
			}
		}
	})

	t.Run("command_external_hidden_follows_toggle", func(t *testing.T) {
		t.Parallel()
		engine := s.Engine()
		for _, hidden := range []bool{false, true} {
			st := pickCoordState(t, states, func(c hoststate.CoordinatorState) bool {
				return c.SessionMode == api.SessionModeAgent && c.Posture == api.SessionPostureBuild &&
					c.TurnProfile.SurfaceID == "implement_investigate" && c.RootTopology == hoststate.RootsSingleGit &&
					c.CommandExternalHidden == hidden
			})
			auth := freezeCoord(t, st)
			text := renderStandingForWitness(t, s, st, "")
			if viols := promptrender.EvaluateClaimsForTest(s, "flip/cmd-ext ("+st.ID+")", text, auth, st.SessionMode, st.Posture, toolvocabtest.SubjectSelfNow(), false); len(viols) > 0 {
				t.Errorf("%s: standing claim violations: %v", st.ID, viols[0])
			}
			kick, err := engine.RenderKick(t.Context(), auth.Reader, "coordinator-posture-changed", map[string]any{"command_external_changed": true})
			if err != nil {
				t.Fatalf("RenderKick(%s): %v", st.ID, err)
			}
			if viols := promptrender.EvaluateClaimsForTest(s, "flip/cmd-ext-kick ("+st.ID+")", kick, auth, st.SessionMode, st.Posture, toolvocabtest.SubjectSelfNow(), false); len(viols) > 0 {
				t.Errorf("%s: posture-changed kick claim violations: %v", st.ID, viols[0])
			}
		}
	})

	t.Run("mcp_state_follows_none_readonly_mutating", func(t *testing.T) {
		t.Parallel()
		domains, err := hoststate.DefaultSeedDomains()
		if err != nil {
			t.Fatalf("DefaultSeedDomains: %v", err)
		}
		for _, tc := range []struct {
			mcp     hoststate.MCPState
			wantMCP bool
		}{
			{hoststate.MCPNone, false},
			{hoststate.MCPReadOnlyHint, true},
			{hoststate.MCPMutating, true},
		} {
			st, err := hoststate.ResolveCoordinatorSeed(domains, hoststate.CoordinatorSeed{
				OverlayIndex:    overlayIndexByID(t, domains, "stock"),
				SessionMode:     api.SessionModeAgent,
				Posture:         api.SessionPostureBuild,
				WorkflowState:   hoststate.WorkflowActivePhase,
				SurfaceID:       "implement_investigate",
				RootTopology:    hoststate.RootsSingleGit,
				Loading:         hoststate.LoadingAllLoaded,
				WebSearch:       true,
				ApprovalPosture: gate.PostureBalanced,
				TempState:       hoststate.TempNone,
				MCPState:        tc.mcp,
			})
			if err != nil || st.Excluded {
				t.Fatalf("ResolveCoordinatorSeed(mcp=%s): st=%+v err=%v", tc.mcp, st, err)
			}
			auth := freezeCoord(t, st)
			hasMCP := slices.ContainsFunc(auth.Offered, func(name string) bool { return strings.HasPrefix(name, "mcp_") })
			if hasMCP != tc.wantMCP {
				t.Errorf("%s: offered mcp tool=%t, want %t", st.ID, hasMCP, tc.wantMCP)
			}
			text := renderStandingForWitness(t, s, st, "")
			if viols := promptrender.EvaluateClaimsForTest(s, "flip/mcp ("+st.ID+")", text, auth, st.SessionMode, st.Posture, toolvocabtest.SubjectSelfNow(), false); len(viols) > 0 {
				t.Errorf("%s: claim violations: %v", st.ID, viols[0])
			}
		}
	})

	t.Run("worker_branch_view_and_temp_state_flips", func(t *testing.T) {
		t.Parallel()
		domains, err := hoststate.DefaultSeedDomains()
		if err != nil {
			t.Fatalf("DefaultSeedDomains: %v", err)
		}
		stockIdx := overlayIndexByID(t, domains, "stock")
		engine := s.Engine()
		for _, ts := range []hoststate.TempState{hoststate.TempNone, hoststate.TempScratchOnly} {
			ws, err := hoststate.ResolveWorkerSeed(t.Context(), domains, hoststate.WorkerSeed{
				OverlayIndex:      stockIdx,
				AgentID:           "implementer",
				Posture:           api.SessionPostureBuild,
				BranchView:        hoststate.BranchIsolatedWorker,
				RootCount:         1,
				Loading:           hoststate.WorkerLoadingAllLoaded,
				ParentSessionMode: api.SessionModeAgent,
				WebSearch:         true,
				ApprovalPosture:   gate.PostureBalanced,
				TempState:         ts,
			})
			if err != nil || ws.Excluded {
				t.Fatalf("ResolveWorkerSeed(implementer, temp=%s): ws=%+v err=%v", ts, ws, err)
			}
			auth, err := hoststate.FreezeWorkerAuthority(t.Context(), ws)
			if err != nil {
				t.Fatalf("FreezeWorkerAuthority(%s): %v", ws.ID, err)
			}
			text, err := prompts.RenderPersona(t.Context(), engine, ws.AgentID, auth.Reader, spawn.PolicyTemplateVars())
			if err != nil {
				t.Fatalf("RenderPersona(%s): %v", ws.ID, err)
			}
			if got, want := strings.Contains(text, "$scratch"), ws.SessionScratchDir != ""; got != want {
				t.Errorf("%s: worker persona $scratch=%t, want %t", ws.ID, got, want)
			}
			if viols := promptrender.EvaluateClaimsForTest(s, "flip/worker-temp ("+ws.ID+")", text, auth, ws.ParentSessionMode, ws.Posture, toolvocabtest.SubjectSelfNow(), true); len(viols) > 0 {
				t.Errorf("%s: worker claim violations: %v", ws.ID, viols[0])
			}
		}
		for _, bv := range []hoststate.WorkerBranchView{hoststate.BranchMainGit, hoststate.BranchIsolatedWorker} {
			ws, err := hoststate.ResolveWorkerSeed(t.Context(), domains, hoststate.WorkerSeed{
				OverlayIndex:      stockIdx,
				AgentID:           "implementer",
				Posture:           api.SessionPostureBuild,
				BranchView:        bv,
				RootCount:         1,
				Loading:           hoststate.WorkerLoadingAllLoaded,
				ParentSessionMode: api.SessionModeAgent,
				WebSearch:         true,
				ApprovalPosture:   gate.PostureBalanced,
				TempState:         hoststate.TempNone,
			})
			if err != nil || ws.Excluded {
				t.Fatalf("ResolveWorkerSeed(implementer, branch=%s): ws=%+v err=%v", bv, ws, err)
			}
			auth, err := hoststate.FreezeWorkerAuthority(t.Context(), ws)
			if err != nil {
				t.Fatalf("FreezeWorkerAuthority(%s): %v", ws.ID, err)
			}
			text, err := prompts.RenderPersona(t.Context(), engine, ws.AgentID, auth.Reader, spawn.PolicyTemplateVars())
			if err != nil {
				t.Fatalf("RenderPersona(%s): %v", ws.ID, err)
			}
			if viols := promptrender.EvaluateClaimsForTest(s, "flip/worker-branch ("+ws.ID+")", text, auth, ws.ParentSessionMode, ws.Posture, toolvocabtest.SubjectSelfNow(), true); len(viols) > 0 {
				t.Errorf("%s: worker claim violations: %v", ws.ID, viols[0])
			}
		}
	})

	t.Run("roots_changed_kick_multi_turn_transition", func(t *testing.T) {
		t.Parallel()
		st := investigate(api.SessionModeAgent, api.SessionPostureBuild, hoststate.LoadingAllLoaded, hoststate.RootsSingleGit)
		auth := freezeCoord(t, st)
		engine := s.Engine()

		restrictedPath := firstRestrictedTestPath(t)

		primary := projectroot.RootRef{ID: "r1", Label: "primary", Variable: "primary", Path: "/abs/primary", IsPrimary: true}
		spaced := projectroot.RootRef{ID: "r2", Label: "client app", Variable: "client_app", Path: "/abs/client-app"}
		renamed := projectroot.RootRef{ID: "r2", Label: "web client", Variable: "web_client", Path: "/abs/client-app"}
		restricted := projectroot.RootRef{ID: "r3", Label: "keys", Variable: "keys", Path: restrictedPath}
		movedPrimary := primary
		movedPrimary.Path = "/abs/relocated-primary"

		// Path-only move under unchanged ID and label must not be model-visible.
		moveChange := projectroot.DiffRoots([]projectroot.RootRef{primary}, []projectroot.RootRef{movedPrimary})
		if moveChange.Empty() || moveChange.ModelVisible() {
			t.Fatalf("path-only move: empty=%t modelVisible=%t, want false false", moveChange.Empty(), moveChange.ModelVisible())
		}
		moveData := prompts.RootsChangedKickData(moveChange, []projectroot.RootRef{movedPrimary}, primary.ID)
		if rows, _ := moveData["changes"].([]map[string]any); len(rows) != 0 {
			t.Fatalf("path-only move emitted change rows: %v", rows)
		}

		// Overflow > MaxCollectionItems roots.
		manyRoots := make([]projectroot.RootRef, pongoplain.MaxCollectionItems+3)
		for i := range manyRoots {
			manyRoots[i] = projectroot.RootRef{
				ID:        fmt.Sprintf("ov-%d", i),
				Label:     fmt.Sprintf("folder %d", i),
				Variable:  fmt.Sprintf("folder_%d", i),
				Path:      fmt.Sprintf("/abs/folder-%d", i),
				IsPrimary: i == 0,
			}
		}

		transitions := []struct {
			name          string
			before, after []projectroot.RootRef
			activeID      string
			wantSubstrs   []string
			forbidSubstrs []string
		}{
			{
				name:          "add_spaced_and_restricted_root",
				before:        []projectroot.RootRef{primary},
				after:         []projectroot.RootRef{primary, spaced, restricted},
				activeID:      primary.ID,
				wantSubstrs:   []string{"added $client_app (client app)", "added $keys", "• $client_app — client app", "• $keys (exact item access requires approval)"},
				forbidSubstrs: []string{"/abs/client-app", restrictedPath},
			},
			{
				name:          "rename_spaced_root",
				before:        []projectroot.RootRef{primary, spaced},
				after:         []projectroot.RootRef{primary, renamed},
				activeID:      primary.ID,
				wantSubstrs:   []string{"renamed $client_app (client app) → $web_client (web client)", "$client_app no longer resolves"},
				forbidSubstrs: []string{"/abs/client-app"},
			},
			{
				name:          "remove_secondary_root",
				before:        []projectroot.RootRef{primary, spaced},
				after:         []projectroot.RootRef{primary},
				activeID:      primary.ID,
				wantSubstrs:   []string{"removed $client_app (client app)", "$client_app no longer resolves"},
				forbidSubstrs: []string{"/abs/client-app"},
			},
			{
				name:        "remove_last_root_to_zero",
				before:      []projectroot.RootRef{primary},
				after:       nil,
				activeID:    "",
				wantSubstrs: []string{"removed $primary", "No folder is attached now."},
			},
			{
				name:        "overflow_exceeds_max_collection_items",
				before:      []projectroot.RootRef{primary},
				after:       manyRoots,
				activeID:    manyRoots[0].ID,
				wantSubstrs: []string{"3 more folders omitted"},
			},
		}
		for _, tc := range transitions {
			change := projectroot.DiffRoots(tc.before, tc.after)
			if !change.ModelVisible() {
				t.Fatalf("%s: expected model-visible root change", tc.name)
			}
			data := prompts.RootsChangedKickData(change, tc.after, tc.activeID)
			out, err := engine.RenderKick(t.Context(), auth.Reader, "coordinator-roots-changed", data)
			if err != nil {
				t.Fatalf("%s: RenderKick: %v", tc.name, err)
			}
			for _, want := range tc.wantSubstrs {
				if !strings.Contains(out, want) {
					t.Errorf("%s: missing %q in:\n%s", tc.name, want, out)
				}
			}
			for _, forbid := range tc.forbidSubstrs {
				if strings.Contains(out, forbid) {
					t.Errorf("%s: leaked host path %q in:\n%s", tc.name, forbid, out)
				}
			}
			if viols := promptrender.EvaluateClaimsForTest(s, "flip/roots-changed/"+tc.name, out, auth, st.SessionMode, st.Posture, toolvocabtest.SubjectSelfNow(), false); len(viols) > 0 {
				t.Errorf("%s: claim violations: %v", tc.name, viols[0])
			}
		}
	})
}

func freezeCoord(t *testing.T, st hoststate.CoordinatorState) hoststate.TurnAuthority {
	t.Helper()
	auth, err := hoststate.FreezeTurnAuthority(t.Context(), st)
	if err != nil {
		t.Fatalf("FreezeTurnAuthority(%s): %v", st.ID, err)
	}
	return auth
}

func renderStandingForWitness(t *testing.T, s *promptrender.Stock, st hoststate.CoordinatorState, verifyCmd string) string {
	t.Helper()
	text, err := promptrender.RenderCoordinatorStandingForTest(t.Context(), s, st, verifyCmd)
	if err != nil {
		t.Fatalf("RenderCoordinatorStandingForTest(%s): %v", st.ID, err)
	}
	return text
}

func resolveToolCommandOperationForWitness(t *testing.T, s *promptrender.Stock, st hoststate.CoordinatorState, need string) string {
	t.Helper()
	out, err := promptrender.EvaluateOARRuleCopyForTest(t.Context(), s, st, "TOOL_COMMAND_OPERATION", need)
	if err != nil {
		t.Fatalf("EvaluateOARRuleCopyForTest(%s, %q): %v", st.ID, need, err)
	}
	return out
}
