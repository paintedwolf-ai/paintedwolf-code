package review

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	anchortestsetup "github.com/lycaon/lycaon/internal/testsetup/anchor"
	"github.com/lycaon/lycaon/internal/testutil"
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
	testutil.FailErr(t, "marshal rule "+id, err)
	rule, err := loader.LoadRuleJSON(raw)
	testutil.FailErr(t, "compile rule "+id, err)
	return rule
}

// TestOARReviewFactsIndependentSourcesAndSiblingSwapPrevention reconciles all
// review_detail host facts bidirectionally against the installed declaration
// and exercises each through real compiled OAR rules across two runs with
// swapped same-type sibling values.
func TestOARReviewFactsIndependentSourcesAndSiblingSwapPrevention(t *testing.T) {
	t.Parallel()
	anchortestsetup.Install()
	decl := oar.InstalledEngineDeclaration()
	if decl == nil {
		t.Fatal("installed OAR engine declaration is nil")
	}
	loader, err := oar.NewLoader(testutil.CheckoutRoot(t) + "/schemas")
	testutil.FailErr(t, "new OAR loader", err)

	run1Values := map[string]any{
		"reason":            "reason_alpha",
		"expected_call":     "call_beta",
		"terminal_value":    "terminal_gamma",
		"attempt":           2,
		"iteration_cap":     7,
		"unknown_groups":    []string{"grp_unknown_1"},
		"scan_id_groups":    []string{"grp_scan_2"},
		"empty_set_asides":  []string{"grp_aside_3"},
		"missing_reviewers": []string{"rev_missing_4"},
		"uncited_reviewers": []string{"rev_uncited_5"},
		"ungrounded_sample": []string{"sample_ungrounded_6"},
		"observed_handles":  []string{"handle_observed_7"},
	}
	run2Values := map[string]any{
		"reason":            "terminal_gamma",
		"expected_call":     "reason_alpha",
		"terminal_value":    "call_beta",
		"attempt":           7,
		"iteration_cap":     2,
		"unknown_groups":    []string{"handle_observed_7"},
		"scan_id_groups":    []string{"grp_unknown_1"},
		"empty_set_asides":  []string{"grp_scan_2"},
		"missing_reviewers": []string{"grp_aside_3"},
		"uncited_reviewers": []string{"rev_missing_4"},
		"ungrounded_sample": []string{"rev_uncited_5"},
		"observed_handles":  []string{"sample_ungrounded_6"},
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
			details1, err := projectReviewDetails(run1Values)
			testutil.FailErr(t, "project review", err)
			gc1.ReviewObservation = details1
			res1, err := pipe1.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gc1)
			testutil.FailErr(t, "evaluate run1 for "+tc.fact, err)
			if res1.Decision == nil || res1.Decision.Rule != rule1.Qualified() {
				t.Fatalf("%s run1 expected rule %s to fire, got %+v", tc.fact, rule1.ID, res1.Decision)
			}
			gc2 := oar.NewGuardContext()
			details2, err := projectReviewDetails(run2Values)
			testutil.FailErr(t, "project review", err)
			gc2.ReviewObservation = details2
			res1Swapped, err := pipe1.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gc2)
			testutil.FailErr(t, "evaluate run1 with swapped values for "+tc.fact, err)
			if res1Swapped.Decision != nil {
				t.Fatalf("%s run1 must not fire on swapped run2 values, got %+v", tc.fact, res1Swapped.Decision)
			}
			res2, err := pipe2.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gc2)
			testutil.FailErr(t, "evaluate run2 for "+tc.fact, err)
			if res2.Decision == nil || res2.Decision.Rule != rule2.Qualified() {
				t.Fatalf("%s run2 expected rule %s to fire, got %+v", tc.fact, rule2.ID, res2.Decision)
			}
		})
	}
}

func TestReviewObservationIsolation(t *testing.T) {
	t.Parallel()
	anchortestsetup.Install()
	loader, err := oar.NewLoader(testutil.CheckoutRoot(t) + "/schemas")
	testutil.FailErr(t, "new OAR loader", err)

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
		testutil.FailErr(t, "evaluate spoofed context", err)
		if resSpoof.Decision != nil {
			t.Fatalf("unauthenticated diagnostic data must not fire review rule, got %+v", resSpoof.Decision)
		}

		gcAuth := oar.NewGuardContext()
		gcAuth.ObservationData = map[string]any{"review_reason": "spoofed_other"}
		gcAuth.Published["paintedwolf.review_reason"] = "spoofed_other"
		gcAuth.Published["paintedwolf.anchor"] = oar.AnchorToolPreInvoke
		gcAuth.ReviewObservation, err = projectReviewDetails(map[string]any{"reason": "real_verdict_refusal"})
		testutil.FailErr(t, "project authorized review", err)
		resAuth, err := pipe.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gcAuth)
		testutil.FailErr(t, "evaluate authoritative context", err)
		if resAuth.Decision == nil || resAuth.Decision.Rule != rule.Qualified() {
			t.Fatalf("authoritative ReviewDetails + engine anchor must fire rule, got %+v", resAuth.Decision)
		}

		gcNext := oar.NewGuardContext()
		resNext, err := pipe.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gcNext)
		testutil.FailErr(t, "evaluate subsequent clean occurrence", err)
		if resNext.Decision != nil {
			t.Fatalf("subsequent occurrence must not inherit prior review refusal, got %+v", resNext.Decision)
		}
	})

}

func TestReviewDetailTypeMismatchCannotMintObservation(t *testing.T) {
	anchortestsetup.Install()
	for _, fact := range oar.InstalledEngineDeclaration().HostFacts {
		if fact.ReviewDetail == "" {
			continue
		}
		got, err := projectReviewDetails(map[string]any{fact.ReviewDetail: struct{}{}})
		if err == nil || got != nil {
			t.Errorf("%s accepted a malformed value: %+v, %v", fact.Name, got, err)
		}
	}
}
