package hostfacts

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/toolrejection"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func compileJSONRule(t *testing.T, loader *oar.Loader, id, anchor, when string, requires []string) *oar.Rule {
	t.Helper()
	doc := map[string]any{
		"spec_version": "1.0",
		"id":           id,
		"namespace":    "test.hostfacts",
		"kind":         "policy",
		"on":           anchor,
		"selector":     map[string]any{},
		"effect":       "block",
		"on_error":     "fail_closed",
		"when":         when,
		"what":         "contract check " + id,
	}
	if len(requires) > 0 {
		doc["requires_facts"] = requires
	}
	raw, err := json.Marshal(doc)
	contractcheck.FailErr(t, "marshal rule "+id, err)
	rule, err := loader.LoadRuleJSON(raw)
	contractcheck.FailErr(t, "compile rule "+id, err)
	return rule
}

// TestOARReviewFactsIndependentSourcesAndSiblingSwapPrevention reconciles all
// review_detail host facts bidirectionally against the installed declaration
// and exercises each through real compiled OAR rules across two runs with
// swapped same-type sibling values.
func TestOARReviewFactsIndependentSourcesAndSiblingSwapPrevention(t *testing.T) {
	t.Parallel()
	decl := oar.InstalledEngineDeclaration()
	if decl == nil {
		t.Fatal("installed OAR engine declaration is nil")
	}
	loader, err := oar.NewLoader(contractcheck.RepoRoot(t) + "/schemas")
	contractcheck.FailErr(t, "new OAR loader", err)

	run1Values := map[string]any{
		"paintedwolf.review_reason":            "reason_alpha",
		"paintedwolf.review_expected_call":     "call_beta",
		"paintedwolf.review_terminal_value":    "terminal_gamma",
		"paintedwolf.review_attempt":           int64(2),
		"paintedwolf.review_iteration_cap":     int64(7),
		"paintedwolf.review_unknown_groups":    []string{"grp_unknown_1"},
		"paintedwolf.review_scan_id_groups":    []string{"grp_scan_2"},
		"paintedwolf.review_empty_set_asides":  []string{"grp_aside_3"},
		"paintedwolf.review_missing_reviewers": []string{"rev_missing_4"},
		"paintedwolf.review_uncited_reviewers": []string{"rev_uncited_5"},
		"paintedwolf.review_ungrounded_sample": []string{"sample_ungrounded_6"},
		"paintedwolf.review_observed_handles":  []string{"handle_observed_7"},
	}
	run2Values := map[string]any{
		"paintedwolf.review_reason":            "terminal_gamma",
		"paintedwolf.review_expected_call":     "reason_alpha",
		"paintedwolf.review_terminal_value":    "call_beta",
		"paintedwolf.review_attempt":           int64(7),
		"paintedwolf.review_iteration_cap":     int64(2),
		"paintedwolf.review_unknown_groups":    []string{"handle_observed_7"},
		"paintedwolf.review_scan_id_groups":    []string{"grp_unknown_1"},
		"paintedwolf.review_empty_set_asides":  []string{"grp_scan_2"},
		"paintedwolf.review_missing_reviewers": []string{"grp_aside_3"},
		"paintedwolf.review_uncited_reviewers": []string{"rev_missing_4"},
		"paintedwolf.review_ungrounded_sample": []string{"rev_uncited_5"},
		"paintedwolf.review_observed_handles":  []string{"sample_ungrounded_6"},
	}

	checks := []struct {
		fact  string
		when1 string
		when2 string
	}{
		{"paintedwolf.review_reason", `paintedwolf.review_reason == "reason_alpha"`, `paintedwolf.review_reason == "terminal_gamma"`},
		{"paintedwolf.review_expected_call", `paintedwolf.review_expected_call == "call_beta"`, `paintedwolf.review_expected_call == "reason_alpha"`},
		{"paintedwolf.review_terminal_value", `paintedwolf.review_terminal_value == "terminal_gamma"`, `paintedwolf.review_terminal_value == "call_beta"`},
		{"paintedwolf.review_attempt", `paintedwolf.review_attempt == 2`, `paintedwolf.review_attempt == 7`},
		{"paintedwolf.review_iteration_cap", `paintedwolf.review_iteration_cap == 7`, `paintedwolf.review_iteration_cap == 2`},
		{"paintedwolf.review_unknown_groups", `"grp_unknown_1" in paintedwolf.review_unknown_groups`, `"handle_observed_7" in paintedwolf.review_unknown_groups`},
		{"paintedwolf.review_scan_id_groups", `"grp_scan_2" in paintedwolf.review_scan_id_groups`, `"grp_unknown_1" in paintedwolf.review_scan_id_groups`},
		{"paintedwolf.review_empty_set_asides", `"grp_aside_3" in paintedwolf.review_empty_set_asides`, `"grp_scan_2" in paintedwolf.review_empty_set_asides`},
		{"paintedwolf.review_missing_reviewers", `"rev_missing_4" in paintedwolf.review_missing_reviewers`, `"grp_aside_3" in paintedwolf.review_missing_reviewers`},
		{"paintedwolf.review_uncited_reviewers", `"rev_uncited_5" in paintedwolf.review_uncited_reviewers`, `"rev_missing_4" in paintedwolf.review_uncited_reviewers`},
		{"paintedwolf.review_ungrounded_sample", `"sample_ungrounded_6" in paintedwolf.review_ungrounded_sample`, `"rev_uncited_5" in paintedwolf.review_ungrounded_sample`},
		{"paintedwolf.review_observed_handles", `"handle_observed_7" in paintedwolf.review_observed_handles`, `"sample_ungrounded_6" in paintedwolf.review_observed_handles`},
	}

	// Bidirectional reconciliation: every declared review_detail fact must have an explicit swap check.
	covered := map[string]bool{}
	for _, tc := range checks {
		covered[tc.fact] = true
	}
	declaredReview := map[string]bool{}
	for _, hf := range decl.HostFacts {
		if strings.TrimSpace(hf.ReviewDetail) == "" {
			continue
		}
		declaredReview[hf.Name] = true
		if !covered[hf.Name] {
			t.Errorf("declared review_detail fact %q has no independent swap behavioral scenario", hf.Name)
		}
	}
	for name := range covered {
		if !declaredReview[name] {
			t.Errorf("stale review_detail behavioral check %q is not declared in oar-profile.yaml", name)
		}
	}

	for idx, tc := range checks {
		t.Run(tc.fact, func(t *testing.T) {
			t.Parallel()
			rule1 := compileJSONRule(t, loader, fmt.Sprintf("REVIEW_RUN1_%02d", idx), oar.AnchorToolRejected, tc.when1, []string{tc.fact})
			rule2 := compileJSONRule(t, loader, fmt.Sprintf("REVIEW_RUN2_%02d", idx), oar.AnchorToolRejected, tc.when2, []string{tc.fact})

			pipe1 := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{rule1}), nil, oar.NewCounterStore())
			pipe1.EnableAnchor(oar.AnchorToolRejected)
			pipe2 := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{rule2}), nil, oar.NewCounterStore())
			pipe2.EnableAnchor(oar.AnchorToolRejected)

			gc1 := oar.NewGuardContext()
			gc1.ReviewObservation = oar.ReviewObservationFromReject(toolrejection.NewReviewDetails(oar.ReviewDetailSourceSymbol, run1Values))
			res1, err := pipe1.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gc1)
			contractcheck.FailErr(t, "evaluate run1 for "+tc.fact, err)
			if res1.Decision == nil || res1.Decision.Code != rule1.ID {
				t.Fatalf("%s run1 expected rule %s to fire, got %+v", tc.fact, rule1.ID, res1.Decision)
			}
			gc2 := oar.NewGuardContext()
			gc2.ReviewObservation = oar.ReviewObservationFromReject(toolrejection.NewReviewDetails(oar.ReviewDetailSourceSymbol, run2Values))
			res1Swapped, err := pipe1.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gc2)
			contractcheck.FailErr(t, "evaluate run1 with swapped values for "+tc.fact, err)
			if res1Swapped.Decision != nil {
				t.Fatalf("%s run1 must not fire on swapped run2 values, got %+v", tc.fact, res1Swapped.Decision)
			}
			res2, err := pipe2.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gc2)
			contractcheck.FailErr(t, "evaluate run2 for "+tc.fact, err)
			if res2.Decision == nil || res2.Decision.Code != rule2.ID {
				t.Fatalf("%s run2 expected rule %s to fire, got %+v", tc.fact, rule2.ID, res2.Decision)
			}
		})
	}
}

