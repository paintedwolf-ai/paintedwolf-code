package oar

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Every fixture uses production document loading and evaluation.
func TestProductionEngineAgainstPublishedCorpus(t *testing.T) {
	ensureCatalog(t)
	dir := filepath.Join(testutil.CheckoutRoot(t), "schemas", "oar", "conformance")
	outcomes, err := RunCorpusDir(context.Background(), dir)
	testutil.FailErr(t, "run production corpus", err)
	if len(outcomes) == 0 {
		t.Fatal("corpus produced no outcomes")
	}
	for _, outcome := range outcomes {
		t.Run(outcome.ID, func(t *testing.T) {
			if outcome.Status != "pass" {
				t.Fatalf("%s: %s; actual: %#v", outcome.Status, outcome.Reason, outcome.Actual)
			}
			if outcome.Actual == nil {
				t.Fatal("production result is missing")
			}
		})
	}
}

func TestFixtureShapeIsClosed(t *testing.T) {
	ensureCatalog(t)
	for name, raw := range map[string]string{
		"top-level member": `{"id":"x","rule":{},"input":{"anchor":"tool.pre_invoke","facts":{}},"expected":{},"name":"x"}`,
		"input member":     `{"id":"x","rule":{},"input":{"anchor":"tool.pre_invoke","facts":{},"capability":{}},"expected":{}}`,
		"no rule or hints": `{"id":"x","input":{"anchor":"tool.pre_invoke","facts":{}},"expected":{}}`,
		"no expected":      `{"id":"x","rule":{},"input":{"anchor":"tool.pre_invoke","facts":{}}}`,
	} {
		if _, err := decodeFixture([]byte(raw)); err == nil {
			t.Errorf("%s: fixture accepted", name)
		}
	}
	fx, err := decodeFixture([]byte(`{"id":"hints-only","hints":[{"spec_version":"1.0","id":"H","kind":"hint","what":"static"}],"input":{"anchor":"tool.pre_invoke","facts":{"tool":"read"}},"expected":{"decision":"none"}}`))
	testutil.FailErr(t, "decode hints-only fixture", err)
	runner, err := NewConformanceRunner("")
	testutil.FailErr(t, "runner", err)
	testutil.FailErr(t, "run hints-only fixture", runner.RunFixture(t.Context(), fx))
}

