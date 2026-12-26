package oardraft

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/oarcore"
)

type factNames struct {
	host     string
	core     map[string]bool
	portable map[string]bool
	declared map[string]bool
}

// published reads the fact names a rule may use now from the host's engine
// declaration.
var published = sync.OnceValues(func() (factNames, error) {
	raw, err := config.ReadEmbedded(config.OARProfile)
	if err != nil {
		return factNames{}, err
	}
	var declaration struct {
		Host      string   `yaml:"host"`
		Profiles  []string `yaml:"profiles"`
		HostFacts []struct {
			Name string `yaml:"name"`
		} `yaml:"host_facts"`
	}
	if err := yaml.Unmarshal(raw, &declaration); err != nil {
		return factNames{}, err
	}
	names := factNames{host: declaration.Host + ".", core: map[string]bool{}, portable: map[string]bool{}, declared: map[string]bool{}}
	for name := range oarcore.CoreFacts() {
		names.core[name], names.portable[name] = true, true
	}
	for name := range oarcore.CoreFunctions() {
		names.core[name], names.portable[name] = true, true
	}
	standard := oarcore.StandardProfiles()
	for _, profile := range declaration.Profiles {
		for name := range standard[profile].Facts {
			names.portable[name] = true
		}
		for name := range standard[profile].Functions {
			names.portable[name] = true
		}
	}
	for _, fact := range declaration.HostFacts {
		names.declared[fact.Name] = true
	}
	return names, nil
})

// current is the name a candidate's fact has now. The candidate named many
// facts without a host prefix that OAR 1.0 publishes as host facts.
func (n factNames) current(name string) string {
	if !oarcore.IsReservedName(name) && !n.portable[name] && n.declared[n.host+name] {
		return n.host + name
	}
	return name
}

func (n factNames) removed(name string) bool {
	if n.portable[name] || n.declared[name] || oarcore.IsReservedName(name) {
		return false
	}
	return strings.HasPrefix(name, n.host) || !strings.Contains(name, ".")
}

// upgradeFacts gives each fact a rule reads the name it has now, and lists the
// ones OAR 1.0 requires a rule to list. The candidate let a rule read them
// unlisted.
func upgradeFacts(doc *yaml.Node) error {
	names, err := published()
	if err != nil {
		return err
	}
	read := map[string]bool{}
	var refused error
	keep := func(field string) func(string) string {
		return func(name string) string {
			now := names.current(name)
			if names.removed(now) && refused == nil {
				refused = &Unconvertible{Field: field, RemovedFact: name, Reason: fmt.Sprintf("reads %s, which the host no longer publishes", name)}
			}
			if !names.core[now] && !oarcore.IsReservedName(now) {
				read[now] = true
			}
			return now
		}
	}
	// The rule loader reports a condition that does not lex.
	if when := value(doc, "when"); when != nil && when.Kind == yaml.ScalarNode {
		// The candidate asked this of a tool by name, and only the tool of the
		// call could answer yes. OAR 1.0 states it of the call.
		if stated, err := oarcore.ReplaceConditionCalls(when.Value, "path_outside_scope", "(path_outside_scope && tool == (", "))"); err == nil {
			when.Value = stated
		}
		if renamed, err := oarcore.RenameConditionReferences(when.Value, keep("when")); err == nil {
			when.Value = renamed
		}
	}
	for _, field := range slices.Sorted(maps.Keys(copyFields)) {
		renameCopy(value(doc, field), keep(field))
	}
	renameCopy(value(doc, "message"), keep("message"))
	listed := value(doc, "requires_facts")
	if listed != nil {
		for _, fact := range listed.Content {
			fact.Value = keep("requires.facts")(fact.Value)
			delete(read, fact.Value)
		}
	}
	if refused != nil {
		return refused
	}
	if scope := value(doc, "x-paintedwolf-counter-scope"); scope != nil {
		scope.Value = names.current(scope.Value)
	}
	if len(read) == 0 {
		return nil
	}
	if listed == nil {
		listed = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Style: yaml.FlowStyle}
		insertAfter(doc, "selector", "requires_facts", listed)
	}
	for _, name := range slices.Sorted(maps.Keys(read)) {
		listed.Content = append(listed.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name})
	}
	return nil
}

func renameCopy(text *yaml.Node, rename func(string) string) {
	if text != nil && text.Kind == yaml.ScalarNode {
		text.Value = oarcore.RenameCopyReferences(text.Value, rename)
	}
}
