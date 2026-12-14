package prompts_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

func renderRecallPartial(t *testing.T, vars map[string]any) string {
	t.Helper()
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	out, err := engine.Render(context.Background(), "units/native-recall-tool.md", vars)
	testutil.FailErr(t, "render native-recall-tool unit", err)
	return out
}

// Widening is a topology fact: a root session may reach other sessions, a
// worker leg may not. The partial teaches it only where the call would succeed.
func TestRecallPartialTeachesWideningOnlyToRoot(t *testing.T) {
	root := renderRecallPartial(t, map[string]any{"profile_has_recall": true, "profile_has_recall_query": true, "recall_may_widen": true})
	for _, want := range []string{"[compacted …]", `widen: "project"`, "`scope_empty` means dispatch"} {
		if !strings.Contains(root, want) {
			t.Fatalf("root render missing %q:\n%s", want, root)
		}
	}

	worker := renderRecallPartial(t, map[string]any{"profile_has_recall": true, "profile_has_recall_query": true, "recall_may_widen": false})
	for _, banned := range []string{"widen", "worker legs", "finished leg's envelope", "dispatch"} {
		if strings.Contains(worker, banned) {
			t.Fatalf("worker render must not teach %q:\n%s", banned, worker)
		}
	}
	for _, want := range []string{"[compacted …]", "`scope_empty` means go observe it"} {
		if !strings.Contains(worker, want) {
			t.Fatalf("worker render missing %q:\n%s", want, worker)
		}
	}

	recordOnly := renderRecallPartial(t, map[string]any{"profile_has_recall": true, "profile_has_recall_query": false, "recall_may_widen": true})
	for _, banned := range []string{"widen", "handle:", "scope_empty", "[compacted …]"} {
		if strings.Contains(recordOnly, banned) {
			t.Fatalf("record-only native-recall-tool unit must not teach %q:\n%s", banned, recordOnly)
		}
	}
	if !strings.Contains(recordOnly, `recall(record={view:"help"})`) {
		t.Fatalf("record-only native-recall-tool unit missing help guidance:\n%s", recordOnly)
	}
}

func TestRecallMayWidenFollowsRenderRole(t *testing.T) {
	coordReader, err := prompts.DeclaredReader(nil, "implement_investigate")
	testutil.FailErr(t, "DeclaredReader implement_investigate", err)
	coordinator := coordReader.Facts()
	if v, _ := coordinator["recall_may_widen"].(bool); !v {
		t.Fatalf("coordinator vars must allow widening: %#v", coordinator["recall_may_widen"])
	}
	workerReader, err := prompts.DeclaredReader(nil, "implement")
	testutil.FailErr(t, "DeclaredReader implement", err)
	worker := workerReader.Facts()
	if v, ok := worker["recall_may_widen"].(bool); !ok || v {
		t.Fatalf("worker vars must deny widening: %#v", worker["recall_may_widen"])
	}
}

