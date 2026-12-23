package hostfacts

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// TestOARDiagnosticKnowledgeAndProjectionProducerToEvaluator exercises the real
// oarcopy.PublishDiagnosticKnowledge and oarcopy.FactsFromData producers
// through compiled OAR rules over distinct same-typed sibling observations.
func TestOARDiagnosticKnowledgeAndProjectionProducerToEvaluator(t *testing.T) {
	t.Parallel()
	loader, err := oar.NewLoader(contractcheck.RepoRoot(t) + "/schemas")
	contractcheck.FailErr(t, "new OAR loader", err)

	t.Run("diagnostic_knowledge_six_bool_siblings_perturb_independently", func(t *testing.T) {
		t.Parallel()
		type diagKnowledgeCase struct {
			name string
			data map[string]any
			want map[string]bool
		}
		allFalse := func(overrides ...string) map[string]bool {
			m := map[string]bool{
				"paintedwolf.revision_change_observed": false,
				"paintedwolf.limit_observation_known":  false,
				"paintedwolf.glob_limit_known":         false,
				"paintedwolf.background_limit_known":   false,
				"paintedwolf.awaited_capacity_known":   false,
				"paintedwolf.failure_count_known":      false,
			}
			for _, k := range overrides {
				m[k] = true
			}
			return m
		}
		cases := []diagKnowledgeCase{
			{
				name: "baseline_all_false",
				data: map[string]any{"unrelated": "ignored"},
				want: allFalse(),
			},
			{
				name: "only_revision_change_observed",
				data: map[string]any{"expected_revision": "rev-a", "observed_revision": "rev-b"},
				want: allFalse("paintedwolf.revision_change_observed"),
			},
			{
				name: "only_limit_observation_known",
				data: map[string]any{"maximum": 10, "observed": 12},
				want: allFalse("paintedwolf.limit_observation_known"),
			},
			{
				name: "only_glob_limit_known",
				data: map[string]any{"max": "64"},
				want: allFalse("paintedwolf.glob_limit_known"),
			},
			{
				name: "only_background_limit_known",
				data: map[string]any{"background_limit": 4},
				want: allFalse("paintedwolf.background_limit_known"),
			},
			{
				name: "only_failure_count_known",
				data: map[string]any{"count": 3},
				want: allFalse("paintedwolf.failure_count_known"),
			},
			{
				name: "awaited_capacity_and_failure_count_known",
				data: map[string]any{"count": 2, "max_awaited": 5},
				want: allFalse("paintedwolf.awaited_capacity_known", "paintedwolf.failure_count_known"),
			},
		}

		for idx, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				when := fmt.Sprintf(
					`paintedwolf.revision_change_observed == %v && paintedwolf.limit_observation_known == %v && paintedwolf.glob_limit_known == %v && paintedwolf.background_limit_known == %v && paintedwolf.awaited_capacity_known == %v && paintedwolf.failure_count_known == %v`,
					tc.want["paintedwolf.revision_change_observed"],
					tc.want["paintedwolf.limit_observation_known"],
					tc.want["paintedwolf.glob_limit_known"],
					tc.want["paintedwolf.background_limit_known"],
					tc.want["paintedwolf.awaited_capacity_known"],
					tc.want["paintedwolf.failure_count_known"],
				)
				rule := compileJSONRule(
					t, loader, fmt.Sprintf("DIAG_KNOWLEDGE_%02d", idx),
					oar.AnchorToolRejected, when,
					[]string{
						"paintedwolf.revision_change_observed",
						"paintedwolf.limit_observation_known",
						"paintedwolf.glob_limit_known",
						"paintedwolf.background_limit_known",
						"paintedwolf.awaited_capacity_known",
						"paintedwolf.failure_count_known",
					},
				)
				pipe := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{rule}), nil, oar.NewCounterStore())
				pipe.EnableAnchor(oar.AnchorToolRejected)

				gc := oar.NewGuardContext()
				gc.ObservationData = tc.data
				res, err := pipe.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gc)
				contractcheck.FailErr(t, "EvaluateBlock "+tc.name, err)
				if res.Decision == nil || res.Decision.Rule != rule.Qualified() {
					t.Fatalf("%s: expected rule %s to fire, got %+v", tc.name, rule.Qualified(), res.Decision)
				}
			})
		}
	})

	t.Run("diagnostic_projection_same_type_siblings_resist_swap", func(t *testing.T) {
		t.Parallel()
		rule := compileJSONRule(
			t, loader, "DIAG_PROJECTION_SIBLINGS",
			oar.AnchorToolRejected,
			`paintedwolf.native_command == "git status" && paintedwolf.expected_form == "git_status_form" && paintedwolf.source_line == 14 && paintedwolf.source_column == 27 && paintedwolf.parser_unclosed_quote == true && paintedwolf.parser_unclosed_heredoc == false`,
			[]string{
				"paintedwolf.native_command",
				"paintedwolf.expected_form",
				"paintedwolf.source_line",
				"paintedwolf.source_column",
				"paintedwolf.parser_unclosed_quote",
				"paintedwolf.parser_unclosed_heredoc",
			},
		)
		pipe := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{rule}), nil, oar.NewCounterStore())
		pipe.EnableAnchor(oar.AnchorToolRejected)

		gcMatch := oar.NewGuardContext()
		gcMatch.ObservationData = map[string]any{
			"native_command":          "git status",
			"expected_form":           "git_status_form",
			"source_line":             int64(14),
			"source_column":           int64(27),
			"parser_unclosed_quote":   true,
			"parser_unclosed_heredoc": false,
		}
		resMatch, err := pipe.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gcMatch)
		contractcheck.FailErr(t, "evaluate matching diagnostic projection", err)
		if resMatch.Decision == nil || resMatch.Decision.Rule != rule.Qualified() {
			t.Fatalf("expected diagnostic projection rule to fire, got %+v", resMatch.Decision)
		}

		// Swapping same-type siblings (string, int, or bool) must not fire the rule.
		swaps := []struct {
			name string
			data map[string]any
		}{
			{
				name: "swapped_strings",
				data: map[string]any{
					"native_command": "git_status_form", "expected_form": "git status",
					"source_line": int64(14), "source_column": int64(27),
					"parser_unclosed_quote": true, "parser_unclosed_heredoc": false,
				},
			},
			{
				name: "swapped_ints",
				data: map[string]any{
					"native_command": "git status", "expected_form": "git_status_form",
					"source_line": int64(27), "source_column": int64(14),
					"parser_unclosed_quote": true, "parser_unclosed_heredoc": false,
				},
			},
			{
				name: "swapped_bools",
				data: map[string]any{
					"native_command": "git status", "expected_form": "git_status_form",
					"source_line": int64(14), "source_column": int64(27),
					"parser_unclosed_quote": false, "parser_unclosed_heredoc": true,
				},
			},
		}
		for _, sw := range swaps {
			gcSwap := oar.NewGuardContext()
			gcSwap.ObservationData = sw.data
			resSwap, err := pipe.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gcSwap)
			contractcheck.FailErr(t, "evaluate "+sw.name, err)
			if resSwap.Decision != nil {
				t.Fatalf("%s must not fire diagnostic projection rule, got %+v", sw.name, resSwap.Decision)
			}
		}
	})
}

