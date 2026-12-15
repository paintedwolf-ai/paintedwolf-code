package invariants

import (
	"encoding/json"
	"maps"
	"path"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/approvaloutcome"
	"gopkg.in/yaml.v3"
)

func TestLoadProviderKindsCatalog(t *testing.T) {
	corpus, err := Shared()
	if err != nil {
		t.Fatalf("Shared: %v", err)
	}
	vocabs := corpus.Vocabularies()
	v, ok := vocabs.ByName("provider-kinds")
	if !ok {
		t.Fatal("missing provider-kinds vocabulary")
	}
	const declPath = "lycaon/config/packs/painted-wolf/platform/host/provider-kinds.yaml"
	if v.Source != declPath {
		t.Fatalf("provider-kinds Source = %q, want %q", v.Source, declPath)
	}

	// Verify exact equality to declared kinds in provider-kinds.yaml.
	var declared struct {
		Kinds map[string]yaml.Node `yaml:"kinds"`
	}
	if err := yaml.Unmarshal(corpus.Bytes(declPath), &declared); err != nil {
		t.Fatalf("parse %s: %v", declPath, err)
	}
	wantDeclared := make(map[string]bool, len(declared.Kinds))
	for k := range declared.Kinds {
		wantDeclared[k] = true
	}
	if !maps.Equal(v.Values, wantDeclared) {
		t.Fatalf("provider-kinds Values (%d) != declared kinds in %s (%d)", len(v.Values), declPath, len(wantDeclared))
	}

	// Verify every configured providers.yaml instance kind is a subset of declared kinds.
	var instances struct {
		Providers []struct {
			Kind string `yaml:"kind"`
		} `yaml:"providers"`
	}
	if err := yaml.Unmarshal(corpus.Bytes("lycaon/config/packs/painted-wolf/platform/host/providers.yaml"), &instances); err != nil {
		t.Fatalf("parse providers.yaml: %v", err)
	}
	for _, p := range instances.Providers {
		if p.Kind != "" && !v.Values[p.Kind] {
			t.Errorf("configured provider kind %q missing from provider-kinds vocabulary", p.Kind)
		}
	}

	// Controlled fixture: a declared kind without any configured instance is preserved.
	fixtureDecl := []byte("kinds:\n  configured_cloud:\n    protocol: openai_compatible\n  unconfigured_local:\n    protocol: native_generation\n")
	parsed, err := parseProviderKindsCatalog(fixtureDecl)
	if err != nil {
		t.Fatalf("parseProviderKindsCatalog fixture failed: %v", err)
	}
	wantFixture := map[string]bool{"configured_cloud": true, "unconfigured_local": true}
	if !maps.Equal(parsed, wantFixture) {
		t.Fatalf("fixture kinds = %v, want %v", parsed, wantFixture)
	}

	if _, err := parseProviderKindsCatalog([]byte("kinds: {}\n")); err == nil {
		t.Fatal("empty kinds declaration must fail rather than silently returning an empty catalog")
	}
}

