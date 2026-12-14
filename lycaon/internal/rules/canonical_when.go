package rules

import (
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/vocabulary"
)

// WhenLeaf is one condition a rule's when map names, carrying the polarity the
// map's value declares.
type WhenLeaf struct {
	Name    string
	Negated bool
}

// String renders the leaf as boolean-expression source.
func (l WhenLeaf) String() string {
	if l.Negated {
		return "not " + l.Name
	}
	return l.Name
}

// CanonicalWhenLeaves resolves a when map to its ordered condition leaves, the form
// evaluation uses: a leaf name carries a parameterized value verbatim
// (var_equals:plan.status,draft), which rendered text cannot round-trip.
func CanonicalWhenLeaves(when map[string]any) ([]WhenLeaf, error) {
	if len(when) == 0 {
		return nil, fmt.Errorf("empty when map")
	}
	leaves := make([]WhenLeaf, 0, len(when))
	for key, raw := range when {
		if key == "posture_is" {
			val, ok := raw.(string)
			if !ok || strings.TrimSpace(val) == "" {
				return nil, fmt.Errorf("posture_is takes a posture name, got %s", describeWhenValue(raw))
			}
			leaves = append(leaves, WhenLeaf{Name: "posture_is_" + strings.TrimSpace(val)})
			continue
		}
		if vocabulary.IsHostOnlyCondition(key) {
			return nil, fmt.Errorf("host-only when key %q", key)
		}
		// Every condition key takes a YAML boolean. A string such as "false" or
		// "no", a number or null would otherwise need a coercion rule, and any
		// coercion can read a mistyped value as the opposite polarity.
		want, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("when key %q takes a boolean, got %s", key, describeWhenValue(raw))
		}
		switch key {
		case "posture_unresolved", "tool_is_state", "tool_is_delegation", "tool_is_task",
			"tool_is_write", "high_risk_tool", "stub_valid", "stub_invalid",
			"agent_is_plan_writer", "disallowed_agent":
			// Presence-only keys: false declares nothing rather than the
			// negation, so it contributes no leaf.
			if want {
				leaves = append(leaves, WhenLeaf{Name: key})
			}
		default:
			leaves = append(leaves, WhenLeaf{Name: key, Negated: !want})
		}
	}
	sort.Slice(leaves, func(i, j int) bool { return leaves[i].String() < leaves[j].String() })
	return leaves, nil
}

func describeWhenValue(raw any) string {
	if raw == nil {
		return "null"
	}
	return fmt.Sprintf("%T %v", raw, raw)
}