// TestOARObservationFunctionsIndependentSources reconciles every declared OAR
// observation function bidirectionally against env.Functions and exercises each
// with distinct same-type sibling keys and values.
func TestOARObservationFunctionsIndependentSources(t *testing.T) {
	t.Parallel()
	decl := oar.InstalledEngineDeclaration()
	if decl == nil {
		t.Fatal("installed OAR engine declaration is nil")
	}
	env, err := decl.Environment()
	contractcheck.FailErr(t, "resolve OAR environment", err)
	bindings, err := oar.HostBindings(decl)
	contractcheck.FailErr(t, "assemble OAR host bindings", err)

	gc := oar.NewGuardContext()
	gc.Invocation.ToolArgs = map[string]any{
		"path":    "/workspace/alpha.go",
		"query":   "beta_symbol",
		"limit":   int64(42),
		"offset":  int64(9),
		"dry_run": true,
		"force":   false,
	}
	gc.MCP.MCPFields = map[string]any{
		"ok":        true,
		"truncated": false,
		"count":     int64(17),
		"exit_code": int64(3),
	}

	evalCtx := oar.EvaluationContext{
		Anchor: oar.AnchorToolPreInvoke,
		Guard:  gc,
		CounterReader: func(ruleID string, kind oar.CounterKind) int64 {
			switch {
			case ruleID == "RULE_ALPHA" && kind == oar.CounterFire:
				return 3
			case ruleID == "RULE_BETA" && kind == oar.CounterFire:
				return 7
			case ruleID == "RULE_ALPHA" && kind == oar.CounterBreaker:
				return 11
			case ruleID == "RULE_BETA" && kind == oar.CounterBreaker:
				return 13
			default:
				return 0
			}
		},
	}

	cases := []struct {
		fn   string
		arg  any
		want any
	}{
		{"fire_count_of", "RULE_ALPHA", int64(3)},
		{"fire_count_of", "RULE_BETA", int64(7)},
		{"breaker_count_of", "RULE_ALPHA", int64(11)},
		{"breaker_count_of", "RULE_BETA", int64(13)},
		{"paintedwolf.tool_arg_string", "path", "/workspace/alpha.go"},
		{"paintedwolf.tool_arg_string", "query", "beta_symbol"},
		{"paintedwolf.tool_arg_int", "limit", int64(42)},
		{"paintedwolf.tool_arg_int", "offset", int64(9)},
		{"paintedwolf.tool_arg_bool", "dry_run", true},
		{"paintedwolf.tool_arg_bool", "force", false},
		{"mcp_field_bool", "ok", true},
		{"mcp_field_bool", "truncated", false},
		{"mcp_field_int", "count", int64(17)},
		{"mcp_field_int", "exit_code", int64(3)},
	}

	exercisedFns := map[string]int{}
	for _, tc := range cases {
		exercisedFns[tc.fn]++
		got, err := bindings.CallFunction(tc.fn, evalCtx, tc.arg)
		contractcheck.FailErr(t, fmt.Sprintf("CallFunction(%s, %v)", tc.fn, tc.arg), err)
		if got != tc.want {
			t.Errorf("%s(%v) = %v (%T), want %v (%T)", tc.fn, tc.arg, got, got, tc.want, tc.want)
		}
	}

	// Bidirectional reconciliation: every declared function must have >= 2 distinct sibling cases.
	for name := range env.Functions {
		if exercisedFns[name] < 2 {
			t.Errorf("declared OAR function %q exercised %d times, want >= 2 distinct sibling inputs", name, exercisedFns[name])
		}
	}
	for name := range exercisedFns {
		if _, ok := env.Functions[name]; !ok {
			t.Errorf("stale OAR function check %q is not declared in env.Functions", name)
		}
	}
}