func TestProjectedRecallPromptVarsDistinguishQueryAndPerViewAuthority(t *testing.T) {
	scopes := sandbox.PathScopeRegistry{}
	parseProfile := func(raw string) sandbox.ToolProfile {
		t.Helper()
		p, err := sandbox.ParseToolProfile([]byte(raw), scopes)
		testutil.FailErr(t, "parse profile", err)
		return p
	}
	factsFor := func(p sandbox.ToolProfile, offered, deferred []string, rootCount int) map[string]any {
		t.Helper()
		reader, err := prompts.NewReader(prompts.HostFacts{
			Profiles:  []sandbox.ToolProfile{p},
			RootCount: rootCount,
			HasGit:    rootCount > 0,
		}, prompts.TurnProjection{
			ProfileID: p.ID,
			Plan:      toolsurface.Compile(offered, deferred),
			Offered:   offered,
		})
		testutil.FailErr(t, "NewReader", err)
		return reader.Facts()
	}

	// 1. Legacy record-only profile (read_review without recall): query is FALSE,
	// workflow.review is TRUE, and worker-citation-grounding omits recall(query=...).
	recordOnly := parseProfile("id: rec_only\ntools:\n  read_review: sticky\n")
	recFacts := factsFor(recordOnly, []string{"recall"}, nil, 1)
	if recFacts["profile_has_recall"] != true || recFacts["profile_has_recall_query"] != false ||
		recFacts["profile_has_recall_workflow_review"] != true || recFacts["profile_has_recall_source_history"] != false {
		t.Fatalf("record-only facts mismatch: recall=%v query=%v review=%v source=%v",
			recFacts["profile_has_recall"], recFacts["profile_has_recall_query"],
			recFacts["profile_has_recall_workflow_review"], recFacts["profile_has_recall_source_history"])
	}

	// 2. Generic recall without source.history: query is TRUE, source.history is FALSE.
	genericNoSource := parseProfile("id: generic_no_source\ntools:\n  recall: sticky\n  command: sticky\n")
	genFacts := factsFor(genericNoSource, []string{"recall", "command"}, nil, 1)
	if genFacts["profile_has_recall_query"] != true || genFacts["profile_has_recall_source_history"] != false {
		t.Fatalf("generic recall without source.history must keep query=true source_history=false: query=%v source=%v",
			genFacts["profile_has_recall_query"], genFacts["profile_has_recall_source_history"])
	}

	// 3. Permitted vs explicitly denied source.history flips profile_has_recall_source_history.
	withSource := parseProfile("id: with_source\ntools:\n  recall: sticky\nrecall_views:\n  - source.history\n  - held.call\n")
	if f := factsFor(withSource, []string{"recall"}, nil, 1); f["profile_has_recall_source_history"] != true {
		t.Fatalf("permitted source.history expected true, got %v", f["profile_has_recall_source_history"])
	}
	deniedSource := parseProfile("id: denied_source\ntools:\n  recall: sticky\nrecall_views:\n  - source.history\ndeny_recall_views:\n  - source.history\n")
	if f := factsFor(deniedSource, []string{"recall"}, nil, 1); f["profile_has_recall_source_history"] != false {
		t.Fatalf("explicitly denied source.history expected false, got %v", f["profile_has_recall_source_history"])
	}

	// 4. Rootless denies root-scoped source.history while keeping session-scoped held.call.
	rootless := factsFor(withSource, []string{"recall"}, nil, 0)
	if rootless["profile_has_recall_source_history"] != false || rootless["profile_has_recall_held_call"] != true {
		t.Fatalf("rootless facts mismatch: source=%v held=%v",
			rootless["profile_has_recall_source_history"], rootless["profile_has_recall_held_call"])
	}

	// 5. Deferred recall is NOT offered; profile_can_request.recall tracks request_tools presence.
	defWithLoader := factsFor(withSource, []string{"request_tools"}, []string{"recall"}, 1)
	if defWithLoader["profile_has_recall"] != false || defWithLoader["profile_has_recall_source_history"] != false {
		t.Fatalf("deferred recall must not report offered facts: recall=%v source=%v",
			defWithLoader["profile_has_recall"], defWithLoader["profile_has_recall_source_history"])
	}
	canReq, _ := defWithLoader["profile_can_request"].(map[string]bool)
	if !canReq["recall"] {
		t.Fatalf("deferred recall with request_tools must set profile_can_request.recall=true")
	}
	defNoLoader := factsFor(withSource, nil, []string{"recall"}, 1)
	if defNoLoader["profile_has_recall"] != false || defNoLoader["profile_has_request_tools"] != false {
		t.Fatalf("deferred recall without loader mismatch: recall=%v loader=%v",
			defNoLoader["profile_has_recall"], defNoLoader["profile_has_request_tools"])
	}

	// 6. Explicit projected schema overrides broader profile grants (empty map, query-only, narrowed view enum).
	factsWithExplicit := func(p sandbox.ToolProfile, proj map[string]map[string]any) map[string]any {
		t.Helper()
		reader, err := prompts.NewReader(prompts.HostFacts{
			Profiles:  []sandbox.ToolProfile{p},
			RootCount: 1,
			HasGit:    true,
		}, prompts.TurnProjection{
			ProfileID:        p.ID,
			Plan:             toolsurface.Compile([]string{"recall"}, nil),
			Offered:          []string{"recall"},
			ProjectedSchemas: proj,
		})
		testutil.FailErr(t, "NewReader explicit", err)
		return reader.Facts()
	}
	emptyProj := factsWithExplicit(withSource, map[string]map[string]any{})
	if emptyProj["profile_has_recall_query"] != false || emptyProj["profile_has_recall_source_history"] != false ||
		emptyProj["profile_has_recall_held_call"] != false {
		t.Fatalf("explicit empty projected map must certify zero recall capabilities: query=%v source=%v held=%v",
			emptyProj["profile_has_recall_query"], emptyProj["profile_has_recall_source_history"], emptyProj["profile_has_recall_held_call"])
	}
	queryOnlyProj := factsWithExplicit(withSource, map[string]map[string]any{
		"recall": {"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}},
	})
	if queryOnlyProj["profile_has_recall_query"] != true || queryOnlyProj["profile_has_recall_source_history"] != false {
		t.Fatalf("query-only projected schema must disable record view facts: query=%v source=%v",
			queryOnlyProj["profile_has_recall_query"], queryOnlyProj["profile_has_recall_source_history"])
	}
	narrowedEnumProj := factsWithExplicit(withSource, map[string]map[string]any{
		"recall": {
			"type": "object",
			"properties": map[string]any{
				"record": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"view": map[string]any{"type": "string", "enum": []any{"held.call"}},
					},
				},
			},
		},
	})
	if narrowedEnumProj["profile_has_recall_held_call"] != true || narrowedEnumProj["profile_has_recall_source_history"] != false ||
		narrowedEnumProj["profile_has_recall_query"] != false {
		t.Fatalf("narrowed record.view enum must allow only held.call: held=%v source=%v query=%v",
			narrowedEnumProj["profile_has_recall_held_call"], narrowedEnumProj["profile_has_recall_source_history"], narrowedEnumProj["profile_has_recall_query"])
	}
}

