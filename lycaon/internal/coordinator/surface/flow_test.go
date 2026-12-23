package surface

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestLoadCoordinatorFlow_shippedTableValid(t *testing.T) {
	table, err := LoadCoordinatorFlow()
	testutil.FailErr(t, "LoadCoordinatorFlow", err)
	if table.HitPolicy != "first" {
		t.Fatalf("hit_policy = %q", table.HitPolicy)
	}
	if len(table.Rules) < 10 {
		t.Fatalf("rules = %d want full table", len(table.Rules))
	}
}

func TestLoadCoordinatorFlow_bundledTableEvaluates(t *testing.T) {
	table, err := LoadCoordinatorFlow()
	testutil.FailErr(t, "LoadCoordinatorFlow", err)
	if len(table.Rules) == 0 {
		t.Fatal("bundled table has no rules")
	}
	ev, err := EvaluateFlow(table, SurfaceFacts{HasComposeDraft: true})
	testutil.FailErr(t, "EvaluateFlow", err)
	if ev.SurfaceID != "workflow_compose" {
		t.Fatalf("surface = %q", ev.SurfaceID)
	}
}

func TestValidateFlowTable_rejectsUnknownSurface(t *testing.T) {
	table := FlowTable{
		HitPolicy: "first",
		Rules: []FlowRule{{
			When: []FlowCondition{{Fact: FactHasComposeDraft, Comparator: FlowCmpEq, EqBool: true}},
			Out:  FlowOutput{SurfaceID: "not_a_real_surface"},
		}},
		Default: FlowOutput{SurfaceID: "implement_synthesis"},
	}
	err := ValidateFlowTable(table)
	if err == nil || !strings.Contains(err.Error(), "unknown surface") {
		t.Fatalf("err = %v", err)
	}
}

