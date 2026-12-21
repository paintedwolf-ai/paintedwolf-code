package vocabsets

import (
	"bytes"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"gopkg.in/yaml.v3"
)

// A validated assignment is authoritative only at the field that declared it.
func bindCatalogSelections(r *invariants.Run, file string, doc *yaml.Node, sets []LiteralSet) {
	var selections map[string][]string
	switch file {
	case "lycaon/config/" + config.NativeTools.String(), "lycaon/config/" + config.NativeOperations.String():
		selections = nativeToolSelections(r, doc)
	case "lycaon/config/" + config.Providers.String():
		selections = promptCacheSelections(r, doc)
	case "lycaon/config/" + config.RetiredPolicyCodes.String():
		selections = retiredCodeSuccessors(r, file)
	default:
		return
	}
	for i, set := range sets {
		values, ok := selections[set.Location]
		if ok && slices.Equal(invariants.SortedMembers(values), set.Members) {
			sets[i].Declaration = file + "#" + set.Location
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
	bind("/multi_root", tools.MultiRoot)
	bind("/tool_classes", tools.ToolClasses)
	return selections
}

func promptCacheSelections(r *invariants.Run, doc *yaml.Node) map[string][]string {
	var catalog struct {
		Profiles map[string]providerprofile.PromptCachePolicy `yaml:"prompt_cache_profiles"`
		Rules    []providerprofile.PromptCacheRule            `yaml:"model_prompt_cache"`
	}
	r.Must(doc.Decode(&catalog))
	r.Must(providerprofile.ValidatePromptCache(catalog.Profiles, catalog.Rules))
	selections := map[string][]string{}
	for i, rule := range catalog.Rules {
		seg := fmt.Sprintf("%d", i)
		if len(rule.Prefixes) > 0 && rule.Prefixes[0] != "" {
			seg = rule.Prefixes[0]
		}
		selections[invariants.YAMLChild("/model_prompt_cache", seg)+"/profiles"] = rule.Profiles
	}
	return selections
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
