package hostfacts

import (
	"encoding/json"
	"fmt"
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

// TestOARReviewFactsIndependentSourcesAndSiblingSwapPrevention verifies all 12
// review_detail host facts through real compiled OAR rules across two runs with
// distinct, swapped same-type sibling values so swapping any two string, int,
// or list_string review facts fails immediately.
func TestOARReviewFactsIndependentSourcesAndSiblingSwapPrevention(t *testing.T) {
	t.Parallel()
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
			// Swapped run2 values must NOT fire rule1.
			gc2 := oar.NewGuardContext()
			gc2.ReviewObservation = oar.ReviewObservationFromReject(toolrejection.NewReviewDetails(oar.ReviewDetailSourceSymbol, run2Values))
			res1Swapped, err := pipe1.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gc2)
			contractcheck.FailErr(t, "evaluate run1 with swapped values for "+tc.fact, err)
			if res1Swapped.Decision != nil {
				t.Fatalf("%s run1 must not fire on swapped run2 values, got %+v", tc.fact, res1Swapped.Decision)
			}
			// Swapped run2 values MUST fire rule2.
			res2, err := pipe2.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gc2)
			contractcheck.FailErr(t, "evaluate run2 for "+tc.fact, err)
			if res2.Decision == nil || res2.Decision.Code != rule2.ID {
				t.Fatalf("%s run2 expected rule %s to fire, got %+v", tc.fact, rule2.ID, res2.Decision)
			}
		})
	}
}

// TestOARObservationFunctionsIndependentSources exercises all 7 declared OAR
// observation functions with distinct same-type sibling keys and values.
func TestOARObservationFunctionsIndependentSources(t *testing.T) {
	t.Parallel()
	decl := oar.InstalledEngineDeclaration()
	if decl == nil {
		t.Fatal("installed OAR engine declaration is nil")
	}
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
	for _, tc := range cases {
		got, err := bindings.CallFunction(tc.fn, evalCtx, tc.arg)
		contractcheck.FailErr(t, fmt.Sprintf("CallFunction(%s, %v)", tc.fn, tc.arg), err)
		if got != tc.want {
			t.Errorf("%s(%v) = %v (%T), want %v (%T)", tc.fn, tc.arg, got, got, tc.want, tc.want)
		}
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

		// Spoofed diagnostic/published data alone must NOT fire.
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

		// Authoritative ReviewDetails beats conflicting diagnostic metadata.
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

		// Subsequent occurrence on the same pipeline without ReviewDetails must NOT inherit prior review state.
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
		// Compile a custom extension rule reading a declared host fact independently
		// of whether any shipped policy rule references it.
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
