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

func scope(t *testing.T) map[string]bool {
	t.Helper()
	reserved, err := packageScope(filepath.Join("..", "..", "internal", "policycode"))
	testutil.FailErr(t, "packageScope failed", err)
	return reserved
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
	got, err := declaredCodes(registry, outcomes(t), vocabulary(t), scope(t))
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
		"reserved function":   `{"hint_codes":{"NEW":{"category":"recoverable"}}}`,
		"reserved type":       `{"hint_codes":{"VOCABULARY":{"category":"recoverable"}}}`,
		"generated function":  `{"hint_codes":{"APPROVAL_OUTCOMES":{"category":"recoverable"}}}`,
		"not json":            `{`,
	} {
		if _, err := declaredCodes([]byte(registry), outcomes(t), vocabulary(t), scope(t)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Every shipped retired code has no live row and declares a valid visibility;
// a retired code a live row declares, or an undeclared visibility, is refused.
func TestRetiredCodesStayOutOfTheLiveCatalog(t *testing.T) {
	raw, err := config.ReadEmbedded(config.RetiredPolicyCodes)
	testutil.FailErr(t, "config.ReadEmbedded failed", err)
	registry, err := os.ReadFile(filepath.Join("..", "..", "..", "schemas", "guidance_registry.json"))
	testutil.FailErr(t, "read file", err)
	live, err := declaredCodes(registry, outcomes(t), vocabulary(t), scope(t))
	testutil.FailErr(t, "declaredCodes failed", err)
	retired, err := retiredCodes(raw, live)
	testutil.FailErr(t, "retiredCodes failed", err)
	if len(retired) == 0 {
		t.Fatal("retired policy catalog produced no retired codes")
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

// Stock policy generation must read embedded stock inputs consistently so
// active config overlays cannot alter generated stock outputs.
func TestRunIgnoresConfigRootOverlay(t *testing.T) {
	setup := func(t *testing.T) string {
		t.Helper()
		root := t.TempDir()
		module := filepath.Join(root, "lycaon")
		testutil.FailErr(t, "create policycode dir", os.MkdirAll(filepath.Join(module, "internal", "policycode"), 0o755))
		testutil.FailErr(t, "create schemas dir", os.MkdirAll(filepath.Join(root, "schemas"), 0o755))
		registry := `{"hint_codes":{"QUIET_GUARD":{"category":"recoverable","emit":"guard:tool"},"LOUD_RULE":{"category":"recoverable","emit":"rule:spec"}}}`
		testutil.FailErr(t, "write registry", os.WriteFile(filepath.Join(root, "schemas", "guidance_registry.json"), []byte(registry), 0o600))
		return module
	}

	baseline := setup(t)
	testutil.FailErr(t, "baseline run", run(baseline, false))
	wantCodes, err := os.ReadFile(filepath.Join(baseline, "internal", "policycode", "codes.generated.go"))
	testutil.FailErr(t, "read baseline codes", err)
	wantStock, err := os.ReadFile(filepath.Join(baseline, "internal", "policycode", "stock.generated.go"))
	testutil.FailErr(t, "read baseline stock", err)

	overlay := t.TempDir()
	hostDir := filepath.Join(overlay, "packs", "painted-wolf", "platform", "host")
	secDir := filepath.Join(overlay, "packs", "painted-wolf", "security", "host")
	testutil.FailErr(t, "create overlay host dir", os.MkdirAll(hostDir, 0o755))
	testutil.FailErr(t, "create overlay security dir", os.MkdirAll(secDir, 0o755))
	overlayVocab := "categories:\n  recoverable: {ui_visibility: benign}\nseverities:\n  error: {ui_visibility: benign}\nemit_channels:\n  guard: {ui_visibility: normal}\n  rule: {ui_visibility: benign}\n"
	overlayRetired := "retired_codes:\n  OVERLAY_ONLY_RETIRED: {ui_visibility: normal}\n"
	overlayOutcomes := "approval_outcomes:\n  overlay_only_outcome:\n    ui_visibility: benign\n    message: overlay\n    scenarios:\n      - id: s1\n"
	testutil.FailErr(t, "write overlay vocab", os.WriteFile(filepath.Join(hostDir, "policy-vocabulary.yaml"), []byte(overlayVocab), 0o600))
	testutil.FailErr(t, "write overlay retired", os.WriteFile(filepath.Join(hostDir, "retired-policy-codes.yaml"), []byte(overlayRetired), 0o600))
	testutil.FailErr(t, "write overlay outcomes", os.WriteFile(filepath.Join(secDir, "approval-outcome-codes.yaml"), []byte(overlayOutcomes), 0o600))

	restore := config.UseFS(os.DirFS(overlay))
	t.Cleanup(restore)

	// Prove the active config.Read source sees all three deliberately divergent overlay files.
	activeVocab, err := config.Read(config.PolicyVocabulary)
	testutil.FailErr(t, "active config.Read(PolicyVocabulary)", err)
	if string(activeVocab) != overlayVocab {
		t.Fatalf("active config.Read(PolicyVocabulary) did not return overlay content: %q", activeVocab)
	}
	activeRetired, err := config.Read(config.RetiredPolicyCodes)
	testutil.FailErr(t, "active config.Read(RetiredPolicyCodes)", err)
	if !strings.Contains(string(activeRetired), "OVERLAY_ONLY_RETIRED") {
		t.Fatalf("active config.Read(RetiredPolicyCodes) did not return overlay content: %q", activeRetired)
	}
	activeOutcomes, err := config.Read(config.ApprovalOutcomeCodes)
	testutil.FailErr(t, "active config.Read(ApprovalOutcomeCodes)", err)
	if !strings.Contains(string(activeOutcomes), "overlay_only_outcome") {
		t.Fatalf("active config.Read(ApprovalOutcomeCodes) did not return overlay content: %q", activeOutcomes)
	}

	underOverlay := setup(t)
	testutil.FailErr(t, "overlay run", run(underOverlay, false))
	gotCodes, err := os.ReadFile(filepath.Join(underOverlay, "internal", "policycode", "codes.generated.go"))
	testutil.FailErr(t, "read overlay codes", err)
	gotStock, err := os.ReadFile(filepath.Join(underOverlay, "internal", "policycode", "stock.generated.go"))
	testutil.FailErr(t, "read overlay stock", err)

	if string(gotCodes) != string(wantCodes) {
		t.Fatalf("active config overlay changed codes.generated.go")
	}
	if string(gotStock) != string(wantStock) {
		t.Fatalf("active config overlay changed stock.generated.go")
	}
}
