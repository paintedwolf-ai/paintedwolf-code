package modelinfo

import (
	"fmt"
	"sync"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/tokenest"
)

// DefaultFallbackTrueWindow is used when YAML omits fallback_true_window.
const DefaultFallbackTrueWindow = 262144

// DefaultLocalFallbackTrueWindow is the conservative true-window fallback for
// local endpoints when no serving window can be discovered or declared.
const DefaultLocalFallbackTrueWindow = 32768

// ModelContextWindowRule maps exact model IDs or declared prefixes to a true
// context window.
type ModelContextWindowRule struct {
	Models        []string `yaml:"models,omitempty"`
	Prefixes      []string `yaml:"prefixes,omitempty"`
	LegacyMatch   []string `yaml:"match,omitempty"`
	ContextWindow int      `yaml:"context_window"`
	TextEncoding  string   `yaml:"text_encoding"`
}

// ModelContextWindows is the on-disk model-context-windows.yaml shape.
type ModelContextWindows struct {
	FallbackTrueWindow      int                      `yaml:"fallback_true_window"`
	LocalFallbackTrueWindow int                      `yaml:"local_fallback_true_window"`
	Windows                 []ModelContextWindowRule `yaml:"windows"`
}

var (
	bundledWindowsOnce sync.Once
	bundledWindows     ModelContextWindows
	bundledWindowsErr  error
)

// DefaultModelContextWindows returns the bundled true-window table.
// Fail-closed: panics if the bundled file cannot be loaded.
func DefaultModelContextWindows() ModelContextWindows {
	bundledWindowsOnce.Do(func() {
		bundledWindows, bundledWindowsErr = LoadModelContextWindows()
	})
	if bundledWindowsErr != nil {
		panic(bundledWindowsErr)
	}
	return bundledWindows
}

// LoadModelContextWindows reads the static true-window table. Missing/invalid fails closed.
func LoadModelContextWindows() (ModelContextWindows, error) {
	data, err := config.Read(config.ModelContextWindow)
	if err != nil {
		return ModelContextWindows{}, fmt.Errorf("read model context windows: %w", err)
	}
	return DecodeModelContextWindows(data)
}

// DecodeModelContextWindows parses and validates a model-context-windows YAML document.
func DecodeModelContextWindows(data []byte) (ModelContextWindows, error) {
	var doc ModelContextWindows
	if err := config.DecodeYAML(data, &doc); err != nil {
		return ModelContextWindows{}, fmt.Errorf("parse model context windows: %w", err)
	}
	if doc.FallbackTrueWindow <= 0 {
		doc.FallbackTrueWindow = DefaultFallbackTrueWindow
	}
	if doc.LocalFallbackTrueWindow <= 0 {
		doc.LocalFallbackTrueWindow = DefaultLocalFallbackTrueWindow
	}
	if err := ValidateModelContextWindows(doc.Windows); err != nil {
		return ModelContextWindows{}, err
	}
	return doc, nil
}

// ValidateModelContextWindows validates context-window rules for a single catalog layer.
func ValidateModelContextWindows(rules []ModelContextWindowRule) error {
	specs := make([]ModelIDRuleSpec, len(rules))
	for i, rule := range rules {
		specs[i] = ModelIDRuleSpec{
			Models:      rule.Models,
			Prefixes:    rule.Prefixes,
			LegacyMatch: rule.LegacyMatch,
		}
	}
	if err := ValidateModelRuleSet("model context windows", specs); err != nil {
		return err
	}
	for i, rule := range rules {
		if _, err := tokenest.NewCounter(rule.TextEncoding); err != nil {
			return fmt.Errorf("model context windows[%d]: %w", i, err)
		}
		if rule.ContextWindow <= 0 {
			return fmt.Errorf("model context windows[%d]: context_window must be positive", i)
		}
	}
	return nil
}

// Lookup returns the resolved rule's context_window for modelID (exact ID,
// else longest declared prefix).
func (w ModelContextWindows) Lookup(modelID string) (int, bool) {
	rule, ok := w.matchRule(modelID)
	if !ok {
		return 0, false
	}
	return rule.ContextWindow, true
}

// TextEncoding returns a declared ordinary-text encoding, or an empty estimate fallback.
func (w ModelContextWindows) TextEncoding(modelID string) string {
	rule, ok := w.matchRule(modelID)
	if !ok {
		return ""
	}
	return rule.TextEncoding
}

func (w ModelContextWindows) matchRule(modelID string, namespaces ...ModelIDNamespace) (ModelContextWindowRule, bool) {
	return MatchModelRule(modelID, w.Windows, func(r ModelContextWindowRule) ([]string, []string, bool) {
		return r.Models, r.Prefixes, true
	}, namespaces...)
}
