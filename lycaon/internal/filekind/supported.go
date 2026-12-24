package filekind

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
	"github.com/odvcencio/gotreesitter/grammars"
)

// EmbeddedElementSpec declares one sub-language element hosted by a document
// grammar, such as <script> or <style> in HTML.
type EmbeddedElementSpec struct {
	ElementKind string `yaml:"element"`            // CST node kind in the host grammar
	DefaultLang string `yaml:"default_language"`   // grammar used when no attribute selects one
	LangAttr    string `yaml:"language_attribute"` // start-tag attribute that selects a dialect
}

type grammarSupport struct {
	Name                 string                `yaml:"name"`
	StructuralNavigation bool                  `yaml:"structural_navigation"`
	Comments             []string              `yaml:"comments"`
	EmbeddedScripts      bool                  `yaml:"embedded_scripts"`
	EmbeddedElements     []EmbeddedElementSpec `yaml:"embedded_elements"`
}

var supportCatalog = sync.OnceValue(func() []grammarSupport {
	entries, err := loadGrammarSupport(config.ReadEmbedded)
	if err != nil {
		panic(err)
	}
	return entries
})

// loadGrammarSupport reads the grammar support catalog, refusing a name the
// grammar registry does not hold, a repeated name, an entry that declares no
// support, and one without the facts its support needs.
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
		if !registeredGrammar(entry.Name) {
			return nil, fmt.Errorf("grammar support: %q is not a registered grammar", entry.Name)
		}
		if slices.ContainsFunc(doc.Grammars[:i], func(prior grammarSupport) bool { return prior.Name == entry.Name }) {
			return nil, fmt.Errorf("grammar support: %q is repeated", entry.Name)
		}
		if !entry.StructuralNavigation && !entry.EmbeddedScripts {
			return nil, fmt.Errorf("grammar support: %q declares no support", entry.Name)
		}
		if entry.StructuralNavigation && len(entry.Comments) == 0 {
			return nil, fmt.Errorf("grammar support: %q needs comments", entry.Name)
		}
		for j, spec := range entry.EmbeddedElements {
			if spec.ElementKind == "" || !registeredGrammar(spec.DefaultLang) {
				return nil, fmt.Errorf("grammar support: %q embedded element %q needs a kind and a registered grammar", entry.Name, spec.ElementKind)
			}
			if slices.ContainsFunc(entry.EmbeddedElements[:j], func(prior EmbeddedElementSpec) bool { return prior.ElementKind == spec.ElementKind }) {
				return nil, fmt.Errorf("grammar support: %q repeats embedded element %q", entry.Name, spec.ElementKind)
			}
		}
	}
	return doc.Grammars, nil
}

var supportByName = sync.OnceValue(func() map[string]grammarSupport {
	byName := make(map[string]grammarSupport)
	for _, entry := range supportCatalog() {
		byName[entry.Name] = entry
	}
	return byName
})

func supportFor(name string) grammarSupport {
	return supportByName()[name]
}

// supportedDialects maps recognized grammar dialects to their parent supported language.
var supportedDialects = map[string]string{
	"tsx": "typescript",
	"jsx": "javascript",
}

// parentGrammar normalizes lang and maps a dialect to its supported grammar.
func parentGrammar(lang string) string {
	norm := strings.ToLower(strings.TrimSpace(lang))
	if parent, ok := supportedDialects[norm]; ok {
		return parent
	}
	return norm
}

func registeredGrammar(name string) bool {
	entry := grammars.DetectLanguageByName(name)
	return entry != nil && entry.Name == name
}

// CommentKinds returns the node kinds of lang that hold only comments.
func CommentKinds(lang string) []string {
	return supportFor(parentGrammar(lang)).Comments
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

// EmbeddedElement returns the sub-language contract for elementKind inside
// host grammar lang.
func EmbeddedElement(lang, elementKind string) (EmbeddedElementSpec, bool) {
	for _, spec := range supportFor(parentGrammar(lang)).EmbeddedElements {
		if spec.ElementKind == elementKind {
			return spec, true
		}
	}
	return EmbeddedElementSpec{}, false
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