type stubScoreDetector struct {
	name     string
	findings []oar.Finding
}

func (d stubScoreDetector) Name() string { return d.name }
func (d stubScoreDetector) Inspect(*oar.GuardContext) ([]oar.Finding, error) {
	return d.findings, nil
}

// TestOARAccessAndContentProducerToEvaluator exercises real Access, Content
// (SetContentObservation / SetContentSegments), and Detector producers through
// compiled OAR rules with distinct same-typed siblings.
func TestOARAccessAndContentProducerToEvaluator(t *testing.T) {
	t.Parallel()
	loader, err := oar.NewLoader(contractcheck.RepoRoot(t) + "/schemas")
	contractcheck.FailErr(t, "new OAR loader", err)

	t.Run("access_path_outside_scope_tracks_invoked_tool_and_denials", func(t *testing.T) {
		t.Parallel()
		rule := compileJSONRule(
			t, loader, "ACCESS_PRODUCER_RULE",
			oar.AnchorToolPreInvoke,
			`path_outside_scope == true && "docker_socket" in paintedwolf.action_host_resource_denials`,
			[]string{"path_outside_scope", "paintedwolf.action_host_resource_denials"},
		)
		pipe := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{rule}), nil, oar.NewCounterStore())
		pipe.EnableAnchor(oar.AnchorToolPreInvoke)

		gcOutside := oar.NewGuardContext()
		gcOutside.Invocation.Tool = "read"
		gcOutside.Access.PathOutsideScopeByTool = map[string]bool{"read": true, "write": false}
		gcOutside.Access.ActionHostResourceDenials = []string{"docker_socket"}
		resOut, err := pipe.EvaluateBlock(t.Context(), oar.AnchorToolPreInvoke, gcOutside)
		contractcheck.FailErr(t, "evaluate outside-scope tool", err)
		if resOut.Decision == nil || resOut.Decision.Rule != rule.Qualified() {
			t.Fatalf("expected access rule to fire for read, got %+v", resOut.Decision)
		}

		gcInside := oar.NewGuardContext()
		gcInside.Invocation.Tool = "write"
		gcInside.Access.PathOutsideScopeByTool = map[string]bool{"read": true, "write": false}
		gcInside.Access.ActionHostResourceDenials = []string{"docker_socket"}
		resIn, err := pipe.EvaluateBlock(t.Context(), oar.AnchorToolPreInvoke, gcInside)
		contractcheck.FailErr(t, "evaluate inside-scope tool", err)
		if resIn.Decision != nil {
			t.Fatalf("access rule must not fire when invoked tool is inside scope, got %+v", resIn.Decision)
		}
	})

	t.Run("content_segments_and_tool_call_diagnostic_siblings", func(t *testing.T) {
		t.Parallel()
		rule := compileJSONRule(
			t, loader, "CONTENT_PRODUCER_RULE",
			oar.CoreAnchorModelInput,
			fmt.Sprintf(`"role_alpha" in paintedwolf.content_roles && "origin_beta" in paintedwolf.content_origins && %q in paintedwolf.content_authorities && %q in paintedwolf.content_authorities && %q in paintedwolf.content_trust_tiers && "source_delta" in paintedwolf.content_sources && paintedwolf.content_segment_count == 2 && paintedwolf.content_length == 19 && paintedwolf.content_contains_untrusted == true && paintedwolf.json_unescaped_newline == true && paintedwolf.json_unexpected_end == false && paintedwolf.json_invalid_escape == false`, api.ContentAuthorityUser, api.ContentAuthorityNone, api.ContentTrustTierUntrusted),
			[]string{
				"paintedwolf.content_roles",
				"paintedwolf.content_origins",
				"paintedwolf.content_authorities",
				"paintedwolf.content_trust_tiers",
				"paintedwolf.content_sources",
				"paintedwolf.content_segment_count",
				"paintedwolf.content_length",
				"paintedwolf.content_contains_untrusted",
				"paintedwolf.json_unescaped_newline",
				"paintedwolf.json_unexpected_end",
				"paintedwolf.json_invalid_escape",
			},
		)
		pipe := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{rule}), nil, oar.NewCounterStore())
		pipe.EnableAnchor(oar.AnchorContentInput)

		gc := oar.NewGuardContext()
		gc.SetContentObservation(oar.ContentObservation{
			Segments: []oar.ContentSegment{
				{Content: "hello-world", Role: "role_alpha", Origin: "origin_beta", Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierUntrusted, Source: "source_delta"},
				{Content: "segment", Role: "role_other", Origin: "origin_other", Authority: "undeclared", TrustTier: api.ContentTrustTierTrusted, Source: "source_other"},
			},
			ToolCallUnparsed:   true,
			ToolCallDiagnostic: failure.ToolCallJSONDiagnosticUnescapedNewline,
		})
		res, err := pipe.EvaluateBlock(t.Context(), oar.AnchorContentInput, gc)
		contractcheck.FailErr(t, "evaluate real content observation", err)
		if res.Decision == nil || res.Decision.Rule != rule.Qualified() {
			t.Fatalf("expected content observation rule to fire, got %+v", res.Decision)
		}

		// Swapping ToolCallDiagnostic to sibling "unexpected_end" must not fire.
		gcSwapDiag := oar.NewGuardContext()
		gcSwapDiag.SetContentObservation(oar.ContentObservation{
			Segments: []oar.ContentSegment{
				{Content: "hello-world", Role: "role_alpha", Origin: "origin_beta", Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierUntrusted, Source: "source_delta"},
				{Content: "segment", Role: "role_other", Origin: "origin_other", Authority: "undeclared", TrustTier: api.ContentTrustTierTrusted, Source: "source_other"},
			},
			ToolCallUnparsed:   true,
			ToolCallDiagnostic: failure.ToolCallJSONDiagnosticUnexpectedEnd,
		})
		resSwap, err := pipe.EvaluateBlock(t.Context(), oar.AnchorContentInput, gcSwapDiag)
		contractcheck.FailErr(t, "evaluate swapped tool call diagnostic", err)
		if resSwap.Decision != nil {
			t.Fatalf("swapped ToolCallDiagnostic must not fire rule, got %+v", resSwap.Decision)
		}
	})

	t.Run("detector_double_and_list_map_siblings_resist_swap", func(t *testing.T) {
		t.Parallel()
		rule := compileJSONRule(
			t, loader, "DETECTOR_SIBLINGS_RULE",
			oar.CoreAnchorModelInput,
			`prompt_injection_score > 0.75 && jailbreak_score < 0.25 && size(pii_entities) == 1 && size(secret_matches) == 0`,
			[]string{"prompt_injection_score", "jailbreak_score", "pii_entities", "secret_matches"},
		)
		reg := oar.NewDetectorRegistry()
		reg.Register(stubScoreDetector{
			name: "contract-stub",
			findings: []oar.Finding{
				{Fact: "prompt_injection_score", Value: 0.88},
				{Fact: "jailbreak_score", Value: 0.12},
				{Fact: "pii_entities", Value: []map[string]any{{"kind": "email"}}},
				{Fact: "secret_matches", Value: []map[string]any{}},
			},
		})
		pipe := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{rule}), nil, oar.NewCounterStore())
		pipe.SetDetectors(reg)
		pipe.EnableAnchor(oar.AnchorContentInput)

		gc := oar.NewGuardContext()
		gc.Content.PromptInjectionScore = 0.88
		gc.Content.JailbreakScore = 0.12
		gc.Content.PIIEntities = []any{map[string]any{"kind": "email"}}
		gc.Content.SecretMatches = []any{}
		res, err := pipe.EvaluateBlock(t.Context(), oar.AnchorContentInput, gc)
		contractcheck.FailErr(t, "evaluate detector siblings", err)
		if res.Decision == nil || res.Decision.Rule != rule.Qualified() {
			t.Fatalf("expected detector sibling rule to fire, got %+v", res.Decision)
		}

		// Swapping prompt_injection_score <-> jailbreak_score must not fire.
		gcSwap := oar.NewGuardContext()
		gcSwap.Content.PromptInjectionScore = 0.12
		gcSwap.Content.JailbreakScore = 0.88
		gcSwap.Content.PIIEntities = []any{map[string]any{"kind": "email"}}
		gcSwap.Content.SecretMatches = []any{}
		resSwap, err := pipe.EvaluateBlock(t.Context(), oar.AnchorContentInput, gcSwap)
		contractcheck.FailErr(t, "evaluate swapped detector scores", err)
		if resSwap.Decision != nil {
			t.Fatalf("swapped detector scores must not fire rule, got %+v", resSwap.Decision)
		}
	})
}