type projectedScanRecallViewCase struct {
	name               string
	yaml               string
	offered            []string
	deferred           []string
	roots              int
	proj               map[string]map[string]any
	wantList           bool
	wantSummary        bool
	wantFindings       bool
	wantCompare        bool
	wantDrill          bool
	wantCanReqFindings bool
}

func projectedScanRecallViewCases() []projectedScanRecallViewCase {
	return []projectedScanRecallViewCase{
		{
			name:      "scan_list_only",
			yaml:      "id: p\ntools:\n  recall: sticky\nrecall_views: [scan.list]\n",
			offered:   []string{"recall"},
			roots:     1,
			wantList:  true,
			wantDrill: true,
		},
		{
			name:         "scan_findings_only",
			yaml:         "id: p\ntools:\n  recall: sticky\nrecall_views: [scan.findings]\n",
			offered:      []string{"recall"},
			roots:        1,
			wantFindings: true,
			wantDrill:    true,
		},
		{
			name:         "no_scan_compare",
			yaml:         "id: p\ntools:\n  recall: sticky\nrecall_views: [scan.list, scan.summary, scan.findings]\n",
			offered:      []string{"recall"},
			roots:        1,
			wantList:     true,
			wantSummary:  true,
			wantFindings: true,
			wantDrill:    true,
		},
		{
			name:         "explicit_deny_recall_views_overrides_grant",
			yaml:         "id: p\ntools:\n  recall: sticky\nrecall_views: [scan.list, scan.summary, scan.findings, scan.compare]\ndeny_recall_views: [scan.summary, scan.compare]\n",
			offered:      []string{"recall"},
			roots:        1,
			wantList:     true,
			wantFindings: true,
			wantDrill:    true,
		},
		{
			name:    "zero_roots_denies_all_scan_views",
			yaml:    "id: p\ntools:\n  recall: sticky\nrecall_views: [scan.list, scan.summary, scan.findings, scan.compare]\n",
			offered: []string{"recall"},
			roots:   0,
		},
		{
			name:     "request_tools_with_recall_denied_cannot_load_scan_findings",
			yaml:     "id: p\ntools:\n  request_tools: sticky\n  command: true\ndeny_tools: [recall]\n",
			offered:  []string{"request_tools"},
			deferred: []string{"command"},
			roots:    1,
		},
		{
			name:     "request_tools_with_generic_only_recall_cannot_load_scan_findings",
			yaml:     "id: p\ntools:\n  request_tools: sticky\n  recall: true\n",
			offered:  []string{"request_tools"},
			deferred: []string{"recall"},
			roots:    1,
		},
		{
			name:     "request_tools_rootless_with_deferred_recall_cannot_load_scan_findings",
			yaml:     "id: p\ntools:\n  request_tools: sticky\n  recall: true\nrecall_views: [scan.findings]\n",
			offered:  []string{"request_tools"},
			deferred: []string{"recall"},
			roots:    0,
		},
		{
			name:               "request_tools_legitimately_deferred_recall_can_load_scan_findings",
			yaml:               "id: p\ntools:\n  request_tools: sticky\n  recall: true\nrecall_views: [scan.list, scan.summary, scan.findings, scan.compare]\n",
			offered:            []string{"request_tools"},
			deferred:           []string{"recall"},
			roots:              1,
			wantCanReqFindings: true,
		},
		{
			name:    "explicit_projected_schema_narrows_to_scan_summary_only",
			yaml:    "id: p\ntools:\n  recall: sticky\nrecall_views: [scan.list, scan.summary, scan.findings, scan.compare]\n",
			offered: []string{"recall"},
			roots:   1,
			proj: map[string]map[string]any{
				"recall": {
					"type": "object",
					"properties": map[string]any{
						"record": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"view": map[string]any{"type": "string", "enum": []any{"scan.summary"}},
							},
						},
					},
				},
			},
			wantSummary: true,
			wantDrill:   true,
		},
		{
			name:         "all_authorized",
			yaml:         "id: p\ntools:\n  recall: sticky\nrecall_views: [scan.list, scan.summary, scan.findings, scan.compare]\n",
			offered:      []string{"recall"},
			roots:        1,
			wantList:     true,
			wantSummary:  true,
			wantFindings: true,
			wantCompare:  true,
			wantDrill:    true,
		},
	}
}