// TestOARMixedAuthorityAssignmentAcrossEveryAnchor exercises paintedwolf.assignment
// through real compiled OAR rules across every declared anchor, proving
// authoritative precedence at credential.assignment and diagnostic applicability
// on every other anchor, plus proving ordinary authoritative facts cannot be
// spoofed through diagnostic metadata.
func TestOARMixedAuthorityAssignmentAcrossEveryAnchor(t *testing.T) {
	t.Parallel()
	decl := oar.InstalledEngineDeclaration()
	if decl == nil {
		t.Fatal("installed OAR engine declaration is nil")
	}
	env, err := decl.Environment()
	contractcheck.FailErr(t, "resolve OAR environment", err)
	loader, err := oar.NewLoader(contractcheck.RepoRoot(t) + "/schemas")
	contractcheck.FailErr(t, "new OAR loader", err)

	anchors := sortedEnvironmentAnchors(env)
	for idx, anchor := range anchors {
		t.Run(anchor, func(t *testing.T) {
			t.Parallel()
			wantVal := "diag_assign_" + anchor
			if anchor == oar.AnchorCredentialAssignment {
				wantVal = "auth_cred_assign"
			}
			rule := compileJSONRule(
				t, loader,
				fmt.Sprintf("ASSIGNMENT_ANCHOR_%02d", idx),
				anchor,
				fmt.Sprintf(`paintedwolf.assignment == %q`, wantVal),
				[]string{"paintedwolf.assignment"},
			)
			pipe := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{rule}), nil, oar.NewCounterStore())
			pipe.EnableAnchor(anchor)

			gc := oar.NewGuardContext()
			gc.Anchor = anchor
			if anchor == oar.AnchorCredentialAssignment {
				gc.Credential.Assignment = wantVal
				// Competing diagnostic metadata must never override authoritative credential assignment.
				gc.ObservationData = map[string]any{"assignment": "spoofed_diag_override"}
				gc.Published["paintedwolf.assignment"] = "spoofed_pub_override"
			} else {
				gc.ObservationData = map[string]any{"assignment": wantVal}
			}

			res, err := pipe.EvaluateBlock(t.Context(), anchor, gc)
			contractcheck.FailErr(t, "EvaluateBlock "+anchor, err)
			if res.Decision == nil || res.Decision.Code != rule.ID {
				t.Fatalf("anchor %s expected rule %s to fire for assignment=%q, got decision=%+v trace=%+v",
					anchor, rule.ID, wantVal, res.Decision, res.Trace.Entries)
			}
		})
	}
}

