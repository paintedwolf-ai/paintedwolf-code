package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/approvaloutcome"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func vocabulary(t *testing.T) *policycode.Vocabulary {
	t.Helper()
	v, err := policycode.LoadVocabulary()
	testutil.FailErr(t, "policycode.LoadVocabulary failed", err)
	return v
}

func outcomes(t *testing.T) *approvaloutcome.Config {
	t.Helper()
	cfg, err := stockOutcomes()
	testutil.FailErr(t, "stockOutcomes failed", err)
	return cfg
}

// Each registry row and approval outcome yields one value carrying the
// visibility its declarations give.
func TestDeclaredCodesCarryDeclaredVisibility(t *testing.T) {
	registry := []byte(`{"hint_codes":{"QUIET_GUARD":{"category":"recoverable","emit":"guard:tool"},"LOUD_RULE":{"category":"recoverable","emit":"rule:spec"}}}`)
	got, err := declaredCodes(registry, outcomes(t), vocabulary(t))
	testutil.FailErr(t, "declaredCodes failed", err)
	byID := map[string]declared{}
	for _, c := range got {
		byID[c.id] = c
	}
	if c := byID["QUIET_GUARD"]; c.approval || c.ident != "QuietGuard" || c.visibility != api.ToolResultUiVisibilityBenign {
		t.Errorf("QUIET_GUARD = %+v", c)
	}
	if c := byID["LOUD_RULE"]; c.ident != "LoudRule" || c.visibility != api.ToolResultUiVisibilityNormal {
		t.Errorf("LOUD_RULE = %+v", c)
	}
	for id, entry := range outcomes(t).Outcomes {
		if !byID[id].approval || byID[id].visibility != entry.UIVisibility {
			t.Errorf("%s = %+v, catalog declares %q", id, byID[id], entry.UIVisibility)
		}
	}
}

// Rows the vocabulary refuses, codes that collide, and codes that would name a
// package identifier are refused.
func TestDeclaredCodesRefuseInvalidRows(t *testing.T) {
	for name, registry := range map[string]string{
		"undeclared category": `{"hint_codes":{"A_B":{"category":"nope"}}}`,
		"missing category":    `{"hint_codes":{"A_B":{"emit":"guard:tool"}}}`,
		"collision":           `{"hint_codes":{"A_B":{"category":"recoverable"},"A__B":{"category":"recoverable"}}}`,
		"reserved":            `{"hint_codes":{"RESOLVE":{"category":"recoverable"}}}`,
		"not json":            `{`,
	} {
		if _, err := declaredCodes([]byte(registry), outcomes(t), vocabulary(t)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Every shipped retired code resolves with the visibility it declares and has
// no live row; a retired code a live row declares, or an undeclared
// visibility, is refused.
func TestRetiredCodesStayOutOfTheLiveCatalog(t *testing.T) {
	raw, err := config.Read(config.RetiredPolicyCodes)
	testutil.FailErr(t, "config.Read failed", err)
	registry, err := os.ReadFile(filepath.Join("..", "..", "..", "schemas", "guidance_registry.json"))
	testutil.FailErr(t, "read file", err)
	live, err := declaredCodes(registry, outcomes(t), vocabulary(t))
	testutil.FailErr(t, "declaredCodes failed", err)
	retired, err := retiredCodes(raw, live)
	testutil.FailErr(t, "retiredCodes failed", err)
	for _, c := range retired {
		code, ok := policycode.Resolve(c.id)
		if !ok || code.UIVisibility() != c.visibility {
			t.Errorf("retired %s resolves to %+v, %v", c.id, code, ok)
		}
	}
	liveRow := live[0].id
	for name, doc := range map[string]string{
		"still live":            "retired_codes:\n  " + liveRow + ": {ui_visibility: normal}\n",
		"undeclared visibility": "retired_codes:\n  GONE_CODE: {ui_visibility: loud}\n",
	} {
		if _, err := retiredCodes([]byte(doc), live); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Generation writes a file the check accepts, and the check refuses a stale one.
func TestRunWritesAndChecks(t *testing.T) {
	root := t.TempDir()
	module := filepath.Join(root, "lycaon")
	if err := os.MkdirAll(filepath.Join(module, "internal", "policycode"), 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "schemas"), 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	registry := `{"hint_codes":{"QUIET_GUARD":{"category":"recoverable","emit":"guard:tool"}}}`
	if err := os.WriteFile(filepath.Join(root, "schemas", "guidance_registry.json"), []byte(registry), 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if err := run(module, true); err == nil {
		t.Fatal("check accepted a missing file")
	}
	if err := run(module, false); err != nil {
		testutil.FailErr(t, "run failed", err)
	}
	if err := run(module, true); err != nil {
		t.Fatalf("check refused a fresh file: %v", err)
	}
	src, err := os.ReadFile(filepath.Join(module, "internal", "policycode", "codes.generated.go"))
	testutil.FailErr(t, "read file", err)
	if !strings.Contains(string(src), `QuietGuard`) {
		t.Fatalf("generated source lacks the code:\n%s", src)
	}
	if err := run(filepath.Join(root, "missing"), false); err == nil {
		t.Fatal("a root with no registry was accepted")
	}
}
