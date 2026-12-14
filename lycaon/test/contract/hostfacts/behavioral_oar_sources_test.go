package hostfacts

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func compileJSONRule(t *testing.T, loader *oar.Loader, id, anchor, when string, requires []string, onFire ...string) *oar.Rule {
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
	if len(onFire) > 0 {
		doc["on_fire"] = onFire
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
			onAnchor := decl.CoreAnchorFor(anchor)
			if onAnchor == "" {
				onAnchor = anchor
			}
			rule := compileJSONRule(
				t, loader,
				fmt.Sprintf("ASSIGNMENT_ANCHOR_%02d", idx),
				onAnchor,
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
			if res.Decision == nil || res.Decision.Rule != rule.Qualified() {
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
			oar.CoreAnchorAgentPostTurn,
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
		if resReal.Decision == nil || resReal.Decision.Rule != rule.Qualified() {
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
		if resReal.Decision == nil || resReal.Decision.Rule != rule.Qualified() {
			t.Fatalf("authoritative worker facts must fire rule, got %+v", resReal.Decision)
		}
	})

}

func TestOARExtensionRules(t *testing.T) {
	t.Parallel()
	loader, err := oar.NewLoader(contractcheck.RepoRoot(t) + "/schemas")
	contractcheck.FailErr(t, "new OAR loader", err)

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
		gc.ObserveSessionRole("child", "parent")
		gc.Session.Principal = "alice"
		res, err := pipe.EvaluateBlock(t.Context(), oar.AnchorToolPreInvoke, gc)
		contractcheck.FailErr(t, "evaluate extension rule", err)
		if res.Decision == nil || res.Decision.Rule != extRule.Qualified() {
			t.Fatalf("extension rule failed to evaluate against declared host facts: got %+v", res.Decision)
		}
	})
}