func TestFixtureWholeNumbersPreserveInt64Max(t *testing.T) {
	ensureCatalog(t)
	raw := `{
		"id": "int64-max",
		"rule": {
			"spec_version": "1.0",
			"id": "BIG_INT",
			"kind": "policy",
			"on": "tool.pre_invoke",
			"selector": {},
			"requires_facts": ["test.big"],
			"when": "test.big == 9223372036854775807",
			"effect": "block"
		},
		"input": {
			"anchor": "tool.pre_invoke",
			"facts": {"tool": "read", "test.big": 9223372036854775807},
			"host_facts": {"test.big": "int"}
		},
		"expected": {"decision": "block"}
	}`
	fx, err := decodeFixture([]byte(raw))
	testutil.FailErr(t, "decode int64-max fixture", err)
	runner, err := NewConformanceRunner("")
	testutil.FailErr(t, "runner", err)
	testutil.FailErr(t, "run int64-max fixture", runner.RunFixture(t.Context(), fx))

	for name, literal := range map[string]string{
		"above_int64_max": "9223372036854775808",
		"below_int64_min": "-9223372036854775809",
	} {
		t.Run(name, func(t *testing.T) {
			fx, err := decodeFixture([]byte(strings.NewReplacer(
				`"test.big": 9223372036854775807`, `"test.big": `+literal,
				`"when": "test.big == 9223372036854775807"`, `"when": "test.big != 0", "on_error": "fail_closed"`,
				`{"decision": "block"}`, `{"decision": "block", "code": "BIG_INT", "applied": ["BIG_INT:errored"]}`,
			).Replace(raw)))
			testutil.FailErr(t, "decode "+name, err)
			testutil.FailErr(t, "run "+name, runner.RunFixture(t.Context(), fx))
		})
	}

	// Whole numbers decoded by fixtureNumbers (int64) must reach GuardContext fields.
	ctxRaw := `{
		"id": "whole-to-ctx",
		"rule": {
			"spec_version": "1.0",
			"id": "CTX_INT",
			"kind": "policy",
			"on": "tool.pre_invoke",
			"selector": {},
			"when": "tool == \"read\"",
			"effect": "block"
		},
		"input": {
			"anchor": "tool.pre_invoke",
			"facts": {
				"tool": "read",
				"content_segment_count": 7,
				"repeat_count": 3,
				"deferred_unactivated": 2,
				"prompt_injection_score": 1,
				"jailbreak_score": 0
			}
		},
		"expected": {"decision": "block"}
	}`
	ctxFx, err := decodeFixture([]byte(ctxRaw))
	testutil.FailErr(t, "decode whole-to-ctx fixture", err)
	gc, err := factsToContext(ctxFx.Input.Facts)
	testutil.FailErr(t, "factsToContext whole numbers", err)
	if gc.Content.ContentSegmentCount != 7 || gc.Counters.RepeatCount != 3 || gc.Counters.DeferredUnactivated != 2 || gc.Content.PromptInjectionScore != 1 || gc.Content.JailbreakScore != 0 {
		t.Fatalf("factsToContext dropped whole numbers: seg=%d repeat=%d deferred=%d pi=%v jb=%v",
			gc.Content.ContentSegmentCount, gc.Counters.RepeatCount, gc.Counters.DeferredUnactivated,
			gc.Content.PromptInjectionScore, gc.Content.JailbreakScore)
	}

	// Point 2: factsToContext must refuse invalid numeric values and name the fact.
	for _, tc := range []struct {
		fact string
		val  any
	}{
		{"content_segment_count", "not-an-int"},
		{"repeat_count", 1.5},
		{"deferred_unactivated", float64(0x1p63)},
		{"prompt_injection_score", "not-a-float"},
		{"jailbreak_score", "bad"},
	} {
		if _, err := factsToContext(map[string]any{tc.fact: tc.val}); err == nil || !strings.Contains(err.Error(), tc.fact) {
			t.Fatalf("factsToContext(%s=%v) err = %v, want error naming %q", tc.fact, tc.val, err, tc.fact)
		}
	}

	// Point 1: attachFixtureReviewObservation uses decodeFixtureFactValue (handles double and rejects 2^63 as int64).
	reviewGC := NewGuardContext()
	decl := &EngineDeclaration{
		HostFacts: []HostFactDecl{
			{Name: "test.score", Type: "double", ReviewDetail: "score"},
			{Name: "test.upper", Type: "int", ReviewDetail: "upper"},
		},
	}
	attachFixtureReviewObservation(reviewGC, decl, map[string]any{
		"test.score": int64(3),
		"test.upper": float64(0x1p63),
	})
	if got, ok := reviewGC.fixtureReviewValues["test.score"].(float64); !ok || got != 3 {
		t.Fatalf("review double value = %T(%v), want float64(3)", reviewGC.fixtureReviewValues["test.score"], reviewGC.fixtureReviewValues["test.score"])
	}
	if _, isInt := reviewGC.fixtureReviewValues["test.upper"].(int64); isInt {
		t.Fatalf("review upper 2^63 float must not wrap into int64: %v", reviewGC.fixtureReviewValues["test.upper"])
	}
}

