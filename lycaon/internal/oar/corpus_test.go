package oar

import (
	"context"
	"path/filepath"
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

	t.Run("null error expectation", func(t *testing.T) {
		badRule := `{"id":"bad-err","rule":{"spec_version":"1.0","id":"R","kind":"nonsense","on":"tool.pre_invoke","when":"true","effect":"block"},` + baseInput + `,"expected":{"error":null}}`
		fx, decErr := decodeFixture([]byte(badRule))
		testutil.FailErr(t, "decode null error fixture", decErr)
		if runErr := runner.RunFixture(t.Context(), fx); runErr == nil {
			t.Fatal("expected.error = null silently accepted a prepare failure")
		}
	})
}