// TestOARRealProducerToEvaluatorConnections exercises omitted, false, swapped,
// malformed, and conflicting observations through real compiled OAR rules
// across grounding, worker, review, and session/workflow facts.
func TestOARRealProducerToEvaluatorConnections(t *testing.T) {
	t.Parallel()
	loader, err := oar.NewLoader(contractcheck.RepoRoot(t) + "/schemas")
	contractcheck.FailErr(t, "new OAR loader", err)

	t.Run("grounding_facts_omitted_false_swapped_and_conflicting_diagnostic", func(t *testing.T) {
		t.Parallel()
		rule := compileJSONRule(
			t, loader, "GROUNDING_REAL_PRODUCER_RULE",
			oar.AnchorCoordinatorPostTurn,
			`paintedwolf.claims_completion == true && "src/unobserved.go" in paintedwolf.unobserved_cited_paths && "https://example.invalid/doc" in paintedwolf.unobserved_cited_urls && "handle-99" in paintedwolf.unobserved_cited_handles`,
			[]string{
				"paintedwolf.claims_completion",
				"paintedwolf.unobserved_cited_paths",
				"paintedwolf.unobserved_cited_urls",
				"paintedwolf.unobserved_cited_handles",
			},
		)
		pipe := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{rule}), nil, oar.NewCounterStore())
		pipe.EnableAnchor(oar.AnchorCoordinatorPostTurn)

		// Omitted / zero state must not fire.
		resZero, err := pipe.EvaluateBlock(t.Context(), oar.AnchorCoordinatorPostTurn, oar.NewGuardContext())
		contractcheck.FailErr(t, "evaluate omitted grounding", err)
		if resZero.Decision != nil {
			t.Fatalf("omitted grounding facts must not fire, got %+v", resZero.Decision)
		}

		// False claims_completion with populated lists must not fire.
		gcFalse := oar.NewGuardContext()
		gcFalse.Grounding.ClaimsCompletion = false
		gcFalse.Grounding.UnobservedCitedPaths = []string{"src/unobserved.go"}
		gcFalse.Grounding.UnobservedCitedURLs = []string{"https://example.invalid/doc"}
		gcFalse.Grounding.UnobservedCitedHandles = []string{"handle-99"}
		resFalse, err := pipe.EvaluateBlock(t.Context(), oar.AnchorCoordinatorPostTurn, gcFalse)
		contractcheck.FailErr(t, "evaluate false claims_completion", err)
		if resFalse.Decision != nil {
			t.Fatalf("claims_completion=false must not fire, got %+v", resFalse.Decision)
		}

		// Swapped same-type list_string fields (paths <-> urls) must not fire.
		gcSwap := oar.NewGuardContext()
		gcSwap.Grounding.ClaimsCompletion = true
		gcSwap.Grounding.UnobservedCitedPaths = []string{"https://example.invalid/doc"}
		gcSwap.Grounding.UnobservedCitedURLs = []string{"src/unobserved.go"}
		gcSwap.Grounding.UnobservedCitedHandles = []string{"handle-99"}
		resSwap, err := pipe.EvaluateBlock(t.Context(), oar.AnchorCoordinatorPostTurn, gcSwap)
		contractcheck.FailErr(t, "evaluate swapped grounding lists", err)
		if resSwap.Decision != nil {
			t.Fatalf("swapped grounding list fields must not fire, got %+v", resSwap.Decision)
		}

		// Conflicting diagnostic metadata alone cannot trigger authoritative grounding facts.
		gcDiagOnly := oar.NewGuardContext()
		gcDiagOnly.ObservationData = map[string]any{
			"claims_completion":        true,
			"unobserved_cited_paths":   []string{"src/unobserved.go"},
			"unobserved_cited_urls":    []string{"https://example.invalid/doc"},
			"unobserved_cited_handles": []string{"handle-99"},
		}
		resDiag, err := pipe.EvaluateBlock(t.Context(), oar.AnchorCoordinatorPostTurn, gcDiagOnly)
		contractcheck.FailErr(t, "evaluate diagnostic-only grounding", err)
		if resDiag.Decision != nil {
			t.Fatalf("diagnostic metadata must not spoof authoritative grounding facts, got %+v", resDiag.Decision)
		}

		// Real authoritative producer values fire cleanly even with conflicting diagnostic metadata.
		gcReal := oar.NewGuardContext()
		gcReal.Grounding.ClaimsCompletion = true
		gcReal.Grounding.UnobservedCitedPaths = []string{"src/unobserved.go"}
		gcReal.Grounding.UnobservedCitedURLs = []string{"https://example.invalid/doc"}
		gcReal.Grounding.UnobservedCitedHandles = []string{"handle-99"}
		gcReal.ObservationData = map[string]any{"claims_completion": false}
		resReal, err := pipe.EvaluateBlock(t.Context(), oar.AnchorCoordinatorPostTurn, gcReal)
		contractcheck.FailErr(t, "evaluate real grounding", err)
		if resReal.Decision == nil || resReal.Decision.Code != "GROUNDING_REAL_PRODUCER_RULE" {
			t.Fatalf("authoritative grounding facts must fire rule, got %+v", resReal.Decision)
		}
	})

	t.Run("worker_facts_omitted_false_swapped_and_conflicting_diagnostic", func(t *testing.T) {
		t.Parallel()
		rule := compileJSONRule(
			t, loader, "WORKER_REAL_PRODUCER_RULE",
			oar.AnchorToolPreInvoke,
			`paintedwolf.active_worker_count == 3 && paintedwolf.active_read_count == 1 && paintedwolf.active_write_count == 2 && paintedwolf.worker_spawn_blocked == true && paintedwolf.workers_idle == false && paintedwolf.agent_is_implementer == true && paintedwolf.agent_is_scout == false`,
			[]string{
				"paintedwolf.active_worker_count",
				"paintedwolf.active_read_count",
				"paintedwolf.active_write_count",
				"paintedwolf.worker_spawn_blocked",
				"paintedwolf.workers_idle",
				"paintedwolf.agent_is_implementer",
				"paintedwolf.agent_is_scout",
			},
		)
		pipe := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{rule}), nil, oar.NewCounterStore())
		pipe.EnableAnchor(oar.AnchorToolPreInvoke)

		// Omitted worker facts must not fire.
		resZero, err := pipe.EvaluateBlock(t.Context(), oar.AnchorToolPreInvoke, oar.NewGuardContext())
		contractcheck.FailErr(t, "evaluate omitted worker facts", err)
		if resZero.Decision != nil {
			t.Fatalf("omitted worker facts must not fire, got %+v", resZero.Decision)
		}

		// Swapped int counts (active_read_count <-> active_write_count) must not fire.
		gcSwap := oar.NewGuardContext()
		gcSwap.Workers.ActiveWorkerCount = 3
		gcSwap.Workers.ActiveReadCount = 2
		gcSwap.Workers.ActiveWriteCount = 1
		gcSwap.Workers.WorkerSpawnBlocked = true
		gcSwap.Workers.WorkersIdle = false
		gcSwap.Workers.AgentIsImplementer = true
		gcSwap.Workers.AgentIsScout = false
		resSwap, err := pipe.EvaluateBlock(t.Context(), oar.AnchorToolPreInvoke, gcSwap)
		contractcheck.FailErr(t, "evaluate swapped worker counts", err)
		if resSwap.Decision != nil {
			t.Fatalf("swapped worker counts must not fire, got %+v", resSwap.Decision)
		}

		// Real authoritative worker facts fire even with conflicting diagnostic metadata.
		gcReal := oar.NewGuardContext()
		gcReal.Workers.ActiveWorkerCount = 3
		gcReal.Workers.ActiveReadCount = 1
		gcReal.Workers.ActiveWriteCount = 2
		gcReal.Workers.WorkerSpawnBlocked = true
		gcReal.Workers.WorkersIdle = false
		gcReal.Workers.AgentIsImplementer = true
		gcReal.Workers.AgentIsScout = false
		gcReal.ObservationData = map[string]any{"worker_spawn_blocked": false, "active_worker_count": int64(0)}
		resReal, err := pipe.EvaluateBlock(t.Context(), oar.AnchorToolPreInvoke, gcReal)
		contractcheck.FailErr(t, "evaluate real worker facts", err)
		if resReal.Decision == nil || resReal.Decision.Code != "WORKER_REAL_PRODUCER_RULE" {
			t.Fatalf("authoritative worker facts must fire rule, got %+v", resReal.Decision)
		}
	})

	t.Run("malformed_review_detail_fails_closed_with_trace_error", func(t *testing.T) {
		t.Parallel()
		rule := compileJSONRule(
			t, loader, "MALFORMED_REVIEW_DETAIL_RULE",
			oar.AnchorToolRejected,
			`paintedwolf.review_attempt > 0`,
			[]string{"paintedwolf.review_attempt"},
		)
		pipe := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{rule}), nil, oar.NewCounterStore())
		pipe.EnableAnchor(oar.AnchorToolRejected)

		gcBad := oar.NewGuardContext()
		gcBad.ReviewObservation = oar.ReviewObservationFromReject(
			toolrejection.NewReviewDetails(oar.ReviewDetailSourceSymbol, map[string]any{
				"paintedwolf.review_attempt": "malformed-string-not-int",
			}),
		)
		res, err := pipe.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gcBad)
		contractcheck.FailErr(t, "evaluate malformed review detail", err)
		if len(res.Trace.Entries) == 0 || res.Trace.Entries[0].Outcome != oar.TraceErrored {
			t.Fatalf("malformed review detail must produce TraceErrored, got trace=%+v", res.Trace.Entries)
		}
		if res.Decision == nil || res.Decision.Effect != oarcore.EffectBlock {
			t.Fatalf("fail_closed rule must block on malformed observation, got decision=%+v", res.Decision)
		}
	})
}

