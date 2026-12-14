package invariants

import (
	"fmt"
	"path"
	"strings"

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
	const dir = "lycaon/config/packs/painted-wolf/platform/policy"
	files := c.Tree(dir, ".yaml", ".yml")
	vals := make(map[string]bool, len(files))
	for _, f := range files {
		var doc struct {
			ID string `yaml:"id"`
		}
		if err := yaml.Unmarshal(f.Bytes(), &doc); err != nil {
			return nil, fmt.Errorf("parse %s/%s: %w", dir, f.Rel, err)
		}
		id := strings.TrimSpace(doc.ID)
		if id == "" {
			id = strings.TrimSuffix(path.Base(f.Rel), path.Ext(f.Rel))
		}
		if id != "" {
			vals[id] = true
		}
	}
	if len(vals) < 2 {
		return nil, fmt.Errorf("policy codes catalog loaded only %d entries", len(vals))
	}
	return &Vocabulary{
		Name:      "policy-codes",
		Kind:      "catalog",
		Source:    dir,
		Values:    vals,
		GoPackage: "internal/guidance",
		LoaderPrefixes: []string{
			dir,
			"lycaon/cmd/codegen-guidance-registry",
			"lycaon/internal/guidance",
			"lycaon/internal/policycode",
		},
	}, nil
}

func loadProviderKindsCatalog(c *Corpus) (*Vocabulary, error) {
	const src = "lycaon/config/packs/painted-wolf/platform/host/providers.yaml"
	var doc struct {
		Providers []struct {
			Kind string `yaml:"kind"`
		} `yaml:"providers"`
	}
	if err := yaml.Unmarshal(c.Bytes(src), &doc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", src, err)
	}
	vals := map[string]bool{}
	for _, p := range doc.Providers {
		if p.Kind != "" {
			vals[p.Kind] = true
		}
	}
	if len(vals) < 2 {
		return nil, fmt.Errorf("provider kinds catalog loaded only %d entries", len(vals))
	}
	return &Vocabulary{
		Name:      "provider-kinds",
		Kind:      "catalog",
		Source:    src,
		Values:    vals,
		GoPackage: "internal/llm",
		LoaderPrefixes: []string{
			src,
			"lycaon/internal/llm/providerkind",
			"lycaon/internal/llm/providerprofile",
			"lycaon/internal/llm/providers",
		},
	}, nil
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
