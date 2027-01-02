package oar

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestConfiguredRuleSetDisablesAndDowngrades(t *testing.T) {
	rs := NewRuleSet([]*Rule{
		{ID: "WARN_ME", Kind: KindPolicy, Anchor: AnchorToolPreInvoke, Effect: oarcore.EffectWarn, Enforcement: "enforce"},
		{ID: "BLOCK_ME", Kind: KindPolicy, Anchor: AnchorToolPreInvoke, Effect: oarcore.EffectBlock, Enforcement: "enforce"},
	})
	configured, err := ConfiguredRuleSet([]any{map[string]any{
		"oar_config": "1.0",
		"disable":    []any{"WARN_ME"},
		"enforcement": map[string]any{
			"BLOCK_ME": "monitor",
		},
	}}, rs)
	testutil.FailErr(t, "apply", err)
	warn, _ := configured.Get("WARN_ME")
	if !warn.Disabled || warn.Enforcement != "enforce" {
		t.Fatalf("WARN_ME disabled=%v enforcement=%q, want disabled", warn.Disabled, warn.Enforcement)
	}
	block, _ := configured.Get("BLOCK_ME")
	if block.Enforcement != "monitor" {
		t.Fatalf("BLOCK_ME enforcement = %q, want monitor", block.Enforcement)
	}
}

func TestConfiguredRuleSetRejectsMandatoryDisableAndDowngrade(t *testing.T) {
	rs := NewRuleSet([]*Rule{
		{ID: "MUST", Kind: KindInvariant, Anchor: AnchorToolPreInvoke, Effect: oarcore.EffectBlock, Enforcement: "enforce", Mandatory: true},
	})
	for _, doc := range []map[string]any{
		{"oar_config": "1.0", "enforcement": map[string]any{"MUST": "monitor"}},
		{"oar_config": "1.0", "disable": []any{"MUST"}},
	} {
		if _, err := ConfiguredRuleSet([]any{doc}, rs); err == nil || !strings.Contains(err.Error(), "mandatory") {
			t.Errorf("%v: err = %v, want a refusal that names mandatory", doc, err)
		}
	}
}

func TestConfiguredRuleSetDoesNotMutateSharedCatalog(t *testing.T) {
	shared := NewRuleSet([]*Rule{
		{ID: "RULE", Kind: KindPolicy, Anchor: AnchorToolPreInvoke, Effect: oarcore.EffectWarn, Enforcement: "enforce"},
	})
	configured, err := ConfiguredRuleSet([]any{map[string]any{
		"oar_config": "1.0",
		"disable":    []any{"RULE"},
	}}, shared)
	testutil.FailErr(t, "configure immutable rule set", err)
	sharedRule, _ := shared.Get("RULE")
	configuredRule, _ := configured.Get("RULE")
	if sharedRule.Disabled || !configuredRule.Disabled {
		t.Fatalf("shared/configured disabled = %v/%v, want false/true", sharedRule.Disabled, configuredRule.Disabled)
	}
}

func TestConfiguredProjectRuleSetMissingReturnsSharedCatalog(t *testing.T) {
	rs := NewRuleSet([]*Rule{
		{ID: "KEEP", Kind: KindPolicy, Anchor: AnchorToolPreInvoke, Effect: oarcore.EffectWarn, Enforcement: "enforce"},
	})
	configured, err := ConfiguredProjectRuleSet(rs, t.TempDir())
	testutil.FailErr(t, "missing overlay", err)
	if configured != rs {
		t.Fatal("missing overlay cloned the shared catalog")
	}
	keep, _ := configured.Get("KEEP")
	if keep.Enforcement != "enforce" {
		t.Fatalf("enforcement = %q, want enforce", keep.Enforcement)
	}
}

func TestConfiguredProjectRuleSetReadsOverlayWithoutMutation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".paintedwolf")
	testutil.FailErr(t, "mkdir", os.MkdirAll(path, 0o700))
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(path, "oar-config.yaml"), []byte("oar_config: \"1.0\"\ndisable: [KEEP]\n"), 0o600))
	rs := NewRuleSet([]*Rule{
		{ID: "KEEP", Kind: KindPolicy, Anchor: AnchorToolPreInvoke, Effect: oarcore.EffectWarn, Enforcement: "enforce"},
	})
	configured, err := ConfiguredProjectRuleSet(rs, dir)
	testutil.FailErr(t, "apply overlay", err)
	keep, _ := configured.Get("KEEP")
	if !keep.Disabled {
		t.Fatalf("disabled = %v, want true", keep.Disabled)
	}
	shared, _ := rs.Get("KEEP")
	if shared.Disabled {
		t.Fatalf("shared rule was disabled")
	}
}

func TestConfiguredRuleSetRefusesDuplicateRuleInSameDocument(t *testing.T) {
	rs := NewRuleSet([]*Rule{
		{ID: "WARN_ME", Namespace: "sec", Kind: KindPolicy, Anchor: AnchorToolPreInvoke, Effect: oarcore.EffectWarn, Enforcement: "enforce"},
	})
	_, err := ConfiguredRuleSet([]any{map[string]any{
		"oar_config": "1.0",
		"enforcement": map[string]any{
			"WARN_ME":     "enforce",
			"sec/WARN_ME": "monitor",
		},
	}}, rs)
	if err == nil {
		t.Fatal("expected duplicate short+qualified rule in same document to be refused")
	}
	if !strings.Contains(err.Error(), "WARN_ME") || !strings.Contains(err.Error(), "sec/WARN_ME") {
		t.Fatalf("error %q must name both spellings", err.Error())
	}

	_, err = ConfiguredRuleSet([]any{map[string]any{
		"oar_config":  "1.0",
		"disable":     []any{"WARN_ME"},
		"enforcement": map[string]any{"sec/WARN_ME": "monitor"},
	}}, rs)
	if err == nil {
		t.Fatal("expected rule named in both disable and enforcement in same document to be refused")
	}
	if !strings.Contains(err.Error(), "WARN_ME") || !strings.Contains(err.Error(), "sec/WARN_ME") {
		t.Fatalf("error %q must name both spellings", err.Error())
	}

	configured, err := ConfiguredRuleSet([]any{
		map[string]any{"oar_config": "1.0", "enforcement": map[string]any{"WARN_ME": "enforce"}},
		map[string]any{"oar_config": "1.0", "enforcement": map[string]any{"sec/WARN_ME": "monitor"}},
	}, rs)
	testutil.FailErr(t, "later document override", err)
	rule, _ := configured.Get("sec/WARN_ME")
	if rule.Enforcement != "monitor" {
		t.Fatalf("later document enforcement = %q, want monitor", rule.Enforcement)
	}
}