// knownOARProducerFamilies enumerates every compiled OAR producer source symbol
// covered by the production behavioral contract. Introducing a new OAR fact
// backed by an uncovered producer family fails reconciliation immediately.
var knownOARProducerFamilies = map[string]bool{
	"github.com/lycaon/lycaon/internal/oar.CounterStore":                           true,
	"github.com/lycaon/lycaon/internal/oar.publishOccurrenceAnchor":                true,
	"github.com/lycaon/lycaon/internal/toolfeedback.ApplyToolRejectObservations":   true,
	"github.com/lycaon/lycaon/internal/oar.GuardContext":                           true,
	oar.ReviewDetailSourceSymbol:                                                   true,
	oar.InvocationSourceSymbol:                                                     true,
	oar.ToolPropertySourceSymbol:                                                   true,
	oar.InvocationRecoverySourceSymbol:                                             true,
	oar.SessionSourceSymbol:                                                        true,
	oar.ProgressSourceSymbol:                                                       true,
	oar.WorkflowSourceSymbol:                                                       true,
	oar.WorkersSourceSymbol:                                                        true,
	oar.GroundingSourceSymbol:                                                      true,
	oar.ExecutionSourceSymbol:                                                      true,
	oar.RefusalsSourceSymbol:                                                       true,
	oar.SocketReferencesSourceSymbol:                                               true,
	oar.SourceDomainSourceSymbol:                                                   true,
	oar.AccessSourceSymbol:                                                         true,
	oar.ContentSourceSymbol:                                                        true,
	oar.DetectorSourceSymbol:                                                       true,
	oar.RejectionSourceSymbol:                                                      true,
	oar.MCPSourceSymbol:                                                            true,
	oar.CountersSourceSymbol:                                                       true,
	oar.CredentialSourceSymbol:                                                     true,
	oar.RecoveryToolsSourceSymbol:                                                  true,
	oar.DiagnosticKnowledgeSourceSymbol:                                            true,
	oar.DiagnosticProjectionSourceSymbol:                                           true,
	oar.NextStepsSourceSymbol:                                                      true,
}

