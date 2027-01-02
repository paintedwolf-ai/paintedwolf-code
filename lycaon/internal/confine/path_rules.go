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
	case r.Project:
		return FloorProjectRule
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
			verdict := FloorVerdict{Layer: rule.layer(access), PathRule: rule.Named}
			if rule.Project {
				verdict.ProjectRule = &r.pathRules[i].Rule
			}
			return verdict, true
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

// closePathRules adds the path rules to a macOS profile, after every allow. An
// allow for one exact operation outranks a deny for all writes, so the deny
// names those operations too.
func (r *FilesystemRules) closePathRules() {
	for _, rule := range r.pathRules {
		expression := rule.compiled.Expression()
		reads := []fsMatch{{regex: expression, except: rule.compiled.Approved(pathrule.Read), exceptEntries: rule.compiled.ApprovedEntries(pathrule.Read), layer: rule.layer(AccessRead)}}
		writes := []fsMatch{{regex: expression, except: rule.compiled.Approved(pathrule.Write), exceptEntries: rule.compiled.ApprovedEntries(pathrule.Write), exceptRegex: rule.compiled.OpenExpression(), layer: rule.layer(AccessWrite)}}
		read := opRead
		if rule.ShowsAttributes {
			read = opReadData
		}
		r.add(fsRule{op: read, matches: reads})
		r.add(fsRule{op: opStart, matches: reads})
		for _, op := range []fsOperation{opWrite, opWriteData, opUnlink} {
			r.add(fsRule{op: op, matches: writes})
		}
		r.add(fsRule{op: opUnlink, matches: literalMatches(rule.compiled.Folders(), rule.layer(AccessWrite))})
	}
}
