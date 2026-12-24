package filekind

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
	"github.com/odvcencio/gotreesitter/grammars"
)

type grammarSupport struct {
	Name                 string `yaml:"name"`
	StructuralNavigation bool   `yaml:"structural_navigation"`
	EmbeddedScripts      bool   `yaml:"embedded_scripts"`
}

var supportCatalog = sync.OnceValue(func() []grammarSupport {
	entries, err := loadGrammarSupport(config.ReadEmbedded)
	if err != nil {
		panic(err)
	}
	return entries
})

// loadGrammarSupport reads the grammar support catalog, refusing a name the
// grammar registry does not hold, a repeated name, and an entry that declares
// no support.
func loadGrammarSupport(read func(config.Rel) ([]byte, error)) ([]grammarSupport, error) {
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
	for i, entry := range doc.Grammars {
		registered := grammars.DetectLanguageByName(entry.Name)
		if registered == nil || registered.Name != entry.Name {
			return nil, fmt.Errorf("grammar support: %q is not a registered grammar", entry.Name)
		}
		if slices.ContainsFunc(doc.Grammars[:i], func(prior grammarSupport) bool { return prior.Name == entry.Name }) {
			return nil, fmt.Errorf("grammar support: %q is repeated", entry.Name)
		}
		if !entry.StructuralNavigation && !entry.EmbeddedScripts {
			return nil, fmt.Errorf("grammar support: %q declares no support", entry.Name)
		}
	}
	return doc.Grammars, nil
}

func supportFor(name string) grammarSupport {
	for _, entry := range supportCatalog() {
		if entry.Name == name {
			return entry
		}
	}
	return grammarSupport{}
}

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
	return supportedName(GrammarForPath(path))
}

// Language is Detect's answer as a supported grammar name, or "" when the file
// is in no supported language.
func Language(ctx context.Context, req DetectReq) string {
	return supportedName(Detect(ctx, req).Grammar)
}

// NamesOther reports whether a file's name alone states a language that is not
// supported.
func NamesOther(name string) bool {
	return GrammarForPath(name) != nil && LanguageForPath(name) == ""
}

// StatesLanguage reports whether a file's name or first line states a supported
// language. head is called only when the name says nothing.
func StatesLanguage(ctx context.Context, name string, head func() ([]byte, error)) (bool, error) {
	if GrammarForPath(name) != nil {
		return LanguageForPath(name) != "", nil
	}
	sample, err := head()
	if err != nil {
		return false, err
	}
	return Language(ctx, DetectReq{Filename: name, HeadSample: sample}) != "", nil
}

// SupportedGrammar returns the grammar of a supported language, or nil.
func SupportedGrammar(language string) *grammars.LangEntry {
	entry := grammars.DetectLanguageByName(language)
	if language == "" || supportedName(entry) != language {
		return nil
	}
	return entry
}

func supportedName(entry *grammars.LangEntry) string {
	if entry == nil {
		return ""
	}
	name := strings.ToLower(entry.Name)
	if supportFor(name).StructuralNavigation {
		return name
	}
	return ""
}
