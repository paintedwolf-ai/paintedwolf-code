package toolschema

import (
	"fmt"
	"slices"
)

// ConditionKind is one condition kind's entry in a schema's
// x-paintedwolf-condition-kinds map.
type ConditionKind struct {
	Arguments           []string `yaml:"arguments,omitempty"`
	Standing            bool     `yaml:"standing,omitempty"`
	SourceBacked        bool     `yaml:"source_backed,omitempty"`
	Scheduled           bool     `yaml:"scheduled,omitempty"`
	OneShot             bool     `yaml:"one_shot,omitempty"`
	OneShotWith         string   `yaml:"one_shot_with,omitempty"`
	CoordinatorSnapshot bool     `yaml:"coordinator_snapshot,omitempty"`
	WorkerDecision      bool     `yaml:"worker_decision,omitempty"`
}

// conditionKindArgument names the condition field that selects a kind.
const conditionKindArgument = "kind"

// sourceRootArgument is the argument naming the project root a source-backed
// kind reads.
const sourceRootArgument = "root"

// ConditionKindEnum returns the kinds a schema's conditions items enumerate.
func ConditionKindEnum(schema map[string]any) []string {
	out, _ := conditionKindEnumChecked(schema)
	return out
}

func conditionKindEnumChecked(schema map[string]any) ([]string, error) {
	props, _ := conditionItem(schema)["properties"].(map[string]any)
	kind, _ := props[conditionKindArgument].(map[string]any)
	values, _ := kind["enum"].([]any)
	out := make([]string, 0, len(values))
	for _, value := range values {
		s, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("conditions kind enum contains non-string value %v (%T)", value, value)
		}
		out = append(out, s)
	}
	return out, nil
}

// ConditionArguments returns the fields a schema's conditions items declare.
func ConditionArguments(schema map[string]any) map[string]bool {
	props, _ := conditionItem(schema)["properties"].(map[string]any)
	out := make(map[string]bool, len(props))
	for name := range props {
		out[name] = true
	}
	return out
}

func conditionItem(schema map[string]any) map[string]any {
	props, _ := schema["properties"].(map[string]any)
	conditions, _ := props["conditions"].(map[string]any)
	items, _ := conditions["items"].(map[string]any)
	return items
}

// validateConditionKinds refuses a declaration that names a kind the schema
// does not enumerate, an argument the condition items do not declare, or an
// incoherent property combination.
func validateConditionKinds(entry Entry) error {
	enum, err := conditionKindEnumChecked(entry.Schema)
	if err != nil {
		return err
	}
	if len(entry.ConditionKinds) == 0 {
		return nil
	}
	arguments := ConditionArguments(entry.Schema)
	for kind, decl := range entry.ConditionKinds {
		if !slices.Contains(enum, kind) {
			return fmt.Errorf("condition kind %q is declared but not in the schema's conditions enum", kind)
		}
		for _, arg := range decl.Arguments {
			if arg == conditionKindArgument || !arguments[arg] {
				return fmt.Errorf("condition kind %q declares argument %q, which the conditions items do not declare", kind, arg)
			}
		}
		if decl.OneShot && decl.OneShotWith != "" {
			return fmt.Errorf("condition kind %q declares both one_shot and one_shot_with", kind)
		}
		if decl.OneShotWith != "" && !slices.Contains(decl.Arguments, decl.OneShotWith) {
			return fmt.Errorf("condition kind %q: one_shot_with %q is not one of its arguments", kind, decl.OneShotWith)
		}
		if decl.SourceBacked && !slices.Contains(decl.Arguments, sourceRootArgument) {
			return fmt.Errorf("condition kind %q is source_backed but does not accept %s", kind, sourceRootArgument)
		}
		if decl.Scheduled && !decl.Standing {
			return fmt.Errorf("condition kind %q is scheduled but not standing", kind)
		}
		if decl.WorkerDecision && !decl.CoordinatorSnapshot {
			return fmt.Errorf("condition kind %q is worker_decision but not coordinator_snapshot", kind)
		}
	}
	return nil
}
