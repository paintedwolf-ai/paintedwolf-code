package vocabsets

import (
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"gopkg.in/yaml.v3"
)

// A validated assignment is authoritative only at the field that declared it.
func bindCatalogSelections(r *invariants.Run, file string, doc *yaml.Node, sets []LiteralSet) {
	var selections map[string][]string
	switch file {
	case "lycaon/config/" + config.NativeTools.String():
		selections = nativeToolSelections(r, doc)
	case "lycaon/config/" + config.Providers.String():
		selections = promptCacheSelections(r, doc)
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

func nativeToolSelections(r *invariants.Run, doc *yaml.Node) map[string][]string {
	var tools nativemanifest.Config
	r.Must(doc.Decode(&tools))
	r.Must(tools.ValidateFamilies())
	r.Must(tools.ValidateMultiRoot(tools.KnownTool))
	r.Must(tools.ValidateToolClasses(tools.KnownTool))
	r.Must(tools.ValidateBoundedInProcess(tools.KnownTool))
	r.Must(tools.ValidateDetachAfterBudget(tools.KnownTool))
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
		Rules    []providerprofile.PromptCacheRule           `yaml:"model_prompt_cache"`
	}
	r.Must(doc.Decode(&catalog))
	r.Must(providerprofile.ValidatePromptCache(catalog.Profiles, catalog.Rules))
	selections := map[string][]string{}
	for i, rule := range catalog.Rules {
		selections[fmt.Sprintf("/model_prompt_cache/%d/profiles", i)] = rule.Profiles
	}
	return selections
}
