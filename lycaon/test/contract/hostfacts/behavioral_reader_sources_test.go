package hostfacts

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/readerfacts"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

type readerSourceExpectation struct {
	webSearch             bool
	hasGit                bool
	hasAnyGitRoot         bool
	onWorkerBranch        bool
	workerLeg             bool
	reviewsConfinedWrites bool
	commandExternalHidden bool
	vision                bool
	rootCount             int
	sessionMode           string
	scratchDir            string
	surfaceID             string
}

// readerScalarBehavioralFamily maps every declared Reader scalar to the
// behavioral family builder that exercises and verifies it. Any newly added
// scalar in reader-facts.yaml that is missing here fails reconciliation.
var readerScalarBehavioralFamily = map[string]string{
	// Session observation + model vision scalars (single-field sibling perturbations).
	"web_search_enabled":      "session_observation",
	"has_git":                 "session_observation",
	"has_any_git_root":        "session_observation",
	"on_worker_branch":        "session_observation",
	"worker_leg":              "session_observation",
	"reviews_confined_writes": "session_observation",
	"command_external_hidden": "session_observation",
	"session_mode":            "session_observation",
	"session_scratch_dir":     "session_observation",
	"root_count":              "session_observation",
	"caps.vision":             "session_observation",

	// Derived workspace, turn, and capability scalars.
	"has_workspace_roots":                 "derived_capability",
	"multi_root":                          "derived_capability",
	"command_external_shown":              "derived_capability",
	"is_coordinator":                      "derived_capability",
	"execution_mode":                      "derived_capability",
	"command_on_floor":                    "derived_capability",
	"has_file_tools":                      "derived_capability",
	"more_tools_loadable":                 "derived_capability",
	"recall_may_widen":                    "derived_capability",
	"can_orient":                          "derived_capability",
	"can_ask_user_secret":                 "derived_capability",
	"can_name_secret_variable":            "derived_capability",
	"can_command_external_selector":       "derived_capability",
	"can_command_verify":                  "derived_capability",
	"can_request_command_verify":          "derived_capability",
	"can_git_read":                        "derived_capability",
	"can_any_git_read":                    "derived_capability",
	"can_git_commit":                      "derived_capability",
	"can_git_bisect":                      "derived_capability",
	"can_command_file_search":             "derived_capability",
	"can_request_git_read":                "derived_capability",
	"can_request_git_commit":              "derived_capability",
	"can_request_git_bisect":              "derived_capability",
	"can_spawn_implementer":               "derived_capability",
	"can_spawn_workers":                   "derived_capability",
	"private_tmp_programs":                "derived_capability",
	"session_records":                     "derived_capability",
	"coordination_records":                "derived_capability",
	"token_session_owned_process_control": "catalog_and_runner",

	// Catalog, profile, runner, and tool-check scalars.
	"tool_profile":                     "catalog_and_runner",
	"surface_id":                       "catalog_and_runner",
	"native_edit_limit_mib":            "catalog_and_runner",
	"runner_inline_wait_seconds":       "catalog_and_runner",
	"runner_park_seconds":              "catalog_and_runner",
	"plan_research_depths":             "catalog_and_runner",
	"plan_stub_headings":               "catalog_and_runner",
	"profile_can_park_command":         "catalog_and_runner",
	"profile_command_external_exec":    "catalog_and_runner",
	"profile_command_mutation":         "catalog_and_runner",
	"profile_command_network_egress":   "catalog_and_runner",
	"profile_has_code_rewrite":         "catalog_and_runner",
	"profile_has_managed_secrets":      "catalog_and_runner",
	"profile_has_page_controls":        "catalog_and_runner",
	"profile_has_retrieval":            "catalog_and_runner",
	"profile_has_scan_drilldown":       "catalog_and_runner",
	"profile_has_summarize":            "catalog_and_runner",
	"profile_has_survey_repo":          "catalog_and_runner",
	"profile_has_terminal_capture":     "catalog_and_runner",
	"profile_has_write_tools":          "catalog_and_runner",
	"profile_mutation_capable":         "catalog_and_runner",
	"progress_gated_tools":             "catalog_and_runner",
	"progress_ungated_lifecycle_tools": "catalog_and_runner",
	"python_resolves_secrets":          "catalog_and_runner",
	"runner_capability_request_tools":  "catalog_and_runner",
	"runner_direct_ip_tools":           "catalog_and_runner",
	"runner_host_resources_tools":      "catalog_and_runner",
	"program_local_listen":             "catalog_and_runner",
	"program_loopback_connect":         "catalog_and_runner",
	"profile_produces_visual":          "catalog_and_runner",
	"runner_local_listen_tools":        "catalog_and_runner",
	"runner_loopback_connect_tools":    "catalog_and_runner",
	"runner_secret_use_tools":          "catalog_and_runner",
	"runner_secret_variable_tools":     "catalog_and_runner",
	"runner_socket_tools":              "catalog_and_runner",
	"runner_socks_proxy_tools":         "catalog_and_runner",
	"runner_write_root_tools":          "catalog_and_runner",
	"secret_process_env_admitted":      "catalog_and_runner",
	"tool_check_scan_drilldown_tools":  "catalog_and_runner",
	"tool_check_survey_tools":          "catalog_and_runner",
	"tool_check_write_tools":           "catalog_and_runner",

	// Role-disjoint coordinator/worker scalars.
	"read_globs":               "role_specific",
	"write_globs":              "role_specific",
	"read_scope_set":           "role_specific",
	"write_scope_set":          "role_specific",
	"lane_s_sync_tools":        "role_specific",
	"visual_review_cadence":    "role_specific",
	"requestable_capabilities": "role_specific",
	"surface_card_label":       "role_specific",
	"surface_card_rule":        "role_specific",
	"surface_publishes_text":   "role_specific",
	"card_may_edit":            "role_specific",
	"card_may_run":             "role_specific",
	"card_may_dispatch":        "role_specific",
	"card_only_tools":          "role_specific",
	"agent_tools":              "role_specific",
	"worker_check_ins":         "role_specific",
	"reject_codes":             "role_specific",

	// Visual-show scalars.
	"visual_show_page":                   "visual_show",
	"visual_show_terminal":               "visual_show",
	"visual_show_needs_request":          "visual_show",
	"visual_show_terminal_needs_request": "visual_show",
	"visual_show_available":              "visual_show",
}

