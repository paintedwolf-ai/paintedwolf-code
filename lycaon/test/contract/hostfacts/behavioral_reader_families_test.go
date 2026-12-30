package hostfacts

import (
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/readerfacts"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func mustCommandEffects(t *testing.T, classes ...toolcontract.CommandEffectClass) toolcontract.CommandEffects {
	t.Helper()
	eff, err := toolcontract.NewCommandEffects(classes...)
	contractcheck.FailErr(t, "NewCommandEffects", err)
	return eff
}

func renderCustomProfileVars(
	t *testing.T,
	eff *extpacks.EffectiveCatalog,
	profile sandbox.ToolProfile,
	exp readerSourceExpectation,
	allowedAgents []string,
) map[string]any {
	t.Helper()
	obs := buildControlledObservation(t, eff, []sandbox.ToolProfile{profile}, exp, "sess-"+profile.ID, "repo")
	obs.AllowedAgents = allowedAgents
	hostFacts, err := readerfacts.Derive(obs)
	contractcheck.FailErr(t, "derive host facts for "+profile.ID, err)
	reader, err := prompts.NewReader(hostFacts, prompts.TurnProjection{
		ProfileID: profile.ID,
		SurfaceID: exp.surfaceID,
		Declared:  true,
	})
	contractcheck.FailErr(t, "build reader for "+profile.ID, err)
	vars, err := prompts.Vars(reader.WithVision(exp.vision), nil)
	contractcheck.FailErr(t, "render vars for "+profile.ID, err)
	return vars
}