func TestProjectedScanRecallViewAuthority(t *testing.T) {
	scopes := sandbox.PathScopeRegistry{}
	parseProfile := func(raw string) sandbox.ToolProfile {
		t.Helper()
		p, err := sandbox.ParseToolProfile([]byte(raw), scopes)
		testutil.FailErr(t, "parse profile", err)
		return p
	}
	factsFor := func(p sandbox.ToolProfile, offered, deferred []string, rootCount int, proj map[string]map[string]any) map[string]any {
		t.Helper()
		reader, err := prompts.NewReader(prompts.HostFacts{
			Profiles:  []sandbox.ToolProfile{p},
			RootCount: rootCount,
			HasGit:    rootCount > 0,
		}, prompts.TurnProjection{
			ProfileID:        p.ID,
			Plan:             toolsurface.Compile(offered, deferred),
			Offered:          offered,
			ProjectedSchemas: proj,
		})
		testutil.FailErr(t, "NewReader", err)
		return reader.Facts()
	}

	for _, tc := range projectedScanRecallViewCases() {
		t.Run(tc.name, func(t *testing.T) {
			p := parseProfile(tc.yaml)
			f := factsFor(p, tc.offered, tc.deferred, tc.roots, tc.proj)
			if f["profile_has_recall_scan_list"] != tc.wantList ||
				f["profile_has_recall_scan_summary"] != tc.wantSummary ||
				f["profile_has_recall_scan_findings"] != tc.wantFindings ||
				f["profile_has_recall_scan_compare"] != tc.wantCompare ||
				f["profile_has_scan_drilldown"] != tc.wantDrill ||
				f["profile_can_request_recall_scan_findings"] != tc.wantCanReqFindings {
				t.Fatalf("facts mismatch: list=%v(%v) summary=%v(%v) findings=%v(%v) compare=%v(%v) drill=%v(%v) canReqFindings=%v(%v)",
					f["profile_has_recall_scan_list"], tc.wantList,
					f["profile_has_recall_scan_summary"], tc.wantSummary,
					f["profile_has_recall_scan_findings"], tc.wantFindings,
					f["profile_has_recall_scan_compare"], tc.wantCompare,
					f["profile_has_scan_drilldown"], tc.wantDrill,
					f["profile_can_request_recall_scan_findings"], tc.wantCanReqFindings)
			}
		})
	}
}

