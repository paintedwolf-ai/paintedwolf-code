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
	if len(wantDeclared) == 0 || !maps.Equal(v.Values, wantDeclared) {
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
	configured := 0
	for _, p := range instances.Providers {
		if p.Kind == "" {
			continue // An included provider may inherit its kind.
		}
		configured++
		if !v.Values[p.Kind] {
			t.Errorf("configured provider kind %q missing from provider-kinds vocabulary", p.Kind)
		}
	}
	if configured == 0 {
		t.Fatal("no configured provider kinds selected")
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
		if path.Base(path.Dir(f.Rel)) != "policy" {
			continue
		}
		var doc struct {
			ID string `yaml:"id"`
		}
		if err := yaml.Unmarshal(f.Bytes(), &doc); err != nil {
			t.Fatalf("parse %s/%s: %v", packsRoot, f.Rel, err)
		}
		id := strings.TrimSpace(doc.ID)
		if id == "" || packIDs[id] {
			t.Fatalf("missing or duplicate stock policy id %q at %s", id, f.Rel)
		}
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

	if len(reg.HintCodes) == 0 || len(outCfg.Outcomes) == 0 || len(retDoc.RetiredCodes) == 0 {
		t.Fatalf("empty stock selection: guidance=%d approval=%d retired=%d", len(reg.HintCodes), len(outCfg.Outcomes), len(retDoc.RetiredCodes))
	}
	active := make(map[string]bool)
	for id := range reg.HintCodes {
		active[id] = true
	}
	if !maps.Equal(active, packIDs) {
		t.Fatal("guidance registry and stock pack policy ids differ")
	}
	for id := range outCfg.Outcomes {
		if active[id] {
			t.Errorf("approval outcome %q also declared by a policy pack", id)
		}
		active[id] = true
	}
	retired := make(map[string]bool)
	for id := range retDoc.RetiredCodes {
		if active[id] {
			t.Errorf("retired policy %q also declared active", id)
		}
		retired[id] = true
	}
	if !maps.Equal(v.Values, active) || !maps.Equal(v.Retired, retired) {
		t.Fatalf("policy index differs from stock declarations: active=%d/%d retired=%d/%d", len(v.Values), len(active), len(v.Retired), len(retired))
	}
}
