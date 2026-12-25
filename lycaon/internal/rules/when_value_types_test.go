package rules

import (
	"maps"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/vocabulary"
)

// malformedWhenValues are values of every YAML type other than the declared
// one, including the strings a coercion would read either way.
var malformedWhenValues = []any{
	"true", "false", "False", "0", "1", "no", "yes", "", 0, 1, 1.5, nil,
	[]any{true}, map[string]any{"value": true},
}

func withWhenValue(cfg *RulesConfig, ruleIdx int, key string, val any) *RulesConfig {
	out := &RulesConfig{Rules: append([]RuleEntry(nil), cfg.Rules...)}
	when := maps.Clone(out.Rules[ruleIdx].When)
	when[key] = val
	out.Rules[ruleIdx].When = when
	return out
}

func reparse(t *testing.T, cfg *RulesConfig) (*RulesConfig, error) {
	t.Helper()
	data, err := yaml.Marshal(cfg)
	testutil.FailErr(t, "marshal rules", err)
	return DecodeRulesConfig(data)
}

// For every shipped rule and every when key, the shipped value has the declared
// type, any other type is refused when the file loads and when the rule
// validates, and a false value never asserts the condition.
func TestShippedWhenValuesAreTypedAndMalformedValuesAreRefused(t *testing.T) {
	packs, err := LoadBundledRules()
	testutil.FailErr(t, "load bundled rules", err)
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	testutil.FailErr(t, "build conditions registry", err)
	testutil.FailErr(t, "register rule conditions", RegisterRuleConditions(reg))

	for name, cfg := range packs {
		for i, rule := range cfg.Rules {
			for key, val := range rule.When {
				where := name + " " + rule.ID + " " + key
				if key == "posture_is" {
					if _, ok := val.(string); !ok {
						t.Errorf("%s: shipped value %#v is not a posture name", where, val)
					}
				} else if _, ok := val.(bool); !ok {
					t.Errorf("%s: shipped value %#v is not a boolean", where, val)
				}
				for _, bad := range malformedWhenValues {
					if s, ok := bad.(string); ok && key == "posture_is" && s != "" {
						continue
					}
					mutated := withWhenValue(cfg, i, key, bad)
					if _, err := reparse(t, mutated); err == nil {
						t.Errorf("%s: value %#v loaded", where, bad)
					}
					if err := ValidateWhen(reg, mutated.Rules[i].When); err == nil {
						t.Errorf("%s: value %#v validated", where, bad)
					}
				}
				if key == "posture_is" {
					continue
				}
				for _, want := range []bool{true, false} {
					loaded, err := reparse(t, withWhenValue(cfg, i, key, want))
					if err != nil {
						t.Errorf("%s: boolean %v refused: %v", where, want, err)
						continue
					}
					leaves, err := CanonicalWhenLeaves(loaded.Rules[i].When)
					testutil.FailErr(t, where, err)
					asserted := false
					for _, leaf := range leaves {
						if leaf.Name == key && !leaf.Negated {
							asserted = true
						}
					}
					if asserted != want {
						t.Errorf("%s: value %v asserts the condition = %v", where, want, asserted)
					}
				}
			}
		}
	}
}

// Every host-only condition in the vocabulary catalog is refused as a when key,
// whatever its value.
func TestHostOnlyConditionsAreRefusedAsWhenKeys(t *testing.T) {
	for _, entry := range vocabulary.ExportCatalog() {
		key := entry.ID
		if entry.Parameterized {
			key = strings.TrimSuffix(key, "*") + "x"
		}
		if !vocabulary.IsHostOnlyCondition(key) {
			continue
		}
		for _, val := range []any{true, false} {
			if _, err := CanonicalWhenLeaves(map[string]any{key: val}); err == nil {
				t.Errorf("host-only key %q with %v produced leaves", key, val)
			}
		}
	}
}
