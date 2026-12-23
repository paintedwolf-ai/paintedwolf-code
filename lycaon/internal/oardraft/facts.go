package oardraft

import (
	"fmt"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/oarcore"
)

type factNames struct {
	host     string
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
	names := factNames{host: declaration.Host + ".", portable: map[string]bool{}, declared: map[string]bool{}}
	for name := range oarcore.CoreFacts() {
		names.portable[name] = true
	}
	for name := range oarcore.CoreFunctions() {
		names.portable[name] = true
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
	if !n.portable[name] && n.declared[n.host+name] {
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

// upgradeFacts gives each fact a rule reads the name it has now.
func upgradeFacts(doc *yaml.Node) error {
	names, err := published()
	if err != nil {
		return err
	}
	keep := func(field, name string) (string, error) {
		now := names.current(name)
		if names.removed(now) {
			return "", &Unconvertible{Field: field, RemovedFact: name, Reason: fmt.Sprintf("reads %s, which the host no longer publishes", name)}
		}
		return now, nil
	}
	if when := value(doc, "when"); when != nil && when.Kind == yaml.ScalarNode {
		var refused error
		renamed, err := oarcore.RenameConditionReferences(when.Value, func(name string) string {
			now, err := keep("when", name)
			if err != nil {
				refused = err
			}
			return now
		})
		if refused != nil {
			return refused
		}
		// A condition that does not lex is reported by the rule loader.
		if err == nil {
			when.Value = renamed
		}
	}
	if facts := value(doc, "requires_facts"); facts != nil {
		for _, fact := range facts.Content {
			if fact.Value, err = keep("requires.facts", fact.Value); err != nil {
				return err
			}
		}
	}
	if scope := value(doc, "x-paintedwolf-counter-scope"); scope != nil {
		scope.Value = names.current(scope.Value)
	}
	for field := range copyFields {
		renameCopy(value(doc, field), names)
	}
	renameCopy(value(doc, "message"), names)
	return nil
}

func renameCopy(text *yaml.Node, names factNames) {
	if text != nil && text.Kind == yaml.ScalarNode {
		text.Value = oarcore.RenameCopyReferences(text.Value, names.current)
	}
}
