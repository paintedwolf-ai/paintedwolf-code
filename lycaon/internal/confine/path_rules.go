package confine

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/pathrule"
)

// heldPathRule is one path rule of the person, ready to decide places.
type heldPathRule struct {
	pathrule.Rule
	compiled pathrule.Compiled
}

func holdPathRules(rules []pathrule.Rule) ([]heldPathRule, error) {
	out := make([]heldPathRule, 0, len(rules))
	for _, rule := range rules {
		compiled, err := rule.Compile()
		if err != nil {
			return nil, fmt.Errorf("confine: path rule %q: %w", rule.Named, err)
		}
		out = append(out, heldPathRule{Rule: rule, compiled: compiled})
	}
	return out, nil
}

func (r heldPathRule) layer(access FilesystemAccess) FloorLayer {
	switch {
	case !r.Asks:
		return FloorPathRule
	case access == AccessWrite:
		return FloorPathRuleWrite
	default:
		return FloorPathRuleRead
	}
}

// heldBy is the refusal of the path rule that keeps path closed. One that
// denies decides before one that asks.
func (r FilesystemRules) heldBy(access FilesystemAccess, path string) (FloorVerdict, bool) {
	kind := pathrule.Read
	if access == AccessWrite {
		kind = pathrule.Write
	}
	var asked *heldPathRule
	for i, rule := range r.pathRules {
		if !rule.compiled.Holds(path, kind) {
			continue
		}
		if !rule.Asks {
			return FloorVerdict{Layer: rule.layer(access), PathRule: rule.Named}, true
		}
		if asked == nil {
			asked = &r.pathRules[i]
		}
	}
	if asked == nil {
		return FloorVerdict{}, false
	}
	return FloorVerdict{Layer: asked.layer(access), PathRule: asked.Named}, true
}
