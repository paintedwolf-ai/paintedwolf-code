package linuxsandbox

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/pathrule"
)

// supervisesReads reports whether opens that only read go to the supervisor.
// A mount hides what exists at launch; a path rule also holds for a file that
// appears later and for a name at any depth.
func (fs Filesystem) supervisesReads() bool { return len(fs.PathRules) > 0 }

// unspelledFolder stands for folders too deep for the kernel to spell.
const unspelledFolder = "..."

func compilePathRules(rules []pathrule.Rule) []pathrule.Compiled {
	var out []pathrule.Compiled
	for _, rule := range rules {
		compiled, err := rule.Compile()
		if err != nil {
			// Validate refuses such a plan; here it holds everything.
			compiled, _ = pathrule.Rule{Below: "/", Pattern: "**"}.Compile()
		}
		out = append(out, compiled)
	}
	return out
}

// ruleHolds reports whether a path rule keeps path closed for access. Below a
// folder whose path the kernel cannot spell, a rule that could still match
// does.
func (f creationFloors) ruleHolds(path string, access pathrule.Access) bool {
	path = strings.TrimSuffix(path, " (deleted)")
	if !filepath.IsAbs(path) {
		return false
	}
	spelled, _, cut := strings.Cut(path+"/", "/"+unspelledFolder+"/")
	return slices.ContainsFunc(f.rules, func(rule pathrule.Compiled) bool {
		if cut {
			return rule.At(spelled).Open() && !rule.OpenedBelow(spelled, access)
		}
		return rule.Holds(path, access)
	})
}

// moveChangesRules reports whether a folder moved from one place to the other
// could take a name into or out of a path rule.
func (f creationFloors) moveChangesRules(from, to string) bool {
	return slices.ContainsFunc(f.rules, func(rule pathrule.Compiled) bool {
		before, after := rule.At(from), rule.At(to)
		return before != after && (before.Open() || after.Open())
	})
}