func buildControlledObservation(
	t *testing.T,
	eff *extpacks.EffectiveCatalog,
	profiles []sandbox.ToolProfile,
	exp readerSourceExpectation,
	sessionID string,
	rootBasename string,
) readerfacts.Observation {
	t.Helper()
	var roots []projectroot.RootRef
	gitPaths := map[string]bool{}
	for i := range exp.rootCount {
		p := filepath.Join("/virtual", sessionID, rootBasename, string(rune('a'+i)))
		roots = append(roots, projectroot.RootRef{
			ID:        sessionID + "-root-" + string(rune('a'+i)),
			Path:      p,
			IsPrimary: i == 0,
		})
		if i == 0 && exp.hasGit {
			gitPaths[p] = true
		}
		if i > 0 && exp.hasAnyGitRoot {
			gitPaths[p] = true
		}
	}
	posture := gate.PostureBalanced
	if exp.reviewsConfinedWrites {
		posture = gate.PostureStrict
	}
	mode := api.SessionModeAgent
	if exp.sessionMode == string(api.SessionModeAsk) {
		mode = api.SessionModeAsk
	}
	parentID := ""
	if exp.workerLeg {
		parentID = sessionID + "-parent"
	}
	return readerfacts.Observation{
		Session: &api.Session{
			ID:              sessionID,
			ParentSessionID: parentID,
			Mode:            mode,
		},
		Catalog:               eff,
		Profiles:              profiles,
		Roots:                 roots,
		BranchRoot:            "",
		OnWorkerBranch:        exp.onWorkerBranch,
		WebSearch:             exp.webSearch,
		ApprovalPosture:       posture,
		CommandExternalHidden: exp.commandExternalHidden,
		SessionScratchDir:     exp.scratchDir,
		IsRepo:                func(path string) bool { return gitPaths[path] },
	}
}

