package toolvocab

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// RetiredUse is one authored reference to a retired tool and the pack that
// wrote it; an empty Pack is bundled content.
type RetiredUse struct {
	Pack string
	Err  *toolcontract.RetiredToolError
}

// RetiredNames refuses profile grants and denies, rule selectors, and skill
// any_of_tools that name a retired tool. Each refusal is a
// *toolcontract.RetiredToolError carrying the recorded successor.
func RetiredNames(profiles []sandbox.ToolProfile, rules *oar.RuleSet, loaded []skills.Skill) error {
	return RefuseRetired(RetiredUses(Provenance{}, profiles, rules, loaded))
}

// RefuseRetired joins uses into one refusal; nil when there are none.
func RefuseRetired(uses []RetiredUse) error {
	found := make([]error, len(uses))
	for i, use := range uses {
		found[i] = use.Err
	}
	return errors.Join(found...)
}

// RetiredUses lists the authored references to retired tools, sorted.
func RetiredUses(prov Provenance, profiles []sandbox.ToolProfile, rules *oar.RuleSet, loaded []skills.Skill) []RetiredUse {
	var found []RetiredUse
	check := func(pack, site, name string) {
		if strings.Contains(name, "*") {
			return
		}
		var retired *toolcontract.RetiredToolError
		if errors.As(toolcontract.RetiredUse(site, name), &retired) {
			found = append(found, RetiredUse{Pack: pack, Err: retired})
		}
	}
	for _, p := range profiles {
		pack := prov.profilePack(p.ID)
		for name := range p.Tools {
			check(pack, fmt.Sprintf("profile %q grant", p.ID), name)
		}
		for _, name := range p.DenyTools {
			check(pack, fmt.Sprintf("profile %q deny", p.ID), name)
		}
	}
	if rules != nil {
		for _, rule := range rules.All() {
			for _, name := range rule.Tools() {
				check(prov.rulePack(rule.ID), fmt.Sprintf("rule %q selector.tool", rule.ID), name)
			}
		}
	}
	for _, skill := range loaded {
		for _, name := range skill.AnyOfTools() {
			check(prov.skillPack(skill.Name), fmt.Sprintf("skill %q any_of_tools", skill.Name), name)
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].Err.Error() < found[j].Err.Error() })
	return found
}

// currentTools replaces each retired tool by the tools recorded to do its work
// now. A name with none stays, and no reader holds it.
func currentTools(names []string) []string {
	var out []string
	for _, name := range names {
		now := []string{name}
		if _, live := toolcontract.Lookup(name); !live {
			if retirement, retired := toolcontract.Retired(name); retired && len(retirement.Successors) > 0 {
				now = retirement.Successors
			}
		}
		for _, tool := range now {
			if !slices.Contains(out, tool) {
				out = append(out, tool)
			}
		}
	}
	return out
}
