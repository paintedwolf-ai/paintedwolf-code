package vocabsets

import (
	"bytes"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"gopkg.in/yaml.v3"
)

// A validated assignment is authoritative only at the field that declared it.
func bindCatalogSelections(r *invariants.Run, file string, doc *yaml.Node, sets []LiteralSet) {
	var selections map[string][]string
	var nonSets map[string]string
	switch file {
	case "lycaon/config/" + config.NativeTools.String(), "lycaon/config/" + config.NativeOperations.String():
		selections = nativeToolSelections(r, doc)
	case "lycaon/config/" + config.Providers.String():
		selections, nonSets = providerCatalogSelections(r, doc)
	case "lycaon/config/" + config.ScannersList.String(), "lycaon/config/" + config.ScannerCatalog.String():
		selections = scannerCatalogSelections(r, file, doc)
	case "lycaon/config/" + config.ModelRoleExclusions.String():
		selections, nonSets = modelRoleExclusionSelections(r, file, doc)
	case "lycaon/config/" + config.RetiredPolicyCodes.String():
		selections = retiredCodeSuccessors(r, file)
	default:
		return
	}
	for i, set := range sets {
		values, ok := selections[set.Location]
		if ok && slices.Equal(invariants.SortedMembers(values), set.Members) {
			sets[i].Declaration = file + "#" + set.Location
			if reason, ok := nonSets[set.Location]; ok {
				sets[i].NonSet = reason
			}
		}
	}
}

func validateNativeSelections(r *invariants.Run) {
	// Both manifests contribute members to the same classifications.
	for _, source := range []config.Rel{config.NativeTools, config.NativeOperations} {
		data, err := config.Read(source)
		r.Must(err)
		if !bytes.Equal(data, r.Bytes("lycaon/config/"+source.String())) {
			r.Fatalf("loaded manifest differs from source %s", source)
		}
	}
	merged, err := nativemanifest.Load()
	r.Must(err)
	r.Must(merged.ValidateFamilies())
	r.Must(merged.ValidateMultiRoot(merged.KnownTool))
	r.Must(merged.ValidateToolClasses(merged.KnownTool))
	r.Must(merged.ValidateBoundedInProcess(merged.KnownTool))
	r.Must(merged.ValidateDetachAfterBudget(merged.KnownTool))
}

func nativeToolSelections(r *invariants.Run, doc *yaml.Node) map[string][]string {
	var tools nativemanifest.Config
	r.Must(doc.Decode(&tools))
	selections := map[string][]string{
		"/bounded_in_process":  tools.BoundedInProcess,
		"/detach_after_budget": tools.DetachAfterBudget,
	}
	bind := func(field string, groups map[string][]string) {
		for name, members := range groups {
			selections[invariants.YAMLChild(field, name)] = members
		}
	}
	bind("/families", tools.Families)
	bind("/resource_implied", tools.ResourceImplied)
	bind("/resource_launchers", tools.LaunchersByResource)
	bind("/multi_root", tools.MultiRoot)
	bind("/tool_classes", tools.ToolClasses)
	return selections
}

func providerCatalogSelections(r *invariants.Run, doc *yaml.Node) (map[string][]string, map[string]string) {
	var catalog struct {
		Profiles map[string]providerprofile.PromptCachePolicy `yaml:"prompt_cache_profiles"`
		Rules    []providerprofile.PromptCacheRule            `yaml:"model_prompt_cache"`
		Thinking []modelinfo.ThinkingRule                     `yaml:"model_thinking"`
	}
	r.Must(doc.Decode(&catalog))
	r.Must(providerprofile.ValidatePromptCache(catalog.Profiles, catalog.Rules))
	selections := map[string][]string{}
	nonSets := map[string]string{}
	for i, rule := range catalog.Rules {
		selections[fmt.Sprintf("/model_prompt_cache/%d/profiles", i)] = rule.Profiles
	}
	for i, rule := range catalog.Thinking {
		if rule.Controls == nil || len(rule.Controls.Efforts) == 0 {
			continue
		}
		for _, effort := range rule.Controls.Efforts {
			if strings.TrimSpace(effort) == "" {
				r.Fatalf("providers.yaml: model_thinking[%d] contains empty effort", i)
			}
		}
		loc := fmt.Sprintf("/model_thinking/%d/controls/efforts", i)
		selections[loc] = rule.Controls.Efforts
		nonSets[loc] = "validated model thinking effort controls"
	}
	return selections, nonSets
}

