// Package taughtexamples loads the declared command and statement examples
// taught by shipped prompts, skills, and refusals.
package taughtexamples

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
)

// Promise names what a declared example is good for. Every promise kind has
// one real-engine check; an unknown kind fails load.
type Promise string

const (
	// PromiseCanBeCited promises that running the example produces output that
	// can be cited by path, line, and excerpt in an accepted delivery.
	PromiseCanBeCited Promise = "can_be_cited"
)

// Valid reports whether p is a declared promise kind.
func (p Promise) Valid() bool {
	switch p {
	case PromiseCanBeCited:
		return true
	default:
		return false
	}
}

// Citation identifies the path, line, and excerpt that a can_be_cited example
// is expected to ground in a delivery.
type Citation struct {
	Path    string `yaml:"path"`
	Line    int    `yaml:"line"`
	Excerpt string `yaml:"excerpt"`
}

// Example is one declared command or statement taught by prompts.
type Example struct {
	ID      string            `yaml:"id"`
	Command string            `yaml:"command"`
	Promise Promise           `yaml:"promise"`
	Places  map[string]string `yaml:"places"`
	Cite    *Citation         `yaml:"cite,omitempty"`
}

// Render substitutes each declared named place in e.Command.
func (e Example) Render() string {
	out := e.Command
	keys := make([]string, 0, len(e.Places))
	for k := range e.Places {
		keys = append(keys, k)
	}
	// Substitute longer placeholders first so a shorter key never matches inside a longer one.
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) > len(keys[j])
		}
		return keys[i] < keys[j]
	})
	for _, k := range keys {
		out = strings.ReplaceAll(out, k, e.Places[k])
	}
	return out
}

// Catalog holds the validated declared examples in declaration order and by id.
type Catalog struct {
	Examples []Example
	ByID     map[string]Example
}

type rawCatalog struct {
	Examples []Example `yaml:"examples"`
}

var loadBundled = sync.OnceValues(func() (Catalog, error) {
	raw, err := config.ReadBundled(config.TaughtExamples)
	if err != nil {
		return Catalog{}, fmt.Errorf("read %s: %w", config.TaughtExamples, err)
	}
	return Parse(raw)
})

// Load returns the bundled taught-examples catalog.
func Load() (Catalog, error) {
	return loadBundled()
}

// Parse decodes and validates a taught-examples YAML document.
func Parse(raw []byte) (Catalog, error) {
	var doc rawCatalog
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return Catalog{}, fmt.Errorf("decode taught examples: %w", err)
	}
	byID := make(map[string]Example, len(doc.Examples))
	for i, ex := range doc.Examples {
		ex.ID = strings.TrimSpace(ex.ID)
		if ex.ID == "" {
			return Catalog{}, fmt.Errorf("taught example #%d: empty id", i)
		}
		if _, dup := byID[ex.ID]; dup {
			return Catalog{}, fmt.Errorf("taught example %q: duplicate id", ex.ID)
		}
		if strings.TrimSpace(ex.Command) == "" {
			return Catalog{}, fmt.Errorf("taught example %q: empty command", ex.ID)
		}
		if !ex.Promise.Valid() {
			return Catalog{}, fmt.Errorf("taught example %q: unknown promise %q", ex.ID, ex.Promise)
		}
		if ex.Promise == PromiseCanBeCited {
			if ex.Cite == nil || strings.TrimSpace(ex.Cite.Path) == "" || ex.Cite.Line <= 0 || strings.TrimSpace(ex.Cite.Excerpt) == "" {
				return Catalog{}, fmt.Errorf("taught example %q: can_be_cited requires cite path, line, and excerpt", ex.ID)
			}
		}
		byID[ex.ID] = ex
		doc.Examples[i] = ex
	}
	return Catalog{Examples: doc.Examples, ByID: byID}, nil
}