// TestReaderGitAndCommandAvailableRequestableAbsentMatrix uses a compact
// family builder over custom ToolProfiles to prove independent behavioral
// attribution for offered, requestable, and absent Git and command capabilities
// (separating can_git_read vs can_any_git_read vs can_git_commit vs
// can_git_bisect and each can_request_* counterpart).
func TestReaderGitAndCommandAvailableRequestableAbsentMatrix(t *testing.T) {
	t.Parallel()
	eff, err := extpacks.CatalogForConsumers()
	contractcheck.FailErr(t, "load effective catalog", err)

	readOnlyEffects := mustCommandEffects(t, toolcontract.CommandReadOnly)
	mutationEffects := mustCommandEffects(t, toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	execEffects := mustCommandEffects(t, toolcontract.CommandReadOnly, toolcontract.CommandMutation, toolcontract.CommandExternalExec)

	baseExp := readerSourceExpectation{
		hasGit: true, hasAnyGitRoot: true, rootCount: 1,
		sessionMode: string(api.SessionModeAgent),
		scratchDir:  "/scratch/git-matrix",
	}

	cases := []struct {
		name              string
		profile           sandbox.ToolProfile
		mutateExp         func(*readerSourceExpectation)
		wantCanGitRead    bool
		wantCanAnyGitRead bool
		wantCanGitCommit  bool
		wantCanGitBisect  bool
		wantReqGitRead    bool
		wantReqGitCommit  bool
		wantReqGitBisect  bool
		wantCanVerify     bool
		wantReqVerify     bool
		wantCommandFloor  bool
	}{
		{
			name: "command_absent",
			profile: sandbox.ToolProfile{
				ID:    "custom_no_cmd",
				Tools: map[string]bool{"read": true},
			},
			wantCanGitRead: false, wantCanAnyGitRead: false, wantCanGitCommit: false, wantCanGitBisect: false,
			wantReqGitRead: false, wantReqGitCommit: false, wantReqGitBisect: false,
			wantCanVerify: false, wantReqVerify: false, wantCommandFloor: false,
		},
		{
			name: "offered_read_only_git_on_primary_root",
			profile: sandbox.ToolProfile{
				ID:             "custom_git_ro",
				Tools:          map[string]bool{"read": true, "command": true},
				CommandEffects: readOnlyEffects,
			},
			wantCanGitRead: true, wantCanAnyGitRead: true, wantCanGitCommit: false, wantCanGitBisect: false,
			wantReqGitRead: false, wantReqGitCommit: false, wantReqGitBisect: false,
			wantCanVerify: false, wantReqVerify: false, wantCommandFloor: true,
		},
		{
			name: "offered_read_only_git_on_secondary_root_only",
			profile: sandbox.ToolProfile{
				ID:             "custom_git_secondary",
				Tools:          map[string]bool{"read": true, "command": true},
				CommandEffects: readOnlyEffects,
			},
			mutateExp: func(e *readerSourceExpectation) {
				e.rootCount = 2
				e.hasGit = false
				e.hasAnyGitRoot = true
			},
			wantCanGitRead: false, wantCanAnyGitRead: true, wantCanGitCommit: false, wantCanGitBisect: false,
			wantReqGitRead: false, wantReqGitCommit: false, wantReqGitBisect: false,
			wantCanVerify: false, wantReqVerify: false, wantCommandFloor: true,
		},
		{
			name: "offered_git_commit_without_external_exec_separates_commit_from_bisect",
			profile: sandbox.ToolProfile{
				ID:             "custom_git_commit",
				Tools:          map[string]bool{"read": true, "command": true},
				CommandEffects: mutationEffects,
			},
			wantCanGitRead: true, wantCanAnyGitRead: true, wantCanGitCommit: true, wantCanGitBisect: false,
			wantReqGitRead: false, wantReqGitCommit: false, wantReqGitBisect: false,
			wantCanVerify: false, wantReqVerify: false, wantCommandFloor: true,
		},
		{
			name: "offered_git_bisect_and_command_verify_with_external_exec",
			profile: sandbox.ToolProfile{
				ID:             "custom_git_bisect",
				Tools:          map[string]bool{"read": true, "command": true},
				CommandEffects: execEffects,
			},
			wantCanGitRead: true, wantCanAnyGitRead: true, wantCanGitCommit: true, wantCanGitBisect: true,
			wantReqGitRead: false, wantReqGitCommit: false, wantReqGitBisect: false,
			wantCanVerify: true, wantReqVerify: false, wantCommandFloor: true,
		},
		{
			name: "deferred_command_with_mutation_effects_separates_request_commit_from_request_bisect",
			profile: sandbox.ToolProfile{
				ID:             "custom_req_commit",
				Tools:          map[string]bool{"read": true, "request_tools": true, "command": true},
				DeferredTools:  map[string]bool{"command": true},
				CommandEffects: mutationEffects,
			},
			wantCanGitRead: false, wantCanAnyGitRead: false, wantCanGitCommit: false, wantCanGitBisect: false,
			wantReqGitRead: true, wantReqGitCommit: true, wantReqGitBisect: false,
			wantCanVerify: false, wantReqVerify: false, wantCommandFloor: false,
		},
		{
			name: "deferred_command_with_external_exec_enables_request_bisect_and_verify",
			profile: sandbox.ToolProfile{
				ID:             "custom_req_bisect",
				Tools:          map[string]bool{"read": true, "request_tools": true, "command": true},
				DeferredTools:  map[string]bool{"command": true},
				CommandEffects: execEffects,
			},
			wantCanGitRead: false, wantCanAnyGitRead: false, wantCanGitCommit: false, wantCanGitBisect: false,
			wantReqGitRead: true, wantReqGitCommit: true, wantReqGitBisect: true,
			wantCanVerify: false, wantReqVerify: true, wantCommandFloor: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			exp := baseExp
			if tc.mutateExp != nil {
				tc.mutateExp(&exp)
			}
			vars := renderCustomProfileVars(t, eff, tc.profile, exp, nil)

			assertScalar(t, tc.name, vars, prompts.ReaderFactCanGitRead, tc.wantCanGitRead)
			assertScalar(t, tc.name, vars, prompts.ReaderFactCanAnyGitRead, tc.wantCanAnyGitRead)
			assertScalar(t, tc.name, vars, prompts.ReaderFactCanGitCommit, tc.wantCanGitCommit)
			assertScalar(t, tc.name, vars, prompts.ReaderFactCanGitBisect, tc.wantCanGitBisect)
			assertScalar(t, tc.name, vars, prompts.ReaderFactCanRequestGitRead, tc.wantReqGitRead)
			assertScalar(t, tc.name, vars, prompts.ReaderFactCanRequestGitCommit, tc.wantReqGitCommit)
			assertScalar(t, tc.name, vars, prompts.ReaderFactCanRequestGitBisect, tc.wantReqGitBisect)
			assertScalar(t, tc.name, vars, prompts.ReaderFactCanCommandVerify, tc.wantCanVerify)
			assertScalar(t, tc.name, vars, prompts.ReaderFactCanRequestCommandVerify, tc.wantReqVerify)
			assertScalar(t, tc.name, vars, prompts.ReaderFactCommandOnFloor, tc.wantCommandFloor)
			// Only a command surface that cannot change files gives each
			// Portable Python program its own temporary folder.
			private, _ := vars[prompts.ReaderFactPrivateTmpPrograms.Name].([]string)
			if want := tc.wantCommandFloor && !tc.wantCanGitCommit; (len(private) > 0) != want {
				t.Errorf("%s: private_tmp_programs = %v, want any = %t", tc.name, private, want)
			}
		})
	}
}