func TestLoadPolicyCodesCatalog(t *testing.T) {
	corpus, err := Shared()
	if err != nil {
		t.Fatalf("Shared: %v", err)
	}
	vocabs := corpus.Vocabularies()
	v, ok := vocabs.ByName("policy-codes")
	if !ok {
		t.Fatal("missing policy-codes vocabulary")
	}

	// Derive independent expectations directly from the stock declaration inputs.
	const packsRoot = "lycaon/config/packs/painted-wolf"
	packIDs := map[string]bool{}
	var nonPlatformID string
	for _, f := range corpus.Tree(packsRoot, ".yaml", ".yml") {
		if match, _ := path.Match("*/policy/*.yaml", f.Rel); !match {
			continue
		}
		var doc struct {
			ID string `yaml:"id"`
		}
		if err := yaml.Unmarshal(f.Bytes(), &doc); err != nil {
			t.Fatalf("parse %s/%s: %v", packsRoot, f.Rel, err)
		}
		id := strings.TrimSpace(doc.ID)
		packIDs[id] = true
		if nonPlatformID == "" && !strings.HasPrefix(f.Rel, "platform/") {
			nonPlatformID = id
		}
	}
	if nonPlatformID == "" {
		t.Fatal("expected at least one non-platform stock pack policy declaration")
	}

	regBytes := corpus.Bytes("schemas/guidance_registry.json")
	outBytes := corpus.Bytes("lycaon/config/packs/painted-wolf/security/host/approval-outcome-codes.yaml")
	retBytes := corpus.Bytes("lycaon/config/packs/painted-wolf/platform/host/retired-policy-codes.yaml")

	var reg struct {
		HintCodes map[string]json.RawMessage `json:"hint_codes"`
	}
	if err := json.Unmarshal(regBytes, &reg); err != nil {
		t.Fatalf("parse guidance_registry.json: %v", err)
	}
	var outCfg approvaloutcome.Config
	if err := config.DecodeYAML(outBytes, &outCfg); err != nil {
		t.Fatalf("parse approval-outcome-codes.yaml: %v", err)
	}
	var retDoc struct {
		RetiredCodes map[string]yaml.Node `yaml:"retired_codes"`
	}
	if err := config.DecodeYAML(retBytes, &retDoc); err != nil {
		t.Fatalf("parse retired-policy-codes.yaml: %v", err)
	}

	// Verify valid baseline before mutating inputs.
	baseVals, baseRetired, err := parsePolicyCodesCatalog(regBytes, outBytes, retBytes, packIDs)
	if err != nil {
		t.Fatalf("valid baseline failed: %v", err)
	}
	if !maps.Equal(v.Values, baseVals) {
		t.Fatalf("loaded policy-codes Values (%d) != baseline (%d)", len(v.Values), len(baseVals))
	}
	if !maps.Equal(v.Retired, baseRetired) {
		t.Fatalf("loaded policy-codes Retired (%d) != baseline (%d)", len(v.Retired), len(baseRetired))
	}
	if !v.Values[nonPlatformID] {
		t.Errorf("policy-codes missing non-platform pack code %q", nonPlatformID)
	}
	for id := range outCfg.Outcomes {
		if !v.Values[id] {
			t.Errorf("policy-codes missing live approval outcome %q", id)
		}
	}
	for id := range retDoc.RetiredCodes {
		if !v.Retired[id] || v.Values[id] {
			t.Errorf("retired code %q must appear only in Retired, not active Values", id)
		}
	}

	// Mismatch direction 1: deleting a non-platform pack declaration must fail (missing in packs).
	shrunkPacks := maps.Clone(packIDs)
	delete(shrunkPacks, nonPlatformID)
	if _, _, err := parsePolicyCodesCatalog(regBytes, outBytes, retBytes, shrunkPacks); err == nil {
		t.Fatal("deleting a pack policy declaration must fail rather than silently shrinking policy-codes")
	}

	// Mismatch direction 2: an extra pack declaration absent from guidance_registry.json must fail (missing in registry).
	extraPacks := maps.Clone(packIDs)
	extraPacks["UNREGISTERED_SYNTHETIC_POLICY_CODE"] = true
	if _, _, err := parsePolicyCodesCatalog(regBytes, outBytes, retBytes, extraPacks); err == nil {
		t.Fatal("pack policy declaration missing from guidance_registry.json must fail")
	}

	// Empty hint_codes in registry must fail.
	if _, _, err := parsePolicyCodesCatalog([]byte(`{"hint_codes":{}}`), outBytes, retBytes, packIDs); err == nil {
		t.Fatal("empty hint_codes in guidance registry must fail")
	}

	// Omitting approval outcomes must fail.
	if _, _, err := parsePolicyCodesCatalog(regBytes, []byte("approval_outcomes: {}\n"), retBytes, packIDs); err == nil {
		t.Fatal("empty approval outcomes must fail")
	}

	// Overlapping retired and live code must fail (using dynamically discovered nonPlatformID).
	overlapRetired := []byte("retired_codes:\n  " + nonPlatformID + ":\n    ui_visibility: normal\n")
	if _, _, err := parsePolicyCodesCatalog(regBytes, outBytes, overlapRetired, packIDs); err == nil {
		t.Fatal("overlap between retired_codes and active policy codes must fail")
	}
}