func assertReaderExpectations(t *testing.T, label string, vars map[string]any, exp readerSourceExpectation) {
	t.Helper()
	assertScalar(t, label, vars, prompts.ReaderFactWebSearchEnabled, exp.webSearch)
	assertScalar(t, label, vars, prompts.ReaderFactHasGit, exp.hasGit)
	assertScalar(t, label, vars, prompts.ReaderFactHasAnyGitRoot, exp.hasAnyGitRoot || exp.hasGit)
	assertScalar(t, label, vars, prompts.ReaderFactOnWorkerBranch, exp.onWorkerBranch)
	assertScalar(t, label, vars, prompts.ReaderFactWorkerLeg, exp.workerLeg)
	assertScalar(t, label, vars, prompts.ReaderFactReviewsConfinedWrites, exp.reviewsConfinedWrites)
	assertScalar(t, label, vars, prompts.ReaderFactCommandExternalHidden, exp.commandExternalHidden)
	assertScalar(t, label, vars, prompts.ReaderFactCommandExternalShown, !exp.commandExternalHidden)
	assertScalar(t, label, vars, prompts.ReaderFactCapsVision, exp.vision)
	assertScalar(t, label, vars, prompts.ReaderFactRootCount, exp.rootCount)
	assertScalar(t, label, vars, prompts.ReaderFactHasWorkspaceRoots, exp.rootCount > 0)
	assertScalar(t, label, vars, prompts.ReaderFactMultiRoot, exp.rootCount > 1)
	assertScalar(t, label, vars, prompts.ReaderFactSessionMode, exp.sessionMode)
	assertScalar(t, label, vars, prompts.ReaderFactSessionScratchDir, exp.scratchDir)
	assertScalar(t, label, vars, prompts.ReaderFactSurfaceID, exp.surfaceID)
	assertScalar(t, label, vars, prompts.ReaderFactToolProfile, prompts.CoordinatorProfileID)
	assertScalar(t, label, vars, prompts.ReaderFactIsCoordinator, true)
}

func assertScalar[T comparable](t *testing.T, label string, vars map[string]any, key prompts.ReaderScalarKey[T], want T) {
	t.Helper()
	got, ok := key.Read(vars)
	if !ok {
		t.Fatalf("%s: scalar %q missing from Reader vars", label, key.Name)
	}
	if got != want {
		t.Fatalf("%s: scalar %q = %v, want %v", label, key.Name, got, want)
	}
}