func scannerCatalogSelections(r *invariants.Run, file string, doc *yaml.Node) map[string][]string {
	var catalog struct {
		Scanners []struct {
			ID         string   `yaml:"id"`
			Categories []string `yaml:"categories"`
		} `yaml:"scanners"`
	}
	r.Must(doc.Decode(&catalog))
	categories, ok := invariants.Vocabularies(r.Corpus).ByName("ScanCategory")
	if !ok {
		r.Fatalf("ScanCategory vocabulary is not declared")
	}
	selections := map[string][]string{}
	for i, scanner := range catalog.Scanners {
		if strings.TrimSpace(scanner.ID) == "" {
			r.Fatalf("%s: scanners[%d] missing id", file, i)
		}
		for _, cat := range scanner.Categories {
			if !categories.Values[cat] {
				r.Fatalf("%s: scanner %q names undeclared ScanCategory %q", file, scanner.ID, cat)
			}
		}
		if len(scanner.Categories) > 0 {
			selections[fmt.Sprintf("/scanners/%d/categories", i)] = scanner.Categories
		}
	}
	return selections
}

func modelRoleExclusionSelections(r *invariants.Run, file string, doc *yaml.Node) (map[string][]string, map[string]string) {
	var catalog struct {
		Rules []struct {
			ID        string   `yaml:"id"`
			Providers []string `yaml:"providers"`
			Roles     []string `yaml:"roles"`
		} `yaml:"rules"`
	}
	r.Must(doc.Decode(&catalog))
	providers, ok := invariants.Vocabularies(r.Corpus).ByName("provider-kinds")
	if !ok {
		r.Fatalf("provider-kinds vocabulary is not declared")
	}
	selections := map[string][]string{}
	nonSets := map[string]string{}
	for i, rule := range catalog.Rules {
		if strings.TrimSpace(rule.ID) == "" {
			r.Fatalf("%s: rules[%d] missing id", file, i)
		}
		for _, kind := range rule.Providers {
			if !providers.Values[kind] {
				r.Fatalf("%s: rule %q names undeclared provider kind %q", file, rule.ID, kind)
			}
		}
		if len(rule.Providers) > 0 {
			selections[fmt.Sprintf("/rules/%d/providers", i)] = rule.Providers
		}
		if len(rule.Roles) > 0 {
			for _, role := range rule.Roles {
				if strings.TrimSpace(role) == "" {
					r.Fatalf("%s: rule %q contains empty role", file, rule.ID)
				}
			}
			loc := fmt.Sprintf("/rules/%d/roles", i)
			selections[loc] = rule.Roles
			nonSets[loc] = "validated model role exclusion scope"
		}
	}
	return selections, nonSets
}

// Each retired code chooses the live codes that replace it.
func retiredCodeSuccessors(r *invariants.Run, file string) map[string][]string {
	rows, err := policycode.ParseRetired(r.Bytes(file))
	r.Must(err)
	codes, ok := invariants.Vocabularies(r.Corpus).ByName("policy-codes")
	if !ok {
		r.Fatalf("policy-codes vocabulary is not declared")
	}
	selections := map[string][]string{}
	for id, row := range rows {
		for _, successor := range row.Successors {
			if !codes.Values[successor] {
				r.Fatalf("%s: retired code %s names successor %q, which is not a live policy code", file, id, successor)
			}
		}
		selections[invariants.YAMLChild(invariants.YAMLChild("/retired_codes", id), "successors")] = row.Successors
	}
	return selections
}