// TestOARCountersProducerToEvaluator exercises both host ledger CountersFacts
// (4 distinct same-typed int siblings + string sibling) and live CounterStore
// progression across consecutive occurrences through compiled OAR rules.
func TestOARCountersProducerToEvaluator(t *testing.T) {
	t.Parallel()
	loader, err := oar.NewLoader(contractcheck.RepoRoot(t) + "/schemas")
	contractcheck.FailErr(t, "new OAR loader", err)

	t.Run("host_counter_int_siblings_resist_swap", func(t *testing.T) {
		t.Parallel()
		rule := compileJSONRule(
			t, loader, "HOST_COUNTERS_SIBLINGS",
			oar.AnchorToolRejected,
			`paintedwolf.repeated_rejection_code == "TOOL_LOOP" && paintedwolf.repeat_count == 2 && paintedwolf.fruitless_search_run == 3 && paintedwolf.code_reject_responses == 5 && paintedwolf.deferred_unactivated == 7`,
			[]string{
				"paintedwolf.repeated_rejection_code",
				"paintedwolf.repeat_count",
				"paintedwolf.fruitless_search_run",
				"paintedwolf.code_reject_responses",
				"paintedwolf.deferred_unactivated",
			},
		)
		pipe := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{rule}), nil, oar.NewCounterStore())
		pipe.EnableAnchor(oar.AnchorToolRejected)

		gc := oar.NewGuardContext()
		gc.Counters.RepeatedRejectCode = "TOOL_LOOP"
		gc.Counters.RepeatCount = 2
		gc.Counters.FruitlessSearchRun = 3
		gc.Counters.CodeRejectResponses = 5
		gc.Counters.DeferredUnactivated = 7
		res, err := pipe.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gc)
		contractcheck.FailErr(t, "evaluate host counters", err)
		if res.Decision == nil || res.Decision.Rule != rule.Qualified() {
			t.Fatalf("expected host counters rule to fire, got %+v", res.Decision)
		}

		// Swapping repeat_count <-> fruitless_search_run must not fire.
		gcSwap := oar.NewGuardContext()
		gcSwap.Counters.RepeatedRejectCode = "TOOL_LOOP"
		gcSwap.Counters.RepeatCount = 3
		gcSwap.Counters.FruitlessSearchRun = 2
		gcSwap.Counters.CodeRejectResponses = 5
		gcSwap.Counters.DeferredUnactivated = 7
		resSwap, err := pipe.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gcSwap)
		contractcheck.FailErr(t, "evaluate swapped host counters", err)
		if resSwap.Decision != nil {
			t.Fatalf("swapped host counter ints must not fire rule, got %+v", resSwap.Decision)
		}
	})

	t.Run("live_engine_counter_store_advances_fire_count_across_occurrences", func(t *testing.T) {
		t.Parallel()
		firstRule := compileJSONRule(t, loader, "ENGINE_COUNTER_FIRST", oar.AnchorToolPreInvoke, `fire_count == 0`, nil, "increment_counter")
		secondRule := compileJSONRule(t, loader, "ENGINE_COUNTER_SECOND", oar.AnchorToolPreInvoke, `fire_count == 1`, nil)
		counters := oar.NewCounterStore()

		pipe1 := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{firstRule}), nil, counters)
		pipe1.EnableAnchor(oar.AnchorToolPreInvoke)
		gc1 := oar.NewGuardContext()
		gc1.Session.SessionID = "sess-engine-counter"
		res1, err := pipe1.EvaluateBlock(t.Context(), oar.AnchorToolPreInvoke, gc1)
		contractcheck.FailErr(t, "evaluate first occurrence", err)
		if res1.Decision == nil || res1.Decision.Rule != firstRule.Qualified() {
			t.Fatalf("first occurrence expected fire_count == 0 rule to fire, got %+v", res1.Decision)
		}

		// Re-evaluating the same rule on the same session observes fire_count == 1 (not 0).
		res1Again, err := pipe1.EvaluateBlock(t.Context(), oar.AnchorToolPreInvoke, gc1)
		contractcheck.FailErr(t, "evaluate second occurrence on fire_count==0 rule", err)
		if res1Again.Decision != nil {
			t.Fatalf("second occurrence must not re-match fire_count == 0, got %+v", res1Again.Decision)
		}

		// A fresh rule on the same CounterStore still starts at fire_count == 0 (not 1).
		pipe2 := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{secondRule}), nil, counters)
		pipe2.EnableAnchor(oar.AnchorToolPreInvoke)
		res2Fresh, err := pipe2.EvaluateBlock(t.Context(), oar.AnchorToolPreInvoke, gc1)
		contractcheck.FailErr(t, "evaluate fresh rule fire_count==1", err)
		if res2Fresh.Decision != nil {
			t.Fatalf("fresh rule must start at fire_count == 0 (not inherit another rule's fire_count), got %+v", res2Fresh.Decision)
		}
	})
}