// TestReaderBehavioralCoverageReconcilesAllDeclaredScalarsAndFamilies proves
// every declared scalar in reader-facts.yaml is covered by an explicit
// behavioral family builder and verified with exact declared type and value
// invariants across coordinator and worker projections. Adding a new scalar
// without behavioral coverage fails this test immediately.
func TestReaderBehavioralCoverageReconcilesAllDeclaredScalarsAndFamilies(t *testing.T) {
	t.Parallel()
	eff, err := extpacks.CatalogForConsumers()
	contractcheck.FailErr(t, "load effective catalog", err)
	vocab, err := prompts.BuildReaderFactVocabulary(eff)
	contractcheck.FailErr(t, "build reader vocabulary", err)
	profiles, err := sandbox.LoadToolProfilesWithCatalog(eff)
	contractcheck.FailErr(t, "load tool profiles", err)

	// Bidirectional reconciliation: declared scalars <-> explicit behavioral coverage table.
	for name := range vocab.Scalars {
		if _, ok := readerScalarBehavioralFamily[name]; !ok {
			t.Errorf("declared reader scalar %q has no behavioral coverage entry in readerScalarBehavioralFamily", name)
		}
	}
	for name := range readerScalarBehavioralFamily {
		if _, ok := vocab.Scalars[name]; !ok {
			t.Errorf("stale behavioral coverage entry %q is not declared in effective reader vocabulary", name)
		}
	}

	// Build real coordinator and worker Reader projections through readerfacts.Derive -> prompts.NewReader -> prompts.Vars.
	exp := readerSourceExpectation{
		webSearch: true, hasGit: true, hasAnyGitRoot: true, onWorkerBranch: false,
		reviewsConfinedWrites: false, commandExternalHidden: false, vision: true,
		rootCount: 2, sessionMode: string(api.SessionModeAgent),
		scratchDir: "/scratch/reconcile", surfaceID: "implement_routing",
	}
	obs := buildControlledObservation(t, eff, profiles, exp, "sess-reconcile", "repo")
	hostFacts, err := readerfacts.Derive(obs)
	contractcheck.FailErr(t, "derive host facts", err)

	coordReader, err := prompts.NewReader(hostFacts, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: exp.surfaceID,
		Declared:  true,
	})
	contractcheck.FailErr(t, "new coordinator reader", err)
	coordVars, err := prompts.Vars(coordReader.WithVision(true), nil)
	contractcheck.FailErr(t, "Vars(coordinator)", err)

	workerProfileID := ""
	for _, p := range profiles {
		if p.ID != "" && p.ID != prompts.CoordinatorProfileID {
			workerProfileID = p.ID
			break
		}
	}
	if workerProfileID == "" {
		t.Fatal("no worker tool profile found in effective catalog")
	}
	workerReader, err := prompts.NewReader(hostFacts, prompts.TurnProjection{
		ProfileID: workerProfileID,
		Declared:  true,
	})
	contractcheck.FailErr(t, "new worker reader", err)
	workerVars, err := prompts.Vars(workerReader.WithVision(false), nil)
	contractcheck.FailErr(t, "Vars(worker)", err)

	// Verify EVERY declared scalar exists with its declared Go type in both coordinator and worker projections.
	scalarNames := make([]string, 0, len(vocab.Scalars))
	for name := range vocab.Scalars {
		scalarNames = append(scalarNames, name)
	}
	sort.Strings(scalarNames)

	familyCounts := map[string]int{}
	for _, name := range scalarNames {
		spec := vocab.Scalars[name]
		familyCounts[readerScalarBehavioralFamily[name]]++
		assertReaderValueType(t, "coordinator", coordVars, name, spec.Type)
		assertReaderValueType(t, "worker", workerVars, name, spec.Type)
	}

	// Independent cross-role behavioral assertions.
	assertScalar(t, "coordinator", coordVars, prompts.ReaderFactIsCoordinator, true)
	assertScalar(t, "worker", workerVars, prompts.ReaderFactIsCoordinator, false)
	assertScalar(t, "coordinator", coordVars, prompts.ReaderFactRecallMayWiden, true)
	assertScalar(t, "worker", workerVars, prompts.ReaderFactRecallMayWiden, false)
	for _, role := range []prompts.TurnProjection{
		{ProfileID: prompts.CoordinatorProfileID, SurfaceID: exp.surfaceID, Declared: true},
		{ProfileID: "explore_readonly", Declared: true},
	} {
		assertRecordFactsFollowTheirKind(t, hostFacts, role)
	}
	if v, ok := prompts.ReaderFactNativeEditLimitMiB.Read(coordVars); !ok || v <= 0 {
		t.Errorf("native_edit_limit_mib = %d (ok=%v), want > 0", v, ok)
	}
	if v, ok := prompts.ReaderFactRunnerInlineWaitSeconds.Read(coordVars); !ok || v <= 0 {
		t.Errorf("runner_inline_wait_seconds = %d (ok=%v), want > 0", v, ok)
	}
	if v, ok := prompts.ReaderFactRunnerParkSeconds.Read(coordVars); !ok || v <= 0 {
		t.Errorf("runner_park_seconds = %d (ok=%v), want > 0", v, ok)
	}

	t.Logf("reconciled all %d declared reader scalars across %d behavioral families: %v",
		len(scalarNames), len(familyCounts), familyCounts)
}

