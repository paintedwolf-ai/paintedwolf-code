package invariants

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/approvaloutcome"
	"gopkg.in/yaml.v3"
)

func loadCatalogVocabs(c *Corpus) ([]*Vocabulary, error) {
	loaders := []func(*Corpus) (*Vocabulary, error){
		loadToolNamesCatalog,
		loadPolicyCodesCatalog,
		loadProviderKindsCatalog,
		func(c *Corpus) (*Vocabulary, error) {
			return loadTopLevelKeysCatalog(c,
				"coordinator-surfaces",
				"lycaon/config/packs/painted-wolf/platform/host/coordinator-surfaces.yaml",
				"internal/coordinator/surfacecatalog",
				[]string{"lycaon/internal/coordinator/surfacecatalog", "lycaon/config/packs/painted-wolf/platform/host/coordinator-surfaces.yaml"},
			)
		},
		func(c *Corpus) (*Vocabulary, error) {
			return loadNestedMapKeysCatalog(c,
				"session-postures",
				"lycaon/config/packs/painted-wolf/platform/host/session-postures.yaml",
				"postures",
				"internal/sessionposture",
				[]string{"lycaon/internal/sessionposture", "lycaon/config/packs/painted-wolf/platform/host/session-postures.yaml"},
			)
		},
		func(c *Corpus) (*Vocabulary, error) {
			return loadNestedMapKeysCatalog(c,
				"evidence-kinds",
				"lycaon/config/packs/painted-wolf/platform/guidance/evidence-kinds.yaml",
				"evidence_kinds",
				"internal/evidence",
				[]string{"lycaon/internal/evidence", "lycaon/config/packs/painted-wolf/platform/guidance/evidence-kinds.yaml"},
			)
		},
		loadWebResearchProvidersCatalog,
	}

	out := make([]*Vocabulary, 0, len(loaders))
	for _, load := range loaders {
		v, err := load(c)
		if err != nil {
			return nil, err
		}
		if v != nil {
			out = append(out, v)
		}
	}
	return out, nil
}

func loadToolNamesCatalog(c *Corpus) (*Vocabulary, error) {
	const nativePath = "lycaon/config/packs/painted-wolf/platform/tools/native-tools.yaml"
	const lycaonPath = "lycaon/config/packs/painted-wolf/platform/tools/lycaon-tools.yaml"

	var nativeDoc struct {
		Native map[string][]string `yaml:"native"`
	}
	if err := yaml.Unmarshal(c.Bytes(nativePath), &nativeDoc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", nativePath, err)
	}
	var lycaonDoc struct {
		Tools []string `yaml:"tools"`
	}
	if err := yaml.Unmarshal(c.Bytes(lycaonPath), &lycaonDoc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", lycaonPath, err)
	}

	vals := map[string]bool{}
	for _, list := range nativeDoc.Native {
		for _, id := range list {
			if id != "" {
				vals[id] = true
			}
		}
	}
	for _, id := range lycaonDoc.Tools {
		if id != "" {
			vals[id] = true
		}
	}
	if len(vals) < 2 {
		return nil, fmt.Errorf("tool names catalog loaded only %d entries", len(vals))
	}
	return &Vocabulary{
		Name:      "tool-names",
		Kind:      "catalog",
		Source:    nativePath,
		Values:    vals,
		GoPackage: "internal/toolcontract",
		LoaderPrefixes: []string{
			"lycaon/config/packs/painted-wolf/platform/tools",
			"lycaon/cmd/codegen-native-tool-contracts",
			"lycaon/internal/toolcontract",
			"lycaon/internal/toolpresentation",
		},
	}, nil
}