func TestValidateFlowTable_rejectsUnknownFact(t *testing.T) {
	table := FlowTable{
		HitPolicy: "first",
		Rules: []FlowRule{{
			When: []FlowCondition{{Fact: "mystery_fact", Comparator: FlowCmpEq, EqBool: true}},
			Out:  FlowOutput{SurfaceID: "implement_synthesis"},
		}},
		Default: FlowOutput{SurfaceID: "implement_synthesis"},
	}
	err := ValidateFlowTable(table)
	if err == nil || !strings.Contains(err.Error(), "unknown fact") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseFlowCondition_rejectsBadComparator(t *testing.T) {
	_, err := parseFlowCondition(FactWorkersInFlight, 3.14)
	if err == nil {
		t.Fatal("expected unsupported comparator error")
	}
}

func TestValidateFlowTable_rejectsMissingDefault(t *testing.T) {
	table := FlowTable{HitPolicy: "first", Default: FlowOutput{}}
	err := ValidateFlowTable(table)
	if err == nil || !strings.Contains(err.Error(), "default surface") {
		t.Fatalf("err = %v", err)
	}
}

type ruleReachabilityCase struct {
	name     string
	facts    SurfaceFacts
	wantSurf string
	wantRule int
}

var ruleReachabilityCases = []ruleReachabilityCase{
	{
		name:     "ask_takes_precedence_over_compose_and_promotion",
		facts:    SurfaceFacts{Mode: api.SessionModeAsk, HasComposeDraft: true, OverlayPromotePending: 1},
		wantSurf: "observe_investigate",
		wantRule: 0,
	},
	{
		name:     "compose_draft",
		facts:    SurfaceFacts{HasComposeDraft: true},
		wantSurf: "workflow_compose",
		wantRule: 1,
	},
	{
		name:     "overlay_review_in_flight",
		facts:    SurfaceFacts{OverlayPromotePending: 2, WorkersInFlight: 1},
		wantSurf: SurfaceImplementOverlayReview,
		wantRule: 2,
	},
	{
		name:     "overlay_promote",
		facts:    SurfaceFacts{OverlayPromotePending: 2},
		wantSurf: SurfaceImplementOverlayPromote,
		wantRule: 3,
	},
	{
		name:     "worker_delivered_in_flight",
		facts:    SurfaceFacts{WorkersDelivered: 1, WorkersInFlight: 1},
		wantSurf: SurfaceImplementOverlayReview,
		wantRule: 4,
	},
	{
		name:     "worker_delivered",
		facts:    SurfaceFacts{WorkersDelivered: 1},
		wantSurf: SurfaceImplementOverlayPromote,
		wantRule: 5,
	},
	{
		name:     "host_held_person_turn",
		facts:    SurfaceFacts{PhaseHostHeld: true, VisibleUserTurn: true, ManifestBoundSurface: "observe_investigate"},
		wantSurf: toolcontract.SurfaceAwaitHost,
		wantRule: 6,
	},
	{
		name:     "host_held_host_turn_keeps_manifest_surface",
		facts:    SurfaceFacts{PhaseHostHeld: true, HostCycleTurn: true, ManifestBoundSurface: "observe_investigate"},
		wantSurf: "observe_investigate",
		wantRule: 7,
	},
	{
		name:     "manifest_bound",
		facts:    SurfaceFacts{ManifestBoundSurface: "plan_research"},
		wantSurf: "plan_research",
		wantRule: 7,
	},
	{
		name:     "manifest_bound_keeps_surface_when_reviewer_delivered",
		facts:    SurfaceFacts{ManifestBoundSurface: "decision_adjudicate", WorkersDelivered: 1},
		wantSurf: "decision_adjudicate",
		wantRule: 7,
	},
	{
		name:     "child_subroutine_visible_user",
		facts:    SurfaceFacts{ChildSubroutineBlocksInvestigate: true, VisibleUserTurn: true},
		wantSurf: SurfaceImplementDispatch,
		wantRule: 8,
	},
	{
		name:     "declared_orchestrate_visible_user",
		facts:    SurfaceFacts{WorkflowDeclaredMode: surfacecatalog.ExecutionModeOrchestrate, VisibleUserTurn: true},
		wantSurf: SurfaceImplementDispatch,
		wantRule: 9,
	},
	{
		// A later call of the same request, after a refused dispatch, keeps `task`.
		name:     "declared_orchestrate_continuation_before_dispatch",
		facts:    SurfaceFacts{WorkflowDeclaredMode: surfacecatalog.ExecutionModeOrchestrate},
		wantSurf: SurfaceImplementDispatch,
		wantRule: 9,
	},
	{
		name:     "declared_orchestrate_workers_park",
		facts:    SurfaceFacts{WorkflowDeclaredMode: surfacecatalog.ExecutionModeOrchestrate, WorkersInFlight: 1},
		wantSurf: SurfaceImplementPark,
		wantRule: 10,
	},
	{
		name:     "declared_investigate",
		facts:    SurfaceFacts{WorkflowDeclaredMode: surfacecatalog.ExecutionModeInvestigate, InvestigateHardBlock: false},
		wantSurf: toolcontract.SurfaceImplementInvestigate,
		wantRule: 11,
	},
	{
		name:     "investigate_default_eligible",
		facts:    SurfaceFacts{InvestigateDefaultEligible: true, InvestigateHardBlock: false},
		wantSurf: toolcontract.SurfaceImplementInvestigate,
		wantRule: 12,
	},
	{
		name:     "worker_finished_dispatch",
		facts:    SurfaceFacts{WorkerTaskFinishedTurn: true, WorkersInFlight: 2},
		wantSurf: SurfaceImplementDispatch,
		wantRule: 13,
	},
	{
		name:     "workers_park",
		facts:    SurfaceFacts{WorkersInFlight: 1},
		wantSurf: SurfaceImplementPark,
		wantRule: 14,
	},
	{
		name:     "open_repair",
		facts:    SurfaceFacts{WrapupGatesLoaded: true, OpenRepairSinceUserIntent: true},
		wantSurf: toolcontract.SurfaceImplementInvestigate,
		wantRule: 15,
	},
	{
		name: "plan_missing_after_dispatch",
		facts: SurfaceFacts{
			WrapupGatesLoaded:                     true,
			BatchReadyForSynthesis:                true,
			ProgressMissing:                       true,
			ProgressGatedToolAttemptedSinceIntent: true,
		},
		wantSurf: toolcontract.SurfaceImplementInvestigate,
		wantRule: 16,
	},
	{
		name:     "batch_ready",
		facts:    SurfaceFacts{WrapupGatesLoaded: true, BatchReadyForSynthesis: true},
		wantSurf: "implement_synthesis",
		wantRule: 17,
	},
	{
		// A returned batch with plan steps still open: the next wave stays dispatchable.
		name:     "host_cycle_open_plan_orchestrate_declared",
		facts:    SurfaceFacts{HostCycleTurn: true, ProgressHasOpenSteps: true, WorkflowDeclaredMode: surfacecatalog.ExecutionModeOrchestrate, BatchReadyForSynthesis: true},
		wantSurf: SurfaceImplementDispatch,
		wantRule: 18,
	},
	{
		name:     "host_cycle_open_plan_read_scout",
		facts:    SurfaceFacts{HostCycleTurn: true, ProgressHasOpenSteps: true},
		wantSurf: toolcontract.SurfaceImplementInvestigate,
		wantRule: 19,
	},
	{
		name:     "host_cycle",
		facts:    SurfaceFacts{HostCycleTurn: true},
		wantSurf: toolcontract.SurfaceImplementInvestigate,
		wantRule: 19,
	},
	{
		name:     "visible_user_investigate",
		facts:    SurfaceFacts{VisibleUserTurn: true, InvestigateDefaultEligible: true, InvestigateHardBlock: false},
		wantSurf: toolcontract.SurfaceImplementInvestigate,
		wantRule: 12,
	},
	{
		name:     "default_investigate",
		facts:    SurfaceFacts{},
		wantSurf: toolcontract.SurfaceImplementInvestigate,
		wantRule: -1,
	},
}

func TestEvaluateFlow_eachRuleReachable(t *testing.T) {
	table, err := LoadCoordinatorFlow()
	testutil.FailErr(t, "LoadCoordinatorFlow", err)

	for _, tc := range ruleReachabilityCases {
		t.Run(tc.name, func(t *testing.T) {
			ev, err := EvaluateFlow(table, tc.facts)
			testutil.FailErr(t, "EvaluateFlow", err)
			if ev.SurfaceID != tc.wantSurf {
				t.Fatalf("surface = %q want %q (rule %d)", ev.SurfaceID, tc.wantSurf, ev.MatchedRuleIdx)
			}
			if ev.MatchedRuleIdx != tc.wantRule {
				t.Fatalf("matched rule = %d want %d", ev.MatchedRuleIdx, tc.wantRule)
			}
		})
	}
}

func TestResolveAskTurnProfileUsesReadOnlyCatalog(t *testing.T) {
	runCtx := api.CoordinatorRunContext{
		HasComposeDraft:         true,
		PhaseCoordinatorSurface: SurfaceImplementDispatch,
		PhaseModeRefs:           []string{"implement-dispatch"},
	}
	profile := ResolveTurnProfile(runCtx, &api.Session{
		Mode: api.SessionModeAsk, Posture: api.SessionPostureBuild,
	}, nil)
	if profile.SessionMode != api.SessionModeAsk || profile.SurfaceID != "observe_investigate" ||
		profile.SurfaceTemplate != "agents/coordinator-surface-ask.md" {
		t.Fatalf("Ask profile = %+v", profile)
	}
	if len(profile.ModeRefs) != 1 || profile.ModeRefs[0] != "observe-investigate" {
		t.Fatalf("Ask mode refs = %v", profile.ModeRefs)
	}
	plan, err := CompileToolPlan(profile, 1)
	testutil.FailErr(t, "compile Ask tool plan", err)
	if !plan.Immediate("command") ||
		plan.Addressable("command_output") || plan.Addressable("command_stop") ||
		plan.Addressable("summarize") || plan.Addressable("survey_repo") ||
		plan.Addressable("verify") || plan.Addressable("code_rewrite") || plan.Addressable("promote_overlay") {
		t.Fatalf("Ask empty-baseline tool plan = %v", plan.AddressableNames())
	}
	withJobs := plan.Promote(toolcontract.Implied(toolcontract.ResourcePresence{CommandJobs: true})...)
	if !withJobs.Immediate("command_output") || !withJobs.Immediate("command_stop") {
		t.Fatalf("Ask with live/retained job missing command_output/command_stop: %v", withJobs.ImmediateNames())
	}
}

func TestEvaluateFlow_altTableChangesPersonality(t *testing.T) {
	alt := FlowTable{
		HitPolicy: "first",
		Rules: []FlowRule{{
			When: []FlowCondition{{Fact: FactInvestigateDefaultEligible, Comparator: FlowCmpEq, EqBool: true}},
			Out:  FlowOutput{SurfaceID: "implement_routing"},
		}},
		Default: FlowOutput{SurfaceID: toolcontract.SurfaceImplementInvestigate},
	}
	facts := SurfaceFacts{InvestigateDefaultEligible: true, InvestigateHardBlock: false}
	ev, err := EvaluateFlow(alt, facts)
	testutil.FailErr(t, "EvaluateFlow", err)
	if ev.SurfaceID != "implement_routing" {
		t.Fatalf("alt table surface = %q want implement_routing", ev.SurfaceID)
	}

	shipped, err := ShippedCoordinatorFlowTable()
	testutil.FailErr(t, "ShippedCoordinatorFlowTable", err)
	evShipped, err := EvaluateFlow(shipped, facts)
	testutil.FailErr(t, "EvaluateFlow shipped", err)
	if evShipped.SurfaceID == ev.SurfaceID {
		t.Fatal("shipped and alt tables must diverge on the same facts")
	}
}

func TestCoordinatorSurfaceModeRef_catalogSurfaces(t *testing.T) {
	for surfaceID, want := range map[string]string{
		toolcontract.SurfaceImplementInvestigate: "implement-investigate",
		"implement_routing":                      "implement-routing",
		SurfaceImplementPark:                     "implement-park",
		"review_adjudicate":                      "review-adjudicate",
	} {
		got, err := CoordinatorSurfaceModeRef(surfaceID)
		testutil.FailErr(t, "CoordinatorSurfaceModeRef", err)
		if got != want {
			t.Fatalf("surface %q mode_ref = %q want %q", surfaceID, got, want)
		}
	}
	if _, err := CoordinatorSurfaceModeRef("not_a_surface"); err == nil {
		t.Fatal("unknown surface must fail closed")
	}
}

func TestEveryCoordinatorSurfaceDeclaresResolvableMode(t *testing.T) {
	catalog, err := surfacecatalog.Load()
	testutil.FailErr(t, "load coordinator surfaces", err)
	layout := prompts.BundledLayout{}
	for _, id := range catalog.SurfaceIDs() {
		ref, err := CoordinatorSurfaceModeRef(id)
		testutil.FailErr(t, "mode_ref for "+id, err)
		if _, _, err := layout.ReadBundled(ModeTemplateRef(ref)); err != nil {
			t.Fatalf("surface %q mode_ref %q does not resolve: %v", id, ref, err)
		}
	}
}

func TestReviewAdjudicateUsesVerdictModeContract(t *testing.T) {
	profile := ResolveTurnProfileForSurface("review_adjudicate", api.CoordinatorRunContext{}, nil)
	if len(profile.ModeRefs) != 1 || profile.ModeRefs[0] != "review-adjudicate" {
		t.Fatalf("review profile mode_refs = %v", profile.ModeRefs)
	}
	body, _, err := (prompts.BundledLayout{}).ReadBundled(ModeTemplateRef(profile.ModeRefs[0]))
	testutil.FailErr(t, "read review adjudicate mode", err)
	text := string(body)
	// Field and citation shapes come from the offered schema; the mode names the
	// exit tool and the host pause state it must honor.
	for _, want := range []string{"`submit_verdict`", "`review_blocked`"} {
		if !strings.Contains(text, want) {
			t.Fatalf("review adjudicate mode missing %q", want)
		}
	}
}

// The shipped accessor and bundled flow definition share one source.
func TestShippedCoordinatorFlowIsBundledYAML(t *testing.T) {
	raw, err := config.Read(config.CoordinatorFlow)
	testutil.FailErr(t, "read bundled coordinator flow", err)
	fromYAML, err := parseFlowTableYAML(raw)
	testutil.FailErr(t, "parse bundled coordinator flow", err)
	shipped, err := ShippedCoordinatorFlowTable()
	testutil.FailErr(t, "ShippedCoordinatorFlowTable", err)
	if len(fromYAML.Rules) != len(shipped.Rules) {
		t.Fatalf("rule count bundled=%d shipped=%d", len(fromYAML.Rules), len(shipped.Rules))
	}
	if fromYAML.Default.SurfaceID != shipped.Default.SurfaceID {
		t.Fatalf("default surface diverges bundled=%q shipped=%q", fromYAML.Default.SurfaceID, shipped.Default.SurfaceID)
	}
}

func TestParseFlowTableYAML_rejectsInvalidYAML(t *testing.T) {
	_, err := parseFlowTableYAML([]byte("hit_policy: first\nrules: [{when: {bad: [1,2]}}]"))
	if err == nil {
		t.Fatal("expected parse error")
	}
}

func TestEvaluateFlow_usesCatalogModeRef(t *testing.T) {
	table := FlowTable{
		HitPolicy: "first",
		Rules: []FlowRule{{
			When: []FlowCondition{{Fact: FactHasComposeDraft, Comparator: FlowCmpEq, EqBool: true}},
			Out:  FlowOutput{SurfaceID: "workflow_compose"},
		}},
		Default: FlowOutput{SurfaceID: "implement_synthesis"},
	}
	ev, err := EvaluateFlow(table, SurfaceFacts{HasComposeDraft: true})
	testutil.FailErr(t, "EvaluateFlow", err)
	if ev.BaseModeRef != "compose" {
		t.Fatalf("base_mode_ref = %q", ev.BaseModeRef)
	}
}

func TestReadCoordinatorFlowBytes_emptyFileFailsClosed(t *testing.T) {
	configtest.Overlay(t, map[config.Rel]string{config.CoordinatorFlow: "   \n"})
	_, err := readCoordinatorFlowBytes()
	if err == nil {
		t.Fatal("expected error for whitespace-only coordinator-flow.yaml")
	}
}

func TestFlowPresenceRoutesComputedFacts(t *testing.T) {
	t.Parallel()
	present := ComputeSurfaceFacts(api.CoordinatorRunContext{HasComposeDraft: true}, &api.Session{Posture: api.SessionPostureBuild}, nil, ImplementSessionState{WorkersInFlight: 2})
	absent := ComputeSurfaceFacts(api.CoordinatorRunContext{}, &api.Session{Posture: "future"}, nil, ImplementSessionState{})
	for _, fact := range []string{FactHasComposeDraft, FactWorkersInFlight, FactPosture} {
		yes := FlowRule{When: []FlowCondition{{Fact: fact, Comparator: FlowCmpPresent}}, Out: FlowOutput{SurfaceID: "implement_routing"}}
		no := FlowRule{When: []FlowCondition{{Fact: fact, Comparator: FlowCmpAbsent}}, Out: FlowOutput{SurfaceID: toolcontract.SurfaceImplementInvestigate}}
		for _, rules := range [][]FlowRule{{yes, no}, {no, yes}} {
			table := FlowTable{HitPolicy: "first", Rules: rules, Default: no.Out}
			testutil.FailErr(t, "validate presence flow", ValidateFlowTable(table))
			for _, tc := range []struct {
				facts SurfaceFacts
				want  string
			}{{present, yes.Out.SurfaceID}, {absent, no.Out.SurfaceID}} {
				ev, err := EvaluateFlow(table, tc.facts)
				testutil.FailErr(t, "evaluate presence flow", err)
				if ev.MatchedRuleIdx < 0 || ev.SurfaceID != tc.want {
					t.Fatalf("fact %s=%v routed to %+v, want explicit %s", fact, tc.facts.AsMap()[fact], ev, tc.want)
				}
			}
		}
	}
}
func TestFlowInvalidComparatorCannotSelectSurface(t *testing.T) {
	t.Parallel()
	for _, badCmp := range []FlowComparator{-1, flowCmpCount, 99} {
		table := FlowTable{
			HitPolicy: "first",
			Rules: []FlowRule{{
				When: []FlowCondition{{Fact: FactHasComposeDraft, Comparator: badCmp, EqBool: false}},
				Out:  FlowOutput{SurfaceID: "implement_routing"},
			}},
			Default: FlowOutput{SurfaceID: toolcontract.SurfaceImplementInvestigate},
		}
		if err := ValidateFlowTable(table); err == nil {
			t.Fatalf("ValidateFlowTable(%d) = nil, want unsupported comparator error", badCmp)
		}
		ev, err := EvaluateFlow(table, SurfaceFacts{HasComposeDraft: false})
		if err == nil {
			t.Fatalf("EvaluateFlow(%d) = %+v, nil; want unsupported comparator error", badCmp, ev)
		}
		if ev.SurfaceID != "" {
			t.Fatalf("EvaluateFlow(%d) selected surface %q on error", badCmp, ev.SurfaceID)
		}
	}
}

func TestFlowEqRoutesExplicitComparators(t *testing.T) {
	t.Parallel()
	table := FlowTable{
		HitPolicy: "first",
		Rules: []FlowRule{
			{
				When: []FlowCondition{{Fact: FactWorkersInFlight, Comparator: FlowCmpEq, EqString: "2"}},
				Out:  FlowOutput{SurfaceID: SurfaceImplementPark},
			},
			{
				When: []FlowCondition{{Fact: FactPosture, Comparator: FlowCmpEq, EqString: "build"}},
				Out:  FlowOutput{SurfaceID: "implement_routing"},
			},
			{
				When: []FlowCondition{{Fact: FactHasComposeDraft, Comparator: FlowCmpEq, EqBool: true}},
				Out:  FlowOutput{SurfaceID: "workflow_compose"},
			},
		},
		Default: FlowOutput{SurfaceID: toolcontract.SurfaceImplementInvestigate},
	}
	testutil.FailErr(t, "validate eq flow", ValidateFlowTable(table))
	for _, tc := range []struct {
		name     string
		facts    SurfaceFacts
		wantSurf string
		wantRule int
	}{
		{name: "int_eq", facts: SurfaceFacts{WorkersInFlight: 2}, wantSurf: SurfaceImplementPark, wantRule: 0},
		{name: "string_eq", facts: SurfaceFacts{Posture: "build"}, wantSurf: "implement_routing", wantRule: 1},
		{name: "bool_eq", facts: SurfaceFacts{HasComposeDraft: true}, wantSurf: "workflow_compose", wantRule: 2},
		{name: "no_match_default", facts: SurfaceFacts{Posture: "future"}, wantSurf: toolcontract.SurfaceImplementInvestigate, wantRule: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ev, err := EvaluateFlow(table, tc.facts)
			testutil.FailErr(t, "evaluate eq flow", err)
			if ev.SurfaceID != tc.wantSurf || ev.MatchedRuleIdx != tc.wantRule {
				t.Fatalf("EvaluateFlow = %+v, want surface %q rule %d", ev, tc.wantSurf, tc.wantRule)
			}
		})
	}
}