func TestFixtureMalformedExpectedValuesAreRefused(t *testing.T) {
	ensureCatalog(t)
	const baseRule = `"rule":{"spec_version":"1.0","id":"R","kind":"policy","on":"tool.pre_invoke","selector":{},"when":"tool == \"read\"","effect":"block","what":"blocked"}`
	const baseInput = `"input":{"anchor":"tool.pre_invoke","facts":{"tool":"read"}}`

	// Accepted control with valid copy object.
	validRaw := `{"id":"valid",` + baseRule + `,` + baseInput + `,"expected":{"decision":"block","copy":{"what":"blocked"}}}`
	validFx, err := decodeFixture([]byte(validRaw))
	testutil.FailErr(t, "decode valid fixture", err)
	runner, err := NewConformanceRunner("")
	testutil.FailErr(t, "runner", err)
	testutil.FailErr(t, "run valid fixture", runner.RunFixture(t.Context(), validFx))

	for name, expectedJSON := range map[string]string{
		"copy string":          `{"decision":"block","copy":"wrong"}`,
		"counters string":      `{"decision":"block","counters":"wrong"}`,
		"counters numeric map": `{"decision":"block","counters":{"R":1}}`,
	} {
		t.Run(name, func(t *testing.T) {
			fx, decErr := decodeFixture([]byte(`{"id":"bad",` + baseRule + `,` + baseInput + `,"expected":` + expectedJSON + `}`))
			testutil.FailErr(t, "decode malformed expected fixture", decErr)
			if runErr := runner.RunFixture(t.Context(), fx); runErr == nil {
				t.Fatalf("%s: malformed expected value silently passed", name)
			}
		})
	}

	t.Run("null expectation", func(t *testing.T) {
		if _, err := decodeFixture([]byte(`{"id":"bad",` + baseRule + `,` + baseInput + `,"expected":null}`)); err == nil {
			t.Fatal("a fixture that expects nothing was accepted")
		}
	})

	t.Run("null error expectation", func(t *testing.T) {
		badRule := `{"id":"bad-err","rule":{"spec_version":"1.0","id":"R","kind":"nonsense","on":"tool.pre_invoke","when":"true","effect":"block"},` + baseInput + `,"expected":{"error":null}}`
		fx, decErr := decodeFixture([]byte(badRule))
		testutil.FailErr(t, "decode null error fixture", decErr)
		if runErr := runner.RunFixture(t.Context(), fx); runErr == nil {
			t.Fatal("expected.error = null silently accepted a prepare failure")
		}
	})
}

func TestLoadFixturesDirRejectsDuplicateIDs(t *testing.T) {
	dir := t.TempDir()
	const fx = `{"id":"dup-id","hints":[{"spec_version":"1.0","id":"H","kind":"hint","what":"static"}],"input":{"anchor":"tool.pre_invoke","facts":{"tool":"read"}},"expected":{"decision":"none"}}`
	testutil.FailErr(t, "write a.json", os.WriteFile(filepath.Join(dir, "a.json"), []byte(fx), 0o600))
	testutil.FailErr(t, "write b.json", os.WriteFile(filepath.Join(dir, "b.json"), []byte(fx), 0o600))
	if _, err := LoadFixturesDir(dir); err == nil {
		t.Fatal("LoadFixturesDir accepted duplicate fixture IDs")
	}
}

// A name that begins with the operator `in` is one name.
func TestExpressionGrammarIdentifiersStartingWithInAndNestedConditionals(t *testing.T) {
	ensureCatalog(t)
	raw := `{
		"id": "in-prefix-and-nested-ternary",
		"rule": {
			"spec_version": "1.0",
			"id": "GRAMMAR_RULE",
			"kind": "policy",
			"on": "tool.pre_invoke",
			"selector": {},
			"requires_facts": ["international.count", "international.flag"],
			"when": "(international.count > 1 ? (international.flag ? 10 : 20) : 30) == 10",
			"effect": "block"
		},
		"input": {
			"anchor": "tool.pre_invoke",
			"facts": {"tool": "read", "international.count": 2, "international.flag": true},
			"host_facts": {"international.count": "int", "international.flag": "bool"}
		},
		"expected": {"decision": "block"}
	}`
	fx, err := decodeFixture([]byte(raw))
	testutil.FailErr(t, "decode grammar fixture", err)
	runner, err := NewConformanceRunner("")
	testutil.FailErr(t, "runner", err)
	testutil.FailErr(t, "run grammar fixture", runner.RunFixture(t.Context(), fx))
}