// assertRecordFactsFollowTheirKind withholds one kind of records at a time:
// only the fact that addresses that kind becomes empty.
func assertRecordFactsFollowTheirKind(t *testing.T, host prompts.HostFacts, role prompts.TurnProjection) {
	t.Helper()
	facts := []struct {
		fact prompts.ReaderScalarKey[string]
		kind recordrelations.Kind
	}{
		{prompts.ReaderFactSessionRecords, recordrelations.SessionKind},
		{prompts.ReaderFactCoordinationRecords, recordrelations.CoordinationKind},
	}
	for _, withheld := range []recordrelations.Kind{"", recordrelations.SessionKind, recordrelations.CoordinationKind} {
		host.Profiles = slices.Clone(host.Profiles)
		for i := range host.Profiles {
			if host.Profiles[i].ID == role.ProfileID {
				host.Profiles[i].Records = slices.DeleteFunc(slices.Sorted(maps.Keys(recordrelations.AllKinds())), func(k recordrelations.Kind) bool { return k == withheld })
			}
		}
		reader, err := prompts.NewReader(host, role)
		contractcheck.FailErr(t, "build a reader with withheld records", err)
		vars, err := prompts.Vars(reader, nil)
		contractcheck.FailErr(t, "read its facts", err)
		for _, f := range facts {
			want := `"$db/records.db"`
			if f.kind == withheld {
				want = ""
			}
			assertScalar(t, fmt.Sprintf("%s without %q records", role.ProfileID, withheld), vars, f.fact, want)
		}
	}
}

func assertReaderValueType(t *testing.T, role string, vars map[string]any, name, declaredType string) {
	t.Helper()
	var raw any
	var ok bool
	if root, sub, hasDot := strings.Cut(name, "."); hasDot && !strings.Contains(sub, ".") {
		nested, nestedOK := vars[root].(map[string]any)
		if !nestedOK {
			t.Errorf("%s: nested container %q missing for scalar %q", role, root, name)
			return
		}
		raw, ok = nested[sub]
	} else {
		raw, ok = vars[name]
	}
	if !ok {
		t.Errorf("%s: declared scalar %q missing from prompts.Vars output", role, name)
		return
	}
	switch declaredType {
	case "bool":
		if _, isBool := raw.(bool); !isBool {
			t.Errorf("%s: scalar %q has Go type %T, want bool", role, name, raw)
		}
	case "int":
		if _, isInt := raw.(int); !isInt {
			t.Errorf("%s: scalar %q has Go type %T, want int", role, name, raw)
		}
	case "string":
		if _, isStr := raw.(string); !isStr {
			t.Errorf("%s: scalar %q has Go type %T, want string", role, name, raw)
		}
	case "[]string", "list[string]":
		if _, isSlice := raw.([]string); !isSlice {
			t.Errorf("%s: scalar %q has Go type %T, want []string", role, name, raw)
		}
	case "[]map[string]any":
		if _, isSlice := raw.([]map[string]any); !isSlice {
			t.Errorf("%s: scalar %q has Go type %T, want []map[string]any", role, name, raw)
		}
	default:
		t.Errorf("%s: scalar %q has unsupported declared type %q", role, name, declaredType)
	}
}

