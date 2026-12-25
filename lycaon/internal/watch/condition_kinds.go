package watch

import (
	"encoding/json"
	"strings"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/watchkind"
)

// isTerminalCondition reports whether a match of cond ends its watch: its kind
// is declared one-shot, or one-shot with an argument cond sets.
func isTerminalCondition(cond awaitstore.Condition) bool {
	k, ok := watchkind.Lookup(cond.Kind)
	if !ok {
		return false
	}
	return k.OneShot || (k.OneShotWith != "" && conditionSetsArgument(cond, k.OneShotWith))
}

// conditionSetsArgument reports whether cond carries a non-empty value for the
// named condition argument, read through the condition's wire field names.
func conditionSetsArgument(cond awaitstore.Condition, argument string) bool {
	raw, err := json.Marshal(cond)
	if err != nil {
		return false
	}
	var fields map[string]any
	if json.Unmarshal(raw, &fields) != nil {
		return false
	}
	switch v := fields[argument].(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(v) != ""
	default:
		return true
	}
}

// anyCondition reports whether some condition's kind has the property has selects.
func anyCondition(conds []awaitstore.Condition, has func(watchkind.Kind) bool) bool {
	for _, c := range conds {
		if watchkind.Is(c.Kind, has) {
			return true
		}
	}
	return false
}

// allConditions reports whether every condition's kind has the property has
// selects; it is false for no conditions.
func allConditions(conds []awaitstore.Condition, has func(watchkind.Kind) bool) bool {
	if len(conds) == 0 {
		return false
	}
	for _, c := range conds {
		if !watchkind.Is(c.Kind, has) {
			return false
		}
	}
	return true
}
