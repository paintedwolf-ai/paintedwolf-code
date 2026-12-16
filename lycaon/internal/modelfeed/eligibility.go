package modelfeed

import (
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
)

// FamilyExclusion is one model-feed-exclusions.yaml rule.
type FamilyExclusion struct {
	ID       string   `yaml:"id"`
	Families []string `yaml:"families"`
	Reason   string   `yaml:"reason"`
	Evidence string   `yaml:"evidence"`
}

type familyExclusions struct {
	Rules []FamilyExclusion `yaml:"rules"`
}

var (
	exclusionsMu  sync.Mutex
	exclusionsGen uint64
	exclusions    map[string]FamilyExclusion
	exclusionsErr error
)

// LoadFamilyExclusions reads the feed family exclusions, keyed by family.
func LoadFamilyExclusions() (map[string]FamilyExclusion, error) {
	gen := config.SourceGeneration()
	exclusionsMu.Lock()
	defer exclusionsMu.Unlock()
	if (exclusions != nil || exclusionsErr != nil) && gen == exclusionsGen {
		return exclusions, exclusionsErr
	}
	exclusions, exclusionsErr = readFamilyExclusions()
	exclusionsGen = gen
	return exclusions, exclusionsErr
}

func readFamilyExclusions() (map[string]FamilyExclusion, error) {
	data, err := config.Read(config.ModelFeedExclusions)
	if err != nil {
		return nil, fmt.Errorf("read model feed exclusions: %w", err)
	}
	var doc familyExclusions
	if err := config.DecodeYAML(data, &doc); err != nil {
		return nil, fmt.Errorf("parse model feed exclusions: %w", err)
	}
	byFamily := map[string]FamilyExclusion{}
	ids := map[string]bool{}
	for _, rule := range doc.Rules {
		if rule.ID == "" || ids[rule.ID] || len(rule.Families) == 0 || strings.TrimSpace(rule.Reason) == "" || strings.TrimSpace(rule.Evidence) == "" {
			return nil, fmt.Errorf("model feed exclusion %q requires a unique id, families, reason and evidence", rule.ID)
		}
		ids[rule.ID] = true
		for _, family := range rule.Families {
			if family == "" || family != strings.ToLower(strings.TrimSpace(family)) {
				return nil, fmt.Errorf("model feed exclusion %q: family %q must be lowercase without surrounding space", rule.ID, family)
			}
			if other, dup := byFamily[family]; dup {
				return nil, fmt.Errorf("model feed exclusions %q and %q both list family %q", other.ID, rule.ID, family)
			}
			byFamily[family] = rule
		}
	}
	return byFamily, nil
}

// ConversationEligible requires text output, assistant capability metadata,
// and a family no exclusion lists. While the exclusions cannot be read, no
// feed model is eligible.
func ConversationEligible(m Model) bool {
	if !outputContainsText(m.Modalities.Output) {
		return false
	}
	if imageOnly(m.Modalities.Output) {
		return false
	}
	if excludedFamily(m) {
		return false
	}
	return assistantSignal(m)
}

func excludedFamily(m Model) bool {
	byFamily, err := LoadFamilyExclusions()
	if err != nil {
		return true
	}
	_, excluded := byFamily[strings.ToLower(strings.TrimSpace(m.Family))]
	return excluded
}

func outputContainsText(outputs []string) bool {
	for _, o := range outputs {
		if strings.EqualFold(strings.TrimSpace(o), "text") {
			return true
		}
	}
	return false
}

func imageOnly(outputs []string) bool {
	outs := normalizeOutputs(outputs)
	return len(outs) == 1 && outs[0] == "image"
}

func normalizeOutputs(outputs []string) []string {
	out := make([]string, 0, len(outputs))
	for _, o := range outputs {
		o = strings.ToLower(strings.TrimSpace(o))
		if o == "" {
			continue
		}
		out = append(out, o)
	}
	return out
}

func assistantSignal(m Model) bool {
	if m.ToolCall != nil && *m.ToolCall || m.Temperature || m.Reasoning != nil && *m.Reasoning {
		return true
	}
	return m.StructuredOutput != nil && *m.StructuredOutput
}