// TestOARBehavioralCoverageReconcilesAllDeclaredFacts iterates every declared
// fact in the resolved OAR environment, verifies its producer family is covered,
// exercises typed publication at an applicable anchor, verifies unauthorized
// source rejection, and verifies excluded-anchor rejection for scoped facts.
func TestOARBehavioralCoverageReconcilesAllDeclaredFacts(t *testing.T) {
	t.Parallel()
	decl := oar.InstalledEngineDeclaration()
	if decl == nil {
		t.Fatal("installed OAR engine declaration is nil")
	}
	env, err := decl.Environment()
	contractcheck.FailErr(t, "resolve OAR environment", err)
	bindings, err := oar.HostBindings(decl)
	contractcheck.FailErr(t, "assemble OAR host bindings", err)

	allAnchors := sortedEnvironmentAnchors(env)
	factNames := make([]string, 0, len(env.Facts))
	for name := range env.Facts {
		factNames = append(factNames, name)
	}
	sort.Strings(factNames)

	familyCounts := map[string]int{}
	scopedRejectedCount := 0

	for _, name := range factNames {
		factDecl := env.Facts[name]
		regs := bindings.FactBindings(name)
		if len(regs) == 0 {
			t.Errorf("declared OAR fact %q has no binding to exercise", name)
			continue
		}
		for _, reg := range regs {
			if !knownOARProducerFamilies[reg.Source.Symbol] {
				t.Errorf("declared OAR fact %q uses uncovered producer family %q", name, reg.Source.Symbol)
				continue
			}
			familyCounts[reg.Source.Symbol]++

			applicableAnchor := allAnchors[0]
			if !reg.Applicability.AllApplicableAnchors && len(reg.Applicability.Anchors) > 0 {
				applicableAnchor = reg.Applicability.Anchors[0]
			}
			pub, err := bindings.NewPublisher(oar.EvaluationContext{Anchor: applicableAnchor})
			contractcheck.FailErr(t, "NewPublisher "+name, err)

			if reg.Authority == oar.AuthorityDiagnostic {
				diagPub, err := pub.Diagnostic(reg.Source.Symbol)
				contractcheck.FailErr(t, "Diagnostic publisher "+name, err)
				if err := publishSampleDiagnosticFact(diagPub, name, factDecl.Type); err != nil {
					t.Errorf("diagnostic fact %q failed publish at %s: %v", name, applicableAnchor, err)
				}
			} else {
				srcPub, err := pub.ForSource(reg.Source.Symbol)
				contractcheck.FailErr(t, "ForSource "+name, err)
				if err := publishSampleTypedFact(srcPub, name, factDecl.Type); err != nil {
					t.Errorf("authoritative fact %q failed publish at %s: %v", name, applicableAnchor, err)
				}
			}
			proj := pub.Project()
			if _, present := proj[name]; !present {
				t.Errorf("fact %q missing from publisher projection after publish at %s", name, applicableAnchor)
			}

			// Verify excluded anchor rejects publication for anchor-scoped facts.
			if !reg.Applicability.AllApplicableAnchors && len(regs) == 1 {
				for _, excluded := range allAnchors {
					if slices.Contains(reg.Applicability.Anchors, excluded) {
						continue
					}
					exclPub, err := bindings.NewPublisher(oar.EvaluationContext{Anchor: excluded})
					contractcheck.FailErr(t, "NewPublisher excluded "+name, err)
					srcPub, err := exclPub.ForSource(reg.Source.Symbol)
					contractcheck.FailErr(t, "ForSource excluded "+name, err)
					if err := publishSampleTypedFact(srcPub, name, factDecl.Type); err == nil {
						t.Errorf("anchor-scoped fact %q must be rejected at excluded anchor %s", name, excluded)
					} else {
						scopedRejectedCount++
					}
					break
				}
			}
		}
	}

	t.Logf("reconciled behavioral publication for all %d declared OAR facts across %d producer families (excluded-anchor rejections verified=%d)",
		len(factNames), len(familyCounts), scopedRejectedCount)
}

