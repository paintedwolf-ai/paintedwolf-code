package llm

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/pkg/api"
	"gopkg.in/yaml.v3"
)

// Exclude an unsupported rule as a unit. Device edits retain the source for repair.
func supportedDeviceRules[T interface {
	ModelIDs() modelinfo.ModelIDRuleSpec
}](warnings *[]api.ModelRuleWarning, table api.ModelRuleTable, rules []T) []T {
	kept := make([]T, 0, len(rules))
	for i, rule := range rules {
		spec := rule.ModelIDs()
		notice := api.ModelRuleWarning{Table: table, Index: i}
		switch {
		case spec.LegacyMatch != nil:
			notice.Reason = api.ModelRuleWarningReasonUnsupportedSubstring
		case spec.Exact != nil && len(spec.Exact) == 0:
			notice.Reason = api.ModelRuleWarningReasonEmptyExact
		default:
			kept = append(kept, rule)
			continue
		}
		*warnings = append(*warnings, notice)
	}
	return kept
}

// A null YAML slice decodes like an absent key. Preserve presence so an edit
// cannot activate the other selectors of a skipped rule.
func (cfg *ProviderConfig) preserveSelectorKeys(data []byte) error {
	if len(cfg.ModelThinking)+len(cfg.ModelCutoff)+len(cfg.ModelPromptCache) == 0 {
		return nil
	}
	var tables map[api.ModelRuleTable]yaml.Node
	if err := yaml.Unmarshal(data, &tables); err != nil {
		return err
	}
	for _, table := range api.AllModelRuleTableValues() {
		node, ok := tables[table]
		if !ok {
			continue
		}
		var keys []struct {
			Match yaml.Node `yaml:"match"`
			Exact yaml.Node `yaml:"exact"`
		}
		if err := node.Decode(&keys); err != nil {
			return err
		}
		for i, key := range keys {
			var match *modelinfo.DeviceSelector
			switch {
			case table == api.ModelRuleTableModelThinking && i < len(cfg.ModelThinking):
				match = &cfg.ModelThinking[i].LegacyMatch
			case table == api.ModelRuleTableModelCutoff && i < len(cfg.ModelCutoff):
				match = &cfg.ModelCutoff[i].LegacyMatch
			case table == api.ModelRuleTableModelPromptCache && i < len(cfg.ModelPromptCache):
				rule := &cfg.ModelPromptCache[i]
				match = &rule.LegacyMatch
				if key.Exact.Kind != 0 && rule.Exact == nil {
					rule.Exact = modelinfo.DeviceSelector{}
				}
			default:
				return fmt.Errorf("unresolved provider rule %s[%d]", table, i)
			}
			if key.Match.Kind != 0 && *match == nil {
				*match = modelinfo.DeviceSelector{}
			}
		}
	}
	return nil
}