func TestImplementRoutingHasFileToolsImpliesCommand(t *testing.T) {
	cat, err := surfacecatalog.Load()
	testutil.FailErr(t, "load surfacecatalog", err)

	matched := 0
	for _, id := range cat.SurfaceIDs() {
		surf, err := cat.Surface(id)
		testutil.FailErr(t, "surface "+id, err)
		if surf.ModeRef != "implement-routing" {
			continue
		}
		matched++
		for _, name := range slices.Concat(surf.Floor, surf.Loadable) {
			if name != "command" && prompts.IsProjectFileTool(name) {
				t.Fatalf("surface %q (mode_ref=implement-routing) exposes non-command project file tool %q; coordinator-mode-implement-routing.md requires command guard", id, name)
			}
		}
	}
	if matched == 0 {
		t.Fatal("expected at least one surface with mode_ref=implement-routing")
	}

	// Verify command-absent controls on implement_routing (profile denial and runtime omission)
	// set has_file_tools=false so the command guidance block is never rendered.
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	denied := make([]sandbox.ToolProfile, len(profiles))
	copy(denied, profiles)
	for i := range denied {
		if denied[i].ID == prompts.CoordinatorProfileID {
			denied[i].DenyTools = append(slices.Clone(denied[i].DenyTools), "command")
		}
	}
	surf, err := cat.Surface("implement_routing")
	testutil.FailErr(t, "surface implement_routing", err)
	projectSurface := func(p sandbox.ToolProfile) []string {
		out := make([]string, 0, len(surf.Floor))
		for _, name := range surf.Floor {
			if p.ToolAllowed(name) {
				out = append(out, name)
			}
		}
		return out
	}
	var allowedProfile, deniedProfile sandbox.ToolProfile
	for _, p := range profiles {
		if p.ID == prompts.CoordinatorProfileID {
			allowedProfile = p
			break
		}
	}
	for _, p := range denied {
		if p.ID == prompts.CoordinatorProfileID {
			deniedProfile = p
			break
		}
	}
	if !allowedProfile.ToolAllowed("command") || deniedProfile.ToolAllowed("command") {
		t.Fatalf("profile command policy: allowed=%t denied=%t, want true/false",
			allowedProfile.ToolAllowed("command"), deniedProfile.ToolAllowed("command"))
	}

	// Allowed counterpart on the exact same implement_routing surface proves command
	// is offered and enables has_file_tools when not denied.
	allowedOffered := projectSurface(allowedProfile)
	allowedReader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		HasGit:    true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "implement_routing",
		Plan:      toolsurface.Compile(allowedOffered, nil),
		Offered:   allowedOffered,
	})
	testutil.FailErr(t, "NewReader allowed implement_routing", err)
	if !slices.Contains(allowedReader.Offered(), "command") ||
		allowedReader.Facts()["has_file_tools"] != true ||
		allowedReader.Facts()["profile_has_command"] != true {
		t.Fatalf("allowed stock coordinator on implement_routing: offered_command=%t has_file_tools=%v profile_has_command=%v, want true/true/true",
			slices.Contains(allowedReader.Offered(), "command"), allowedReader.Facts()["has_file_tools"], allowedReader.Facts()["profile_has_command"])
	}

	deniedOffered := projectSurface(deniedProfile)
	profileDeniedReader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  denied,
		RootCount: 1,
		HasGit:    true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "implement_routing",
		Plan:      toolsurface.Compile(deniedOffered, nil),
		Offered:   deniedOffered,
	})
	testutil.FailErr(t, "NewReader profile-denied command", err)
	if slices.Contains(profileDeniedReader.Offered(), "command") ||
		profileDeniedReader.Facts()["has_file_tools"] != false ||
		profileDeniedReader.Facts()["profile_has_command"] != false {
		t.Fatalf("command-denied profile on implement_routing: offered_command=%t has_file_tools=%v profile_has_command=%v, want false/false/false",
			slices.Contains(profileDeniedReader.Offered(), "command"), profileDeniedReader.Facts()["has_file_tools"], profileDeniedReader.Facts()["profile_has_command"])
	}

	withoutCommand := make([]string, 0, len(surf.Floor))
	for _, name := range surf.Floor {
		if name != "command" {
			withoutCommand = append(withoutCommand, name)
		}
	}
	runtimeDeniedReader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		HasGit:    true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "implement_routing",
		Plan:      toolsurface.Compile(withoutCommand, nil),
		Offered:   withoutCommand,
	})
	testutil.FailErr(t, "NewReader runtime-denied command", err)
	if runtimeDeniedReader.Facts()["has_file_tools"] != false || runtimeDeniedReader.Facts()["profile_has_command"] != false {
		t.Fatalf("runtime-denied command on implement_routing: has_file_tools=%v profile_has_command=%v, want false/false",
			runtimeDeniedReader.Facts()["has_file_tools"], runtimeDeniedReader.Facts()["profile_has_command"])
	}
}
