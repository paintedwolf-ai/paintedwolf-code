package toolschema

import (
	"bytes"
	"fmt"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
)

// ConditionKind is one declared condition of waits and watches.
type ConditionKind struct {
	Name                string   `yaml:"name"`
	Watch               bool     `yaml:"watch,omitempty"`
	Wait                bool     `yaml:"wait,omitempty"`
	Arguments           []string `yaml:"arguments,omitempty"`
	Standing            bool     `yaml:"standing,omitempty"`
	SourceBacked        bool     `yaml:"source_backed,omitempty"`
	Scheduled           bool     `yaml:"scheduled,omitempty"`
	OneShot             bool     `yaml:"one_shot,omitempty"`
	OneShotWith         string   `yaml:"one_shot_with,omitempty"`
	CoordinatorSnapshot bool     `yaml:"coordinator_snapshot,omitempty"`
	WorkerDecision      bool     `yaml:"worker_decision,omitempty"`
}

// sourceRootArgument is the argument naming the project root a source-backed
// kind reads.
const sourceRootArgument = "root"

// LoadConditionKinds returns the bundled condition kinds in declared order.
func LoadConditionKinds() ([]ConditionKind, error) {
	data, err := config.Read(config.ConditionKinds)
	if err != nil {
		return nil, err
	}
	return ParseConditionKinds(data)
}

// ParseConditionKinds decodes condition kinds and refuses a duplicate or an
// incoherent one.
func ParseConditionKinds(data []byte) ([]ConditionKind, error) {
	var doc struct {
		Kinds []ConditionKind `yaml:"kinds"`
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&doc); err != nil {
		return nil, fmt.Errorf("condition kinds: %w", err)
	}
	seen := map[string]bool{}
	for _, kind := range doc.Kinds {
		if strings.TrimSpace(kind.Name) == "" || seen[kind.Name] {
			return nil, fmt.Errorf("condition kind %q is unnamed or declared twice", kind.Name)
		}
		seen[kind.Name] = true
		if err := kind.validate(); err != nil {
			return nil, err
		}
	}
	return doc.Kinds, nil
}

func (k ConditionKind) validate() error {
	switch {
	case !k.Watch && !k.Wait:
		return fmt.Errorf("condition kind %q belongs to neither a watch nor a wait", k.Name)
	case k.OneShot && k.OneShotWith != "":
		return fmt.Errorf("condition kind %q declares both one_shot and one_shot_with", k.Name)
	case k.OneShotWith != "" && !slices.Contains(k.Arguments, k.OneShotWith):
		return fmt.Errorf("condition kind %q: one_shot_with %q is not one of its arguments", k.Name, k.OneShotWith)
	case k.SourceBacked && !slices.Contains(k.Arguments, sourceRootArgument):
		return fmt.Errorf("condition kind %q is source_backed but does not accept %s", k.Name, sourceRootArgument)
	case k.Scheduled && !k.Standing:
		return fmt.Errorf("condition kind %q is scheduled but not standing", k.Name)
	case k.WorkerDecision && !k.CoordinatorSnapshot:
		return fmt.Errorf("condition kind %q is worker_decision but not coordinator_snapshot", k.Name)
	}
	return nil
}
