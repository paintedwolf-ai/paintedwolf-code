package oar

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestConformanceRunnerSpecPosture(t *testing.T) {
	root := testutil.CheckoutRoot(t)
	out := t.TempDir()
	// Load both packs through the stock catalog.
	codes := []string{
		"SPEC_POSTURE_STATE_FORBIDDEN",
		"SPEC_POSTURE_DELEGATION_FORBIDDEN",
		"DISALLOWED_AGENT",
	}
	seedStockConformanceFixtures(t, out, codes)
	cr, err := NewHostConformanceRunner(filepath.Join(root, "schemas"), InstalledEngineDeclaration())
	testutil.FailErr(t, "runner", err)
	fxs, err := LoadFixturesDir(out)
	testutil.FailErr(t, "load fixtures", err)
	if len(fxs) < 3 {
		t.Fatalf("expected fixtures, got %d", len(fxs))
	}
	for _, fx := range fxs {
		if err := cr.RunFixture(context.Background(), fx); err != nil {
			t.Errorf("%s: %v", fx.ID, err)
		}
	}
}

func TestConformanceRunnerNamespacedOperationAndPosture(t *testing.T) {
	root := testutil.CheckoutRoot(t)
	schemaDir := filepath.Join(root, "schemas")
	testutil.FailErr(t, "install anchor catalog", anchorcatalog.InstallBundled())
	testutil.FailErr(t, "install engine declaration", InstallEngineDeclarationBundled(schemaDir))

	rule := json.RawMessage(`{
		"spec_version": "1.0",
		"id": "NAMESPACED_OP_POSTURE_GUARD",
		"title": "Refuse writes in spec posture",
		"kind": "policy",
		"on": "tool.pre_invoke",
		"selector": {},
		"requires_facts": ["paintedwolf.operation", "paintedwolf.session_posture"],
		"when": "paintedwolf.operation in [\"write\", \"edit\"] && paintedwolf.session_posture == \"spec\"",
		"effect": "block",
		"enforcement": "enforce",
		"on_error": "fail_closed",
		"message": "Read-only posture."
	}`)
	hostFacts := map[string]string{
		"paintedwolf.operation":       "string",
		"paintedwolf.session_posture": "string",
	}
	fixtures := []ConformanceFixture{
		{
			ID:   "fired-matching-tool",
			Rule: rule,
			Input: FixtureInput{
				Anchor:    AnchorToolPreInvoke,
				Facts:     map[string]any{"tool": "write", "paintedwolf.operation": "write", "paintedwolf.session_posture": "spec"},
				HostFacts: hostFacts,
			},
			Expected: map[string]json.RawMessage{
				"decision": json.RawMessage(`"block"`),
				"code":     json.RawMessage(`"NAMESPACED_OP_POSTURE_GUARD"`),
				"applied":  json.RawMessage(`["NAMESPACED_OP_POSTURE_GUARD:fired"]`),
			},
		},
		{
			ID:   "fired-command-wrapper-operation",
			Rule: rule,
			Input: FixtureInput{
				Anchor:    AnchorToolPreInvoke,
				Facts:     map[string]any{"tool": "command", "paintedwolf.operation": "edit", "paintedwolf.session_posture": "spec"},
				HostFacts: hostFacts,
			},
			Expected: map[string]json.RawMessage{
				"decision": json.RawMessage(`"block"`),
				"code":     json.RawMessage(`"NAMESPACED_OP_POSTURE_GUARD"`),
				"applied":  json.RawMessage(`["NAMESPACED_OP_POSTURE_GUARD:fired"]`),
			},
		},
		{
			ID:   "fired-operation-without-tool",
			Rule: rule,
			Input: FixtureInput{
				Anchor:    AnchorToolPreInvoke,
				Facts:     map[string]any{"paintedwolf.operation": "write", "paintedwolf.session_posture": "spec"},
				HostFacts: hostFacts,
			},
			Expected: map[string]json.RawMessage{
				"decision": json.RawMessage(`"block"`),
				"code":     json.RawMessage(`"NAMESPACED_OP_POSTURE_GUARD"`),
				"applied":  json.RawMessage(`["NAMESPACED_OP_POSTURE_GUARD:fired"]`),
			},
		},
		{
			ID:   "passed-outside-spec",
			Rule: rule,
			Input: FixtureInput{
				Anchor:    AnchorToolPreInvoke,
				Facts:     map[string]any{"tool": "command", "paintedwolf.operation": "write", "paintedwolf.session_posture": "build"},
				HostFacts: hostFacts,
			},
			Expected: map[string]json.RawMessage{
				"decision": json.RawMessage(`"none"`),
				"applied":  json.RawMessage(`["NAMESPACED_OP_POSTURE_GUARD:passed"]`),
			},
		},
	}

	hostRunner, err := NewHostConformanceRunner(schemaDir, InstalledEngineDeclaration())
	testutil.FailErr(t, "host runner", err)
	standaloneRunner, err := NewConformanceRunner(schemaDir)
	testutil.FailErr(t, "standalone runner", err)

	for _, runnerCase := range []struct {
		name   string
		runner *ConformanceRunner
	}{
		{name: "host", runner: hostRunner},
		{name: "standalone", runner: standaloneRunner},
	} {
		t.Run(runnerCase.name, func(t *testing.T) {
			for _, fx := range fixtures {
				if err := runnerCase.runner.RunFixture(context.Background(), fx); err != nil {
					t.Errorf("%s: %v", fx.ID, err)
				}
			}
		})
	}
}

func seedStockConformanceFixtures(t *testing.T, outDir string, codes []string) {
	t.Helper()
	testutil.FailErr(t, "install anchor catalog", anchorcatalog.InstallBundled())
	loader, err := NewLoader("")
	testutil.FailErr(t, "create loader", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load stock rules", err)
	for _, code := range codes {
		r, ok := rules.Get(code)
		if !ok || r.When == "" || r.raw == nil {
			t.Fatalf("stock rule %q cannot seed a fixture", code)
		}
		doc, err := json.Marshal(r.raw)
		testutil.FailErr(t, "encode rule", err)
		facts := map[string]any{"tool": "", oarcopy.HostFactNamespace + ".session_posture": "spec"}
		if tools := r.Tools(); len(tools) > 0 {
			facts["tool"] = tools[0]
		}
		if r.Anchor == AnchorToolRejected {
			facts[oarcopy.HostFactNamespace+".rejection_code"] = code
		}
		decision, err := json.Marshal(string(r.Effect))
		testutil.FailErr(t, "encode expected decision", err)
		ruleCode, err := json.Marshal(r.ID)
		testutil.FailErr(t, "encode expected code", err)
		fx := ConformanceFixture{
			ID: code, Rule: doc,
			Input:    FixtureInput{Anchor: r.Anchor, Facts: facts},
			Expected: map[string]json.RawMessage{"decision": decision, "code": ruleCode},
		}
		raw, err := json.MarshalIndent(fx, "", "  ")
		testutil.FailErr(t, "encode conformance fixture", err)
		testutil.FailErr(t, "write conformance fixture", os.WriteFile(filepath.Join(outDir, code+".json"), append(raw, '\n'), 0o600))
	}
}