func loadPolicyCodesCatalog(c *Corpus) (*Vocabulary, error) {
	const registryPath = "schemas/guidance_registry.json"
	const outcomesPath = "lycaon/config/packs/painted-wolf/security/host/approval-outcome-codes.yaml"
	const retiredPath = "lycaon/config/packs/painted-wolf/platform/host/retired-policy-codes.yaml"
	const packsRoot = "lycaon/config/packs/painted-wolf"

	files := c.Tree(packsRoot, ".yaml", ".yml")
	packPolicyIDs := map[string]bool{}
	for _, f := range files {
		if match, _ := path.Match("*/policy/*.yaml", f.Rel); !match {
			continue
		}
		var doc struct {
			ID string `yaml:"id"`
		}
		if err := yaml.Unmarshal(f.Bytes(), &doc); err != nil {
			return nil, fmt.Errorf("parse %s/%s: %w", packsRoot, f.Rel, err)
		}
		id := strings.TrimSpace(doc.ID)
		if id == "" {
			return nil, fmt.Errorf("%s/%s: policy declaration missing id", packsRoot, f.Rel)
		}
		if packPolicyIDs[id] {
			return nil, fmt.Errorf("%s/%s: duplicate policy id %q", packsRoot, f.Rel, id)
		}
		packPolicyIDs[id] = true
	}

	vals, retired, err := parsePolicyCodesCatalog(c.Bytes(registryPath), c.Bytes(outcomesPath), c.Bytes(retiredPath), packPolicyIDs)
	if err != nil {
		return nil, err
	}
	return &Vocabulary{
		Name:      "policy-codes",
		Kind:      "catalog",
		Source:    registryPath,
		Values:    vals,
		Retired:   retired,
		GoPackage: "internal/policycode",
		LoaderPrefixes: []string{
			registryPath,
			outcomesPath,
			retiredPath,
			"lycaon/cmd/codegen-guidance-registry",
			"lycaon/cmd/codegen-policy-codes",
			"lycaon/internal/guidance",
			"lycaon/internal/policycode",
			"lycaon/internal/approvaloutcome",
		},
	}, nil
}

func parsePolicyCodesCatalog(registryRaw, outcomesRaw, retiredRaw []byte, packPolicyIDs map[string]bool) (map[string]bool, map[string]bool, error) {
	var reg struct {
		HintCodes map[string]json.RawMessage `json:"hint_codes"`
	}
	if err := json.Unmarshal(registryRaw, &reg); err != nil {
		return nil, nil, fmt.Errorf("parse guidance registry: %w", err)
	}
	if len(reg.HintCodes) == 0 {
		return nil, nil, fmt.Errorf("guidance registry declares no hint_codes")
	}
	if len(packPolicyIDs) == 0 {
		return nil, nil, fmt.Errorf("stock policy packs declare no policy files")
	}

	var missingInRegistry, missingInPacks []string
	for id := range packPolicyIDs {
		if _, ok := reg.HintCodes[id]; !ok {
			missingInRegistry = append(missingInRegistry, id)
		}
	}
	for id := range reg.HintCodes {
		if !packPolicyIDs[id] {
			missingInPacks = append(missingInPacks, id)
		}
	}
	if len(missingInRegistry) > 0 || len(missingInPacks) > 0 {
		sort.Strings(missingInRegistry)
		sort.Strings(missingInPacks)
		return nil, nil, fmt.Errorf("guidance registry and stock pack policy declarations diverge (missing in registry: %v; missing in packs: %v)", missingInRegistry, missingInPacks)
	}

	var outcomesCfg approvaloutcome.Config
	if err := config.DecodeYAML(outcomesRaw, &outcomesCfg); err != nil {
		return nil, nil, fmt.Errorf("parse approval outcomes: %w", err)
	}
	if err := approvaloutcome.ValidateRows(context.Background(), &outcomesCfg); err != nil {
		return nil, nil, fmt.Errorf("validate approval outcomes: %w", err)
	}
	if len(outcomesCfg.Outcomes) == 0 {
		return nil, nil, fmt.Errorf("approval outcome catalog declares no outcomes")
	}

	vals := make(map[string]bool, len(reg.HintCodes)+len(outcomesCfg.Outcomes))
	for id := range reg.HintCodes {
		vals[id] = true
	}
	for id := range outcomesCfg.Outcomes {
		vals[id] = true
	}

	var retiredDoc struct {
		RetiredCodes map[string]yaml.Node `yaml:"retired_codes"`
	}
	if err := config.DecodeYAML(retiredRaw, &retiredDoc); err != nil {
		return nil, nil, fmt.Errorf("parse retired policy codes: %w", err)
	}
	retired := make(map[string]bool, len(retiredDoc.RetiredCodes))
	for id := range retiredDoc.RetiredCodes {
		if vals[id] {
			return nil, nil, fmt.Errorf("retired policy code %s is also declared active", id)
		}
		retired[id] = true
	}
	return vals, retired, nil
}

