package filekind

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
	"github.com/odvcencio/gotreesitter/grammars"
)

// callableNames is how the names of a grammar's callables compare.
type callableNames string

const (
	callableNamesNone       callableNames = "none"
	callableNamesExact      callableNames = "exact"
	callableNamesIgnoreCase callableNames = "ignore_case"
)

type grammarSupport struct {
	Name                 string        `yaml:"name"`
	StructuralNavigation bool          `yaml:"structural_navigation"`
	Callables            callableNames `yaml:"callables"`
	Family               string        `yaml:"family"`
	DialectOf            string        `yaml:"dialect_of"`
	EmbeddedScripts      bool          `yaml:"embedded_scripts"`
}

var supportCatalog = sync.OnceValue(func() map[string]grammarSupport {
	entries, err := loadGrammarSupport(config.ReadEmbedded)
	if err != nil {
		panic(err)
	}
	return entries
})

// loadGrammarSupport reads the grammar support catalog by grammar name. It
// refuses an entry that is unregistered, repeated, incomplete or contradictory.
func loadGrammarSupport(read func(config.Rel) ([]byte, error)) (map[string]grammarSupport, error) {
	raw, err := read(config.GrammarSupport)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Grammars []grammarSupport `yaml:"grammars"`
	}
	if err := config.DecodeYAML(raw, &doc); err != nil {
		return nil, fmt.Errorf("grammar support: %w", err)
	}
	entries := make(map[string]grammarSupport, len(doc.Grammars))
	for _, entry := range doc.Grammars {
		registered := grammars.DetectLanguageByName(entry.Name)
		if registered == nil || registered.Name != entry.Name {
			return nil, fmt.Errorf("grammar support: %q is not a registered grammar", entry.Name)
		}
		if _, repeated := entries[entry.Name]; repeated {
			return nil, fmt.Errorf("grammar support: %q is repeated", entry.Name)
		}
		if err := entry.validate(); err != nil {
			return nil, fmt.Errorf("grammar support: %q %w", entry.Name, err)
		}
		entries[entry.Name] = entry
	}
	for _, entry := range entries {
		if entry.DialectOf != "" && !entries[entry.DialectOf].StructuralNavigation {
			return nil, fmt.Errorf("grammar support: %q is a dialect of %q, which has no structural navigation", entry.Name, entry.DialectOf)
		}
	}
	return entries, nil
}

func (g grammarSupport) validate() error {
	if !g.StructuralNavigation && !g.EmbeddedScripts && g.DialectOf == "" {
		return errors.New("declares no support")
	}
	if !g.StructuralNavigation {
		if g.Callables != "" || g.Family != "" {
			return errors.New("declares callables or a family without structural navigation")
		}
		return nil
	}
	if g.DialectOf != "" {
		return errors.New("declares both structural navigation and a dialect")
	}
	switch g.Callables {
	case callableNamesNone, callableNamesExact, callableNamesIgnoreCase:
		return nil
	default:
		return fmt.Errorf("declares callables %q", g.Callables)
	}
}

func supportFor(name string) grammarSupport { return supportCatalog()[name] }

// SupportedLanguages returns the grammars editor navigation offers, sorted.
func SupportedLanguages() []string {
	var out []string
	for _, entry := range supportCatalog() {
		if entry.StructuralNavigation {
			out = append(out, entry.Name)
		}
	}
	slices.Sort(out)
	return out
}

// EmbedsScripts reports whether documents in language carry inline scripts
// that only a regex definition pass reads.
func EmbedsScripts(language string) bool {
	return supportFor(language).EmbeddedScripts
}

// LanguageForPath resolves a path to a supported grammar name, or "" when the
// file maps to no supported language.
func LanguageForPath(path string) string {
	entry := GrammarForPath(path)
	if entry == nil {
		return ""
	}
	name := strings.ToLower(entry.Name)
	if supportFor(name).StructuralNavigation {
		return name
	}
	return ""
}