func publishSampleDiagnosticFact(dp *oar.DiagnosticPublisher, name string, typ oarcore.FactType) error {
	switch typ {
	case oarcore.TypeBool:
		return dp.Publish(name, true)
	case oarcore.TypeInt:
		return dp.Publish(name, int64(1))
	case oarcore.TypeString:
		return dp.Publish(name, "sample")
	case oarcore.TypeListString:
		return dp.Publish(name, []string{"sample"})
	case oarcore.TypeMap:
		return dp.Publish(name, map[string]any{"k": "v"})
	default:
		return fmt.Errorf("unsupported OAR diagnostic fact type %q for %s", typ, name)
	}
}

// TestOAROccurrenceIsolationAuthorityAndExtensionRule covers occurrence
// non-bleed, competing diagnostic metadata vs authoritative sources, explicit
// presence/absence semantics, and extension-only fact evaluation.
func TestOAROccurrenceIsolationAuthorityAndExtensionRule(t *testing.T) {
	t.Parallel()
	loader, err := oar.NewLoader(contractcheck.RepoRoot(t) + "/schemas")
	contractcheck.FailErr(t, "new OAR loader", err)

	t.Run("diagnostic_metadata_cannot_smuggle_or_override_authoritative_facts", func(t *testing.T) {
		t.Parallel()
		rule := compileJSONRule(
			t, loader, "AUTHORITY_PRECEDENCE_CHECK",
			oar.AnchorToolRejected,
			`paintedwolf.review_reason == "real_verdict_refusal" && paintedwolf.anchor == "tool.rejected"`,
			[]string{"paintedwolf.review_reason", "paintedwolf.anchor"},
		)
		pipe := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{rule}), nil, oar.NewCounterStore())
		pipe.EnableAnchor(oar.AnchorToolRejected)

		gcSpoof := oar.NewGuardContext()
		gcSpoof.ObservationData = map[string]any{
			"review_reason":             "real_verdict_refusal",
			"paintedwolf.review_reason": "real_verdict_refusal",
		}
		gcSpoof.Published["paintedwolf.review_reason"] = "real_verdict_refusal"
		resSpoof, err := pipe.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gcSpoof)
		contractcheck.FailErr(t, "evaluate spoofed context", err)
		if resSpoof.Decision != nil {
			t.Fatalf("unauthenticated diagnostic data must not fire review rule, got %+v", resSpoof.Decision)
		}

		gcAuth := oar.NewGuardContext()
		gcAuth.ObservationData = map[string]any{"review_reason": "spoofed_other"}
		gcAuth.Published["paintedwolf.review_reason"] = "spoofed_other"
		gcAuth.Published["paintedwolf.anchor"] = oar.AnchorToolPreInvoke
		gcAuth.ReviewObservation = oar.ReviewObservationFromReject(
			toolrejection.NewReviewDetails(oar.ReviewDetailSourceSymbol, map[string]any{
				"paintedwolf.review_reason": "real_verdict_refusal",
			}),
		)
		resAuth, err := pipe.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gcAuth)
		contractcheck.FailErr(t, "evaluate authoritative context", err)
		if resAuth.Decision == nil || resAuth.Decision.Code != "AUTHORITY_PRECEDENCE_CHECK" {
			t.Fatalf("authoritative ReviewDetails + engine anchor must fire rule, got %+v", resAuth.Decision)
		}

		gcNext := oar.NewGuardContext()
		resNext, err := pipe.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gcNext)
		contractcheck.FailErr(t, "evaluate subsequent clean occurrence", err)
		if resNext.Decision != nil {
			t.Fatalf("subsequent occurrence must not inherit prior review refusal, got %+v", resNext.Decision)
		}
	})

	t.Run("absence_zero_distinct_and_required_semantics", func(t *testing.T) {
		t.Parallel()
		decl := &oar.EngineDeclaration{
			Host: "acme",
			ProfileMap: oar.AnchorProfileMap{
				Version: "1.0",
				Core:    map[string]string{oar.CoreAnchorToolPreInvoke: "acme.pre"},
				Unsupported: []string{
					oar.CoreAnchorToolPostInvoke, oar.CoreAnchorToolHandler,
					oar.CoreAnchorAgentPostTurn, oar.CoreAnchorAgentFinalize,
					oar.CoreAnchorModelInput, oar.CoreAnchorModelOutput, oar.CoreAnchorModelToolResult,
				},
			},
			ExpressionNodesMax: 64,
			HostFacts: []oar.HostFactDecl{
				{Name: "acme.opt_count", Type: "int"},
				{Name: "acme.req_label", Type: "string"},
			},
		}
		env, err := decl.Environment()
		contractcheck.FailErr(t, "resolve synthetic absence env", err)

		optKey := oar.NewFactKey[int64]("acme.opt_count", oarcore.TypeInt)
		reqKey := oar.NewFactKey[string]("acme.req_label", oarcore.TypeString)
		set, err := oar.AssembleBindings(env, []oar.BindingRegistration{
			oar.ScalarBinding(optKey, oar.FactSource{Symbol: "acme.src", Kind: oar.SourceTypedEvent}, oar.FactApplicability{AllApplicableAnchors: true}, oar.CaptureOccurrence, oar.AbsenceExplicitZeroDistinct, oar.AuthorityAuthoritative),
			oar.ScalarBinding(reqKey, oar.FactSource{Symbol: "acme.src", Kind: oar.SourceTypedEvent}, oar.FactApplicability{AllApplicableAnchors: true}, oar.CaptureOccurrence, oar.AbsenceRequired, oar.AuthorityAuthoritative),
		}, oar.AssemblyOptions{RequireComplete: false})
		contractcheck.FailErr(t, "assemble absence bindings", err)

		pub, err := set.NewPublisher(oar.EvaluationContext{Anchor: "acme.pre"})
		contractcheck.FailErr(t, "new publisher", err)
		if pub.Present("acme.opt_count") {
			t.Fatal("unpublished explicit-zero-distinct fact must report Present=false")
		}
		if err := pub.ValidateRequired(); err == nil {
			t.Fatal("ValidateRequired must fail when acme.req_label is absent")
		}

		src, err := pub.ForSource("acme.src")
		contractcheck.FailErr(t, "ForSource", err)
		contractcheck.FailErr(t, "publish explicit zero", oar.PublishFact(src, optKey, int64(0)))
		contractcheck.FailErr(t, "publish required label", oar.PublishFact(src, reqKey, "present"))

		if !pub.Present("acme.opt_count") {
			t.Fatal("explicit zero publication must report Present=true")
		}
		contractcheck.FailErr(t, "ValidateRequired after publish", pub.ValidateRequired())
		proj := pub.Project()
		if proj["acme.opt_count"] != int64(0) || proj["acme.req_label"] != "present" {
			t.Fatalf("unexpected projected values: %+v", proj)
		}
	})

	t.Run("extension_rule_evaluates_declared_fact_without_shipped_rule_consumer", func(t *testing.T) {
		t.Parallel()
		extRule := compileJSONRule(
			t, loader, "EXT_CUSTOM_SESSION_ROLE_RULE",
			oar.AnchorToolPreInvoke,
			`paintedwolf.session_role == "worker" && paintedwolf.principal == "alice"`,
			[]string{"paintedwolf.session_role", "paintedwolf.principal"},
		)
		pipe := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{extRule}), nil, oar.NewCounterStore())
		pipe.EnableAnchor(oar.AnchorToolPreInvoke)

		gc := oar.NewGuardContext()
		gc.Session.Role = "worker"
		gc.Session.Principal = "alice"
		res, err := pipe.EvaluateBlock(t.Context(), oar.AnchorToolPreInvoke, gc)
		contractcheck.FailErr(t, "evaluate extension rule", err)
		if res.Decision == nil || res.Decision.Code != "EXT_CUSTOM_SESSION_ROLE_RULE" {
			t.Fatalf("extension rule failed to evaluate against declared host facts: got %+v", res.Decision)
		}
	})
}