func loadProviderKindsCatalog(c *Corpus) (*Vocabulary, error) {
	const src = "lycaon/config/packs/painted-wolf/platform/host/provider-kinds.yaml"
	vals, err := parseProviderKindsCatalog(c.Bytes(src))
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", src, err)
	}
	return &Vocabulary{
		Name:      "provider-kinds",
		Kind:      "catalog",
		Source:    src,
		Values:    vals,
		GoPackage: "internal/llm",
		LoaderPrefixes: []string{
			src,
			"lycaon/config/packs/painted-wolf/platform/host/providers.yaml",
			"lycaon/internal/llm/providerkind",
			"lycaon/internal/llm/providerprofile",
			"lycaon/internal/llm/providers",
		},
	}, nil
}

func parseProviderKindsCatalog(raw []byte) (map[string]bool, error) {
	var doc struct {
		Kinds map[string]yaml.Node `yaml:"kinds"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	vals := make(map[string]bool, len(doc.Kinds))
	for kind := range doc.Kinds {
		if strings.TrimSpace(kind) != "" {
			vals[kind] = true
		}
	}
	if len(vals) < 2 {
		return nil, fmt.Errorf("provider kinds catalog loaded only %d entries", len(vals))
	}
	return vals, nil
}

func loadTopLevelKeysCatalog(c *Corpus, name, src, goPkg string, loaders []string) (*Vocabulary, error) {
	var raw map[string]yaml.Node
	if err := yaml.Unmarshal(c.Bytes(src), &raw); err != nil {
		return nil, fmt.Errorf("parse %s: %w", src, err)
	}
	vals := make(map[string]bool, len(raw))
	for k := range raw {
		if k != "" {
			vals[k] = true
		}
	}
	if len(vals) < 2 {
		return nil, fmt.Errorf("%s catalog loaded only %d entries", name, len(vals))
	}
	return &Vocabulary{
		Name:           name,
		Kind:           "catalog",
		Source:         src,
		Values:         vals,
		GoPackage:      goPkg,
		LoaderPrefixes: loaders,
	}, nil
}

func loadNestedMapKeysCatalog(c *Corpus, name, src, key, goPkg string, loaders []string) (*Vocabulary, error) {
	var raw map[string]map[string]yaml.Node
	if err := yaml.Unmarshal(c.Bytes(src), &raw); err != nil {
		return nil, fmt.Errorf("parse %s: %w", src, err)
	}
	sub := raw[key]
	vals := make(map[string]bool, len(sub))
	for k := range sub {
		if k != "" {
			vals[k] = true
		}
	}
	if len(vals) < 2 {
		return nil, fmt.Errorf("%s catalog loaded only %d entries", name, len(vals))
	}
	return &Vocabulary{
		Name:           name,
		Kind:           "catalog",
		Source:         src,
		Values:         vals,
		GoPackage:      goPkg,
		LoaderPrefixes: loaders,
	}, nil
}

func loadWebResearchProvidersCatalog(c *Corpus) (*Vocabulary, error) {
	const src = "lycaon/config/packs/painted-wolf/web-research/host/web-research-providers.yaml"
	var doc struct {
		Providers []struct {
			ID string `yaml:"id"`
		} `yaml:"providers"`
	}
	if err := yaml.Unmarshal(c.Bytes(src), &doc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", src, err)
	}
	vals := map[string]bool{}
	for _, p := range doc.Providers {
		if p.ID != "" {
			vals[p.ID] = true
		}
	}
	if len(vals) < 2 {
		return nil, fmt.Errorf("web-research-providers catalog loaded only %d entries", len(vals))
	}
	return &Vocabulary{
		Name:      "web-research-providers",
		Kind:      "catalog",
		Source:    src,
		Values:    vals,
		GoPackage: "pkg/api",
		LoaderPrefixes: []string{
			src,
			"lycaon/cmd/codegen-web-research-catalog",
			"lycaon/pkg/api/webresearch_provider_ids.generated.go",
			"lycaon-den/src/settings/web-research-catalog.generated.ts",
		},
	}, nil
}