func TestFlowPresenceConditionInputsAndUnsupportedTypes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		vars        map[string]any
		wantPresent bool
	}{
		{name: "missing_key", vars: map[string]any{}, wantPresent: false},
		{name: "nil_value", vars: map[string]any{"f": nil}, wantPresent: false},
		{name: "int64_zero", vars: map[string]any{"f": int64(0)}, wantPresent: false},
		{name: "int64_nonzero", vars: map[string]any{"f": int64(3)}, wantPresent: true},
		{name: "float64_zero", vars: map[string]any{"f": float64(0)}, wantPresent: false},
		{name: "float64_nonzero", vars: map[string]any{"f": float64(1.5)}, wantPresent: true},
		{name: "slice_empty", vars: map[string]any{"f": []string{}}, wantPresent: false},
		{name: "slice_nonempty", vars: map[string]any{"f": []string{"x"}}, wantPresent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotPresent, err := ruleWhenHolds([]FlowCondition{{Fact: "f", Comparator: FlowCmpPresent}}, tc.vars)
			testutil.FailErr(t, "present", err)
			if gotPresent != tc.wantPresent {
				t.Fatalf("present = %v want %v", gotPresent, tc.wantPresent)
			}
			gotAbsent, err := ruleWhenHolds([]FlowCondition{{Fact: "f", Comparator: FlowCmpAbsent}}, tc.vars)
			testutil.FailErr(t, "absent", err)
			if gotAbsent != !tc.wantPresent {
				t.Fatalf("absent = %v want %v", gotAbsent, !tc.wantPresent)
			}
		})
	}

	unsupported := map[string]any{"f": struct{}{}}
	for _, cmp := range []FlowComparator{FlowCmpPresent, FlowCmpAbsent} {
		holds, err := ruleWhenHolds([]FlowCondition{{Fact: "f", Comparator: cmp}}, unsupported)
		if err == nil || holds {
			t.Fatalf("cmp %d on unsupported fact = (%v, %v), want (false, error)", cmp, holds, err)
		}
	}
}

func TestResolveTurnProfileForSurface_unknownPostureDoesNotFallbackToBuild(t *testing.T) {
	t.Parallel()
	build := ResolveTurnProfileForSurface(SurfaceImplementDispatch, api.CoordinatorRunContext{}, &api.Session{Posture: api.SessionPostureBuild})
	if build.SurfaceTemplate != "agents/coordinator-surface-build.md" {
		t.Fatalf("build SurfaceTemplate = %q, want build template", build.SurfaceTemplate)
	}
	unknown := ResolveTurnProfileForSurface(SurfaceImplementDispatch, api.CoordinatorRunContext{}, &api.Session{Posture: api.SessionPosture("future")})
	if unknown.SurfaceTemplate != "" {
		t.Fatalf("unknown posture SurfaceTemplate = %q, want empty", unknown.SurfaceTemplate)
	}
}