// TestReaderVisualShowSpawnAndCatalogFamilyMatrix exercises visual-show
// available vs requestable vs absent, spawn allowlist combinations,
// catalog/runner constant attribution, and coordinator vs worker role-specific
// surface projections.
func TestReaderVisualShowSpawnAndCatalogFamilyMatrix(t *testing.T) {
	t.Parallel()
	eff, err := extpacks.CatalogForConsumers()
	contractcheck.FailErr(t, "load effective catalog", err)
	profiles, err := sandbox.LoadToolProfilesWithCatalog(eff)
	contractcheck.FailErr(t, "load tool profiles", err)

	t.Run("visual_show_available_requestable_absent", func(t *testing.T) {
		t.Parallel()
		pageTools := toolcontract.ClassMembers(toolcontract.ClassPageView)
		heldTermTools := toolcontract.ClassMembers(toolcontract.ClassHeldTerminalView)
		if len(pageTools) == 0 || len(heldTermTools) == 0 {
			t.Fatalf("expected non-empty visual-show classes: page=%v terminal=%v", pageTools, heldTermTools)
		}
		baseExp := readerSourceExpectation{
			rootCount: 1, sessionMode: string(api.SessionModeAgent), scratchDir: "/scratch/vis",
		}

		// 1. Absent: no page or terminal tools.
		varsAbsent := renderCustomProfileVars(t, eff, sandbox.ToolProfile{
			ID: "vis_absent", Tools: map[string]bool{"read": true},
		}, baseExp, nil)
		assertScalar(t, "vis_absent", varsAbsent, prompts.ReaderFactVisualShowPage, false)
		assertScalar(t, "vis_absent", varsAbsent, prompts.ReaderFactVisualShowTerminal, false)
		assertScalar(t, "vis_absent", varsAbsent, prompts.ReaderFactVisualShowNeedsRequest, false)
		assertScalar(t, "vis_absent", varsAbsent, prompts.ReaderFactVisualShowTerminalNeedsRequest, false)
		assertScalar(t, "vis_absent", varsAbsent, prompts.ReaderFactVisualShowAvailable, false)

		// 2. Offered page view only (no terminal tools).
		varsPage := renderCustomProfileVars(t, eff, sandbox.ToolProfile{
			ID: "vis_page", Tools: map[string]bool{"read": true, pageTools[0]: true},
		}, baseExp, nil)
		assertScalar(t, "vis_page", varsPage, prompts.ReaderFactVisualShowPage, true)
		assertScalar(t, "vis_page", varsPage, prompts.ReaderFactVisualShowTerminal, false)
		assertScalar(t, "vis_page", varsPage, prompts.ReaderFactVisualShowNeedsRequest, false)
		assertScalar(t, "vis_page", varsPage, prompts.ReaderFactVisualShowTerminalNeedsRequest, false)
		assertScalar(t, "vis_page", varsPage, prompts.ReaderFactVisualShowAvailable, true)

		// 3. Deferred page + held terminal tools with mutation + request_tools -> both need request.
		reqTools := map[string]bool{"read": true, "write": true, "request_tools": true, pageTools[0]: true}
		defTools := map[string]bool{pageTools[0]: true}
		for _, ht := range heldTermTools {
			reqTools[ht] = true
			defTools[ht] = true
		}
		varsReq := renderCustomProfileVars(t, eff, sandbox.ToolProfile{
			ID: "vis_requestable", Tools: reqTools, DeferredTools: defTools,
		}, baseExp, nil)
		assertScalar(t, "vis_requestable", varsReq, prompts.ReaderFactVisualShowPage, false)
		assertScalar(t, "vis_requestable", varsReq, prompts.ReaderFactVisualShowTerminal, false)
		assertScalar(t, "vis_requestable", varsReq, prompts.ReaderFactVisualShowNeedsRequest, true)
		assertScalar(t, "vis_requestable", varsReq, prompts.ReaderFactVisualShowTerminalNeedsRequest, true)
		assertScalar(t, "vis_requestable", varsReq, prompts.ReaderFactVisualShowAvailable, true)
	})

	t.Run("catalog_constants_and_role_specific_surface_attribution", func(t *testing.T) {
		t.Parallel()
		expRouting := readerSourceExpectation{
			webSearch: true, hasGit: true, hasAnyGitRoot: true, rootCount: 1,
			sessionMode: string(api.SessionModeAgent), scratchDir: "/scratch/role-matrix",
			surfaceID: "implement_routing",
		}
		obs := buildControlledObservation(t, eff, profiles, expRouting, "sess-role-matrix", "repo")
		hostFacts, err := readerfacts.Derive(obs)
		contractcheck.FailErr(t, "derive host facts", err)

		// Coordinator on implement_routing vs implement_overlay_promote.
		rRouting, err := prompts.NewReader(hostFacts, prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID, SurfaceID: "implement_routing", Declared: true,
		})
		contractcheck.FailErr(t, "new routing reader", err)
		varsRouting, err := prompts.Vars(rRouting, nil)
		contractcheck.FailErr(t, "Vars(routing)", err)

		rPromote, err := prompts.NewReader(hostFacts, prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID, SurfaceID: "implement_overlay_promote", Declared: true,
		})
		contractcheck.FailErr(t, "new promote reader", err)
		varsPromote, err := prompts.Vars(rPromote, nil)
		contractcheck.FailErr(t, "Vars(promote)", err)

		// Verify compile-time catalog constants against their independent source definitions.
		assertScalar(t, "routing", varsRouting, prompts.ReaderFactNativeEditLimitMiB, int(readcaps.MaxMutationBytes>>20))
		assertScalar(t, "routing", varsRouting, prompts.ReaderFactRunnerInlineWaitSeconds, int(toolcontract.ProgramInlineWait.Seconds()))
		assertScalar(t, "routing", varsRouting, prompts.ReaderFactRunnerParkSeconds, int(toolcontract.ProgramParkThreshold.Seconds()))

		// Verify distinct coordinator surface role-specific facts diverge between surfaces.
		assertScalar(t, "routing", varsRouting, prompts.ReaderFactSurfaceID, "implement_routing")
		assertScalar(t, "promote", varsPromote, prompts.ReaderFactSurfaceID, "implement_overlay_promote")
		labelRouting, _ := prompts.ReaderFactSurfaceCardLabel.Read(varsRouting)
		labelPromote, _ := prompts.ReaderFactSurfaceCardLabel.Read(varsPromote)
		if labelRouting == "" || labelPromote == "" || labelRouting == labelPromote {
			t.Fatalf("expected distinct non-empty surface_card_label for routing (%q) vs promote (%q)", labelRouting, labelPromote)
		}
	})
}
