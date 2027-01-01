package policycode

import (
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/pkg/api"
)

// Vocabulary is the declared set of policy categories, severities and emit
// channels, each with the result visibility it implies.
type Vocabulary struct {
	Categories   map[string]VocabularyValue `yaml:"categories"`
	Severities   map[string]VocabularyValue `yaml:"severities"`
	EmitChannels map[string]VocabularyValue `yaml:"emit_channels"`
}

// VocabularyValue is one declared value. Only a category declares an
// isolation disposition: the disposition of an isolation code in it.
type VocabularyValue struct {
	UIVisibility         api.ToolResultUiVisibility `yaml:"ui_visibility"`
	IsolationDisposition string                     `yaml:"isolation_disposition"`
}

// Metadata is the host metadata one code declares.
type Metadata struct {
	Category string
	Severity string
	Emit     string
}

// LoadVocabulary reads the stock policy vocabulary. Generated codes carry the
// visibility it gives, so it ignores config overlays: a registry row and the
// generated value of one code always agree.
var LoadVocabulary = sync.OnceValues(func() (*Vocabulary, error) {
	raw, err := config.ReadEmbedded(config.PolicyVocabulary)
	if err != nil {
		return nil, err
	}
	return ParseVocabulary(raw)
})

// ParseVocabulary validates the policy metadata and visibility rules of a single release.
func ParseVocabulary(raw []byte) (*Vocabulary, error) {
	var v Vocabulary
	if err := config.DecodeYAML(raw, &v); err != nil {
		return nil, fmt.Errorf("policy vocabulary: %w", err)
	}
	if err := v.validate(); err != nil {
		return nil, err
	}
	return &v, nil
}

func (v *Vocabulary) validate() error {
	for key, values := range map[string]map[string]VocabularyValue{"categories": v.Categories, "severities": v.Severities, "emit_channels": v.EmitChannels} {
		if len(values) == 0 {
			return fmt.Errorf("policy vocabulary: %s declares no values", key)
		}
		for name, value := range values {
			if value.UIVisibility != api.ToolResultUiVisibilityNormal && value.UIVisibility != api.ToolResultUiVisibilityBenign {
				return fmt.Errorf("policy vocabulary: %s.%s: ui_visibility %q is not a tool result visibility", key, name, value.UIVisibility)
			}
			if key != "categories" && value.IsolationDisposition != "" {
				return fmt.Errorf("policy vocabulary: %s.%s: only a category declares an isolation disposition", key, name)
			}
		}
	}
	return nil
}

// EmitChannel is the part of the emit value that the policy vocabulary
// declares. The rest names the place in the host that raised the code.
func (m Metadata) EmitChannel() string {
	channel, _, _ := strings.Cut(strings.TrimSpace(m.Emit), ":")
	return channel
}

// Visibility returns the result visibility m implies: benign when any present
// field (category, severity, or emit channel) declares benign, otherwise
// normal. It refuses any undeclared value. Installed packs from released
// builds may omit category; when category is omitted, visibility is still
// decided by any present severity or emit channel, defaulting to normal only
// when none of the present fields declare benign.
func (v *Vocabulary) Visibility(m Metadata) (api.ToolResultUiVisibility, error) {
	category := strings.TrimSpace(m.Category)
	values := []api.ToolResultUiVisibility{}
	pick := func(kind string, declared map[string]VocabularyValue, name string) error {
		if name == "" {
			return nil
		}
		value, ok := declared[name]
		if !ok {
			return fmt.Errorf("unknown %s %q", kind, name)
		}
		values = append(values, value.UIVisibility)
		return nil
	}
	if err := pick("category", v.Categories, category); err != nil {
		return "", err
	}
	if err := pick("severity", v.Severities, strings.TrimSpace(m.Severity)); err != nil {
		return "", err
	}
	if err := pick("emit channel", v.EmitChannels, m.EmitChannel()); err != nil {
		return "", err
	}
	for _, value := range values {
		if value == api.ToolResultUiVisibilityBenign {
			return value, nil
		}
	}
	return api.ToolResultUiVisibilityNormal, nil
}

// RetiredCode is one retired code: the visibility a persisted result with it
// keeps, and what an agent uses instead. A successor is either live codes or a
// content contract the agent-public retirement record declares.
type RetiredCode struct {
	UIVisibility      api.ToolResultUiVisibility `yaml:"ui_visibility"`
	Successors        []string                   `yaml:"successors"`
	SuccessorContract *SuccessorContract         `yaml:"successor_contract"`
}

// SuccessorContract names a versioned content contract.
type SuccessorContract struct {
	ContentContract string `yaml:"content_contract"`
	Version         int    `yaml:"version"`
}

// ParseRetired reads the retired code catalog, the one record of retired
// policy codes.
func ParseRetired(raw []byte) (map[string]RetiredCode, error) {
	var doc struct {
		RetiredCodes map[string]RetiredCode `yaml:"retired_codes"`
	}
	if err := config.DecodeYAML(raw, &doc); err != nil {
		return nil, fmt.Errorf("retired policy codes: %w", err)
	}
	if doc.RetiredCodes == nil {
		return nil, fmt.Errorf("missing retired_codes mapping")
	}
	for id, row := range doc.RetiredCodes {
		if id == "" || id != strings.TrimSpace(id) {
			return nil, fmt.Errorf("invalid retired policy code %q", id)
		}
		if row.UIVisibility != api.ToolResultUiVisibilityNormal && row.UIVisibility != api.ToolResultUiVisibilityBenign {
			return nil, fmt.Errorf("retired policy code %s: ui_visibility %q is not a tool result visibility", id, row.UIVisibility)
		}
		if len(row.Successors) > 0 && row.SuccessorContract != nil {
			return nil, fmt.Errorf("retired policy code %s names both successor codes and a successor contract", id)
		}
		for _, successor := range row.Successors {
			if successor == "" || successor != strings.TrimSpace(successor) {
				return nil, fmt.Errorf("retired policy code %s: invalid successor %q", id, successor)
			}
		}
	}
	return doc.RetiredCodes, nil
}