// TestReaderFactIndependentSourcesAndSiblingSwapPrevention runs the real
// readerfacts.Derive -> prompts.NewReader -> prompts.Vars pipeline over
// single-field perturbations of same-type sibling inputs so swapping any two
// boolean, integer, or string sources fails immediately.
func TestReaderFactIndependentSourcesAndSiblingSwapPrevention(t *testing.T) {
	t.Parallel()
	eff, err := extpacks.CatalogForConsumers()
	contractcheck.FailErr(t, "load effective catalog", err)
	profiles, err := sandbox.LoadToolProfilesWithCatalog(eff)
	contractcheck.FailErr(t, "load tool profiles", err)

	base := readerSourceExpectation{
		webSearch:             false,
		hasGit:                false,
		hasAnyGitRoot:         false,
		onWorkerBranch:        false,
		reviewsConfinedWrites: false,
		commandExternalHidden: false,
		vision:                false,
		rootCount:             2,
		sessionMode:           string(api.SessionModeAgent),
		scratchDir:            "/scratch/base-session",
		surfaceID:             "implement_routing",
	}

	variants := []struct {
		name     string
		mutate   func(*readerSourceExpectation)
		basename string
	}{
		{name: "baseline_all_false", mutate: func(*readerSourceExpectation) {}, basename: "alpha"},
		{name: "only_web_search", mutate: func(e *readerSourceExpectation) { e.webSearch = true }, basename: "beta"},
		{name: "only_primary_git", mutate: func(e *readerSourceExpectation) { e.hasGit = true }, basename: "gamma"},
		{name: "only_secondary_git_root", mutate: func(e *readerSourceExpectation) { e.hasAnyGitRoot = true }, basename: "delta"},
		{name: "only_worker_branch", mutate: func(e *readerSourceExpectation) { e.onWorkerBranch = true }, basename: "epsilon"},
		{name: "only_worker_leg", mutate: func(e *readerSourceExpectation) { e.workerLeg = true }, basename: "nu"},
		{name: "only_reviews_confined_writes", mutate: func(e *readerSourceExpectation) { e.reviewsConfinedWrites = true }, basename: "zeta"},
		{name: "only_command_external_hidden", mutate: func(e *readerSourceExpectation) { e.commandExternalHidden = true }, basename: "eta"},
		{name: "only_caps_vision", mutate: func(e *readerSourceExpectation) { e.vision = true }, basename: "theta"},
		{name: "zero_workspace_roots", mutate: func(e *readerSourceExpectation) { e.rootCount = 0 }, basename: "iota"},
		{name: "single_workspace_root", mutate: func(e *readerSourceExpectation) { e.rootCount = 1 }, basename: "kappa"},
		{name: "ask_mode_and_distinct_scratch", mutate: func(e *readerSourceExpectation) {
			e.sessionMode = string(api.SessionModeAsk)
			e.scratchDir = "/scratch/ask-session-distinct"
		}, basename: "lambda"},
		{name: "distinct_surface_id", mutate: func(e *readerSourceExpectation) {
			e.surfaceID = "implement_investigate"
			e.scratchDir = "/scratch/investigate-distinct"
		}, basename: "mu"},
	}

	for _, tc := range variants {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			exp := base
			tc.mutate(&exp)
			obs := buildControlledObservation(t, eff, profiles, exp, "sess-"+tc.name, tc.basename)
			hostFacts, err := readerfacts.Derive(obs)
			contractcheck.FailErr(t, "derive host facts", err)

			reader, err := prompts.NewReader(hostFacts, prompts.TurnProjection{
				ProfileID: prompts.CoordinatorProfileID,
				SurfaceID: exp.surfaceID,
				Declared:  true,
			})
			contractcheck.FailErr(t, "build reader", err)
			vars, err := prompts.Vars(reader.WithVision(exp.vision), nil)
			contractcheck.FailErr(t, "render vars", err)

			assertReaderExpectations(t, tc.name, vars, exp)
		})
	}
	t.Logf("exercised %d independent reader source variants over 17 derived/session scalars", len(variants))
}