// TestOARRecoveryAndNextStepsProducerToEvaluator exercises real
// PublishInvocationRecovery, tools.RegisterRecoveryFacts, and ResolveNextSteps
// producers through compiled OAR rules across distinct swapped snapshots.
func TestOARRecoveryAndNextStepsProducerToEvaluator(t *testing.T) {
	t.Parallel()
	loader, err := oar.NewLoader(contractcheck.RepoRoot(t) + "/schemas")
	contractcheck.FailErr(t, "new OAR loader", err)

	t.Run("invocation_recovery_tracks_capability_snapshot_siblings", func(t *testing.T) {
		t.Parallel()
		rule := compileJSONRule(
			t, loader, "INVOCATION_RECOVERY_RULE",
			oar.AnchorToolRejected,
			`paintedwolf.command_surface == true && paintedwolf.capability_contract_known == true && paintedwolf.supports_local_listen == true && paintedwolf.supports_loopback_connect == false && paintedwolf.supports_socket_paths == false`,
			[]string{
				"paintedwolf.command_surface",
				"paintedwolf.capability_contract_known",
				"paintedwolf.supports_local_listen",
				"paintedwolf.supports_loopback_connect",
				"paintedwolf.supports_socket_paths",
			},
		)
		pipe := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{rule}), nil, oar.NewCounterStore())
		pipe.EnableAnchor(oar.AnchorToolRejected)

		gcListen := oar.NewGuardContext()
		gcListen.Invocation.Tool = "command"
		gcListen.Invocation.CapabilityContract = &toolcontract.ToolCapabilitySnapshot{
			Tool:         "command",
			Capabilities: toolcontract.CapabilityLocalListen,
		}
		resListen, err := pipe.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gcListen)
		contractcheck.FailErr(t, "evaluate local_listen capability snapshot", err)
		if resListen.Decision == nil || resListen.Decision.Rule != rule.Qualified() {
			t.Fatalf("expected invocation recovery rule to fire for local_listen, got %+v", resListen.Decision)
		}

		// Swapping CapabilityLocalListen -> CapabilityLoopbackConnect must not fire.
		gcConnect := oar.NewGuardContext()
		gcConnect.Invocation.Tool = "command"
		gcConnect.Invocation.CapabilityContract = &toolcontract.ToolCapabilitySnapshot{
			Tool:         "command",
			Capabilities: toolcontract.CapabilityLoopbackConnect,
		}
		resConnect, err := pipe.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gcConnect)
		contractcheck.FailErr(t, "evaluate loopback_connect capability snapshot", err)
		if resConnect.Decision != nil {
			t.Fatalf("swapped capability bit must not fire invocation recovery rule, got %+v", resConnect.Decision)
		}
	})

	t.Run("recovery_tools_register_lazy_can_call_siblings_from_toolreach", func(t *testing.T) {
		t.Parallel()
		ruleReadGrep := compileJSONRule(
			t, loader, "RECOVERY_READ_GREP_RULE",
			oar.AnchorToolRejected,
			`paintedwolf.can_read == true && paintedwolf.can_grep == true && paintedwolf.can_write == false && paintedwolf.can_edit == false && "command" in paintedwolf.offered_tools`,
			[]string{
				"paintedwolf.can_read",
				"paintedwolf.can_grep",
				"paintedwolf.can_write",
				"paintedwolf.can_edit",
				"paintedwolf.offered_tools",
			},
		)
		pipe := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{ruleReadGrep}), nil, oar.NewCounterStore())
		pipe.EnableAnchor(oar.AnchorToolRejected)

		// Snapshot A: command runs readers and searches but no writer -> fires.
		ctxA := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool {
			return name == "cat" || name == "grep"
		}))
		gcA := oar.NewGuardContext()
		tools.RegisterRecoveryFacts(ctxA, gcA)
		resA, err := pipe.EvaluateBlock(ctxA, oar.AnchorToolRejected, gcA)
		contractcheck.FailErr(t, "evaluate recovery snapshot A", err)
		if resA.Decision == nil || resA.Decision.Rule != ruleReadGrep.Qualified() {
			t.Fatalf("expected recovery rule to fire for read+grep snapshot, got %+v", resA.Decision)
		}

		// Snapshot B: command runs only a writer -> must not fire.
		ctxB := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool {
			return name == "tee"
		}))
		gcB := oar.NewGuardContext()
		tools.RegisterRecoveryFacts(ctxB, gcB)
		resB, err := pipe.EvaluateBlock(ctxB, oar.AnchorToolRejected, gcB)
		contractcheck.FailErr(t, "evaluate recovery snapshot B", err)
		if resB.Decision != nil {
			t.Fatalf("swapped recovery snapshot write+edit must not fire read+grep rule, got %+v", resB.Decision)
		}
	})

	t.Run("next_steps_renders_reachable_vs_otherwise_without_bleed", func(t *testing.T) {
		t.Parallel()
		rule := compileJSONRule(
			t, loader, "NEXT_STEPS_PRODUCER_RULE",
			oar.AnchorToolRejected,
			`paintedwolf.anchor == "tool.rejected"`,
			[]string{"paintedwolf.anchor"},
		)
		rule.NextSteps = &oar.NextSteps{
			Steps: []oar.NextStep{
				{
					Tool:      "read",
					Args:      map[string]any{"path": "README.md"},
					Say:       "Inspect via {{ call }}.",
					Otherwise: "Read tool is unavailable on this turn.",
				},
			},
		}
		// Evaluate ResolveNextSteps directly against reachable vs unreachable toolreach snapshots.
		gcReachable := oar.NewGuardContext()
		gcReachable.Anchor = oar.AnchorToolRejected
		gcReachable.Reach = toolreach.Offered([]string{"read"})
		resolvedA := oar.ResolveNextSteps(t.Context(), rule, gcReachable)
		contractcheck.FailErr(t, "ResolveNextSteps(reachable)", resolvedA.Err)
		if !strings.Contains(resolvedA.Text, "read") || strings.Contains(resolvedA.Text, "unavailable") {
			t.Fatalf("reachable ResolveNextSteps text = %q, want Say call mentioning read", resolvedA.Text)
		}

		gcUnreachable := oar.NewGuardContext()
		gcUnreachable.Anchor = oar.AnchorToolRejected
		gcUnreachable.Reach = toolreach.Offered([]string{"grep"})
		resolvedB := oar.ResolveNextSteps(t.Context(), rule, gcUnreachable)
		contractcheck.FailErr(t, "ResolveNextSteps(unreachable)", resolvedB.Err)
		if !strings.Contains(resolvedB.Text, "unavailable") {
			t.Fatalf("unreachable ResolveNextSteps text = %q, want Otherwise fallback", resolvedB.Text)
		}

		// Confirm absence of NextSteps yields empty text (never bleeds prior occurrence).
		ruleEmpty := compileJSONRule(t, loader, "NEXT_STEPS_EMPTY_RULE", oar.AnchorToolRejected, `paintedwolf.anchor == "tool.rejected"`, []string{"paintedwolf.anchor"})
		resolvedEmpty := oar.ResolveNextSteps(t.Context(), ruleEmpty, gcReachable)
		contractcheck.FailErr(t, "ResolveNextSteps(empty)", resolvedEmpty.Err)
		if resolvedEmpty.Text != "" {
			t.Fatalf("rule without NextSteps must resolve empty text, got %q", resolvedEmpty.Text)
		}
		_ = oarcore.EffectBlock
	})
}