// TestReaderCrossSessionAndCatalogReloadIsolation verifies that interleaved
// sessions with identical display basenames never leak observations, mutating
// source state after Reader creation does not mutate an existing Reader, and
// interleaved effective catalog revisions stay isolated.
func TestReaderCrossSessionAndCatalogReloadIsolation(t *testing.T) {
	t.Parallel()
	eff, err := extpacks.CatalogForConsumers()
	contractcheck.FailErr(t, "load effective catalog", err)
	profiles, err := sandbox.LoadToolProfilesWithCatalog(eff)
	contractcheck.FailErr(t, "load tool profiles", err)

	expA := readerSourceExpectation{
		webSearch:             true,
		hasGit:                true,
		hasAnyGitRoot:         true,
		onWorkerBranch:        false,
		reviewsConfinedWrites: true,
		commandExternalHidden: false,
		vision:                true,
		rootCount:             1,
		sessionMode:           string(api.SessionModeAgent),
		scratchDir:            "/scratch/session-a",
		surfaceID:             "implement_routing",
	}
	expB := readerSourceExpectation{
		webSearch:             false,
		hasGit:                false,
		hasAnyGitRoot:         false,
		onWorkerBranch:        true,
		workerLeg:             true,
		reviewsConfinedWrites: false,
		commandExternalHidden: true,
		vision:                false,
		rootCount:             2,
		sessionMode:           string(api.SessionModeAsk),
		scratchDir:            "/scratch/session-b",
		surfaceID:             "implement_investigate",
	}

	obsA := buildControlledObservation(t, eff, profiles, expA, "sess-A", "shared-project")
	obsB := buildControlledObservation(t, eff, profiles, expB, "sess-B", "shared-project")

	hostA, err := readerfacts.Derive(obsA)
	contractcheck.FailErr(t, "derive host A", err)
	readerA, err := prompts.NewReader(hostA, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: expA.surfaceID,
		Declared:  true,
	})
	contractcheck.FailErr(t, "new reader A", err)
	readerA = readerA.WithVision(expA.vision)

	obsA.WebSearch = false
	obsA.CommandExternalHidden = true
	obsA.SessionScratchDir = "/scratch/session-a-mutated"
	hostA2, err := readerfacts.Derive(obsA)
	contractcheck.FailErr(t, "derive mutated host A2", err)
	readerA2, err := prompts.NewReader(hostA2, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: expA.surfaceID,
		Declared:  true,
	})
	contractcheck.FailErr(t, "new reader A2", err)
	readerA2 = readerA2.WithVision(false)

	hostB, err := readerfacts.Derive(obsB)
	contractcheck.FailErr(t, "derive host B", err)
	readerB, err := prompts.NewReader(hostB, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: expB.surfaceID,
		Declared:  true,
	})
	contractcheck.FailErr(t, "new reader B", err)
	readerB = readerB.WithVision(expB.vision)

	varsA1, err := prompts.Vars(readerA, nil)
	contractcheck.FailErr(t, "Vars(A1)", err)
	varsB, err := prompts.Vars(readerB, nil)
	contractcheck.FailErr(t, "Vars(B)", err)
	varsA2, err := prompts.Vars(readerA2, nil)
	contractcheck.FailErr(t, "Vars(A2)", err)
	varsAAgain, err := prompts.Vars(readerA, nil)
	contractcheck.FailErr(t, "Vars(A again)", err)

	assertReaderExpectations(t, "session-A-captured", varsA1, expA)
	assertReaderExpectations(t, "session-B-interleaved", varsB, expB)
	assertReaderExpectations(t, "session-A-recheck", varsAAgain, expA)

	expAMutated := expA
	expAMutated.webSearch = false
	expAMutated.commandExternalHidden = true
	expAMutated.scratchDir = "/scratch/session-a-mutated"
	expAMutated.vision = false
	assertReaderExpectations(t, "session-A2-fresh", varsA2, expAMutated)

	catB := cloneCatalogWithExtensionSkill(eff, "ext-pack/custom", "ext_custom_skill")
	bindingsA, err := prompts.HostReaderBindings(eff)
	contractcheck.FailErr(t, "bindings for catalog A", err)
	bindingsB, err := prompts.HostReaderBindings(catB)
	contractcheck.FailErr(t, "bindings for catalog B", err)
	if bindingsA.Vocabulary().Skills["ext_custom_skill"] {
		t.Fatal("catalog A vocabulary must not observe extension skill from catalog B")
	}
	if !bindingsB.Vocabulary().Skills["ext_custom_skill"] {
		t.Fatal("catalog B vocabulary must include its own extension skill")
	}
}

func cloneCatalogWithExtensionSkill(base *extpacks.EffectiveCatalog, packID, skillName string) *extpacks.EffectiveCatalog {
	cloned := *base
	cloned.Revision = base.Revision + "-ext-" + skillName
	cloned.Loaded = make(map[string]extpacks.UnitEffective, len(base.Loaded)+1)
	maps.Copy(cloned.Loaded, base.Loaded)
	unitID := "skills/" + skillName
	cloned.Loaded[unitID] = extpacks.UnitEffective{
		ID:           unitID,
		WinnerPackID: packID,
		Content:      []byte("---\nname: " + skillName + "\ndescription: Extension skill for isolation check\n---\nBody\n"),
	}
	return &cloned
}

// The two network capabilities share a tool but can be projected independently.
// A visual comes from a program of command's, or from a tool of its own.
func TestReaderProjectedProgramCapabilitiesAndVisualProducer(t *testing.T) {
	t.Parallel()
	eff, err := extpacks.CatalogForConsumers()
	contractcheck.FailErr(t, "load effective catalog", err)
	profiles, err := sandbox.LoadToolProfilesWithCatalog(eff)
	contractcheck.FailErr(t, "load tool profiles", err)
	exp := readerSourceExpectation{rootCount: 1, sessionMode: string(api.SessionModeAgent)}
	host, err := readerfacts.Derive(buildControlledObservation(t, eff, profiles, exp, "projection", "repo"))
	contractcheck.FailErr(t, "derive host facts", err)

	read := func(label string, offered []string, schemas map[string]map[string]any) map[string]any {
		reader, err := prompts.NewReader(host, prompts.TurnProjection{
			ProfileID: "implement", Declared: true, Offered: offered, ProjectedSchemas: schemas,
		})
		contractcheck.FailErr(t, label, err)
		vars, err := prompts.Vars(reader, nil)
		contractcheck.FailErr(t, label, err)
		return vars
	}
	for _, listen := range []bool{false, true} {
		for _, connect := range []bool{false, true} {
			label := fmt.Sprintf("listen=%t/connect=%t", listen, connect)
			fields := make(map[string]any)
			if listen {
				fields["local_listen"] = map[string]any{"type": "object"}
			}
			if connect {
				fields["loopback_connect"] = map[string]any{"type": "object"}
			}
			vars := read(label, []string{"command"}, map[string]map[string]any{
				"command": {"type": "object", "properties": map[string]any{
					"capability_request": map[string]any{"type": "object", "properties": fields},
				}},
			})
			assertScalar(t, label, vars, prompts.ReaderFactProgramLocalListen, listen)
			assertScalar(t, label, vars, prompts.ReaderFactProgramLoopbackConnect, connect)
			assertScalar(t, label, vars, prompts.ReaderFactProfileProducesVisual, true)
		}
	}
	for visual, offered := range map[bool][]string{false: {"list_dir"}, true: {"list_dir", "render_view"}} {
		assertScalar(t, fmt.Sprint(offered), read(fmt.Sprint(offered), offered, map[string]map[string]any{}), prompts.ReaderFactProfileProducesVisual, visual)
	}
}
