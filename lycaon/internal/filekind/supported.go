package filekind

import (
	"strings"
)

// EmbeddedElementSpec declares one embedded sub-language element hosted by a
// document grammar (such as <script> or <style> elements in HTML/Vue). Both
// reach-family eligibility and CST embedded-block dispatch derive from this
// single contract.
type EmbeddedElementSpec struct {
	ElementKind string // CST node kind in the host grammar (e.g. "script_element")
	DefaultLang string // default embedded grammar name (e.g. "javascript", "css")
	LangAttr    string // optional start_tag attribute selecting a dialect (e.g. "lang")
}

var htmlEmbeddedElements = []EmbeddedElementSpec{
	{ElementKind: "script_element", DefaultLang: "javascript", LangAttr: "lang"},
	{ElementKind: "style_element", DefaultLang: "css"},
}

type supportedLanguageSpec struct {
	name     string
	callable bool
	embedded []EmbeddedElementSpec
}

// supportedLanguageSpecs is the single owner for supported grammar identifiers
// and whether each grammar defines user-authored callables. Adding a grammar
// requires explicitly declaring its callable capability; omitted grammars fail
// closed (not callable).
var supportedLanguageSpecs = []supportedLanguageSpec{
	{name: "apex", callable: true},
	{name: "bash", callable: true},
	{name: "c", callable: true},
	{name: "c_sharp", callable: true},
	{name: "cairo", callable: true},
	{name: "circom", callable: true},
	{name: "clojure", callable: true},
	{name: "commonlisp", callable: true},
	{name: "cpp", callable: true},
	{name: "dart", callable: true},
	{name: "dockerfile", callable: false},
	{name: "elixir", callable: true},
	{name: "go", callable: true},
	{name: "groovy", callable: true},
	{name: "hack", callable: true},
	{name: "hcl", callable: false},
	{name: "html", callable: false, embedded: htmlEmbeddedElements},
	{name: "java", callable: true},
	{name: "javascript", callable: true},
	{name: "json", callable: false},
	{name: "jsonnet", callable: true},
	{name: "julia", callable: true},
	{name: "kotlin", callable: true},
	{name: "lua", callable: true},
	{name: "move", callable: true},
	{name: "ocaml", callable: true},
	{name: "perl", callable: true},
	{name: "php", callable: true},
	{name: "powershell", callable: true},
	{name: "promql", callable: false},
	{name: "proto", callable: false},
	{name: "python", callable: true},
	{name: "ql", callable: true},
	{name: "r", callable: true},
	{name: "ruby", callable: true},
	{name: "rust", callable: true},
	{name: "scala", callable: true},
	{name: "scheme", callable: true},
	{name: "solidity", callable: true},
	{name: "swift", callable: true},
	{name: "typescript", callable: true},
	{name: "vue", callable: false, embedded: htmlEmbeddedElements},
	{name: "xml", callable: false},
	{name: "yaml", callable: false},
}

var supportedLanguageByName = func() map[string]supportedLanguageSpec {
	m := make(map[string]supportedLanguageSpec, len(supportedLanguageSpecs))
	for _, spec := range supportedLanguageSpecs {
		m[spec.name] = spec
	}
	return m
}()

// SupportedLanguages returns a sorted copy of the supported grammar names.
func SupportedLanguages() []string {
	out := make([]string, len(supportedLanguageSpecs))
	for i, spec := range supportedLanguageSpecs {
		out[i] = spec.name
	}
	return out
}

// EmbeddedElements returns the declared embedded sub-language elements hosted
// by lang, derived from the single supportedLanguageSpecs grammar contract.
func EmbeddedElements(lang string) []EmbeddedElementSpec {
	norm := strings.ToLower(strings.TrimSpace(lang))
	if parent, ok := supportedDialects[norm]; ok {
		norm = parent
	}
	spec, ok := supportedLanguageByName[norm]
	if !ok || len(spec.embedded) == 0 {
		return nil
	}
	out := make([]EmbeddedElementSpec, len(spec.embedded))
	copy(out, spec.embedded)
	return out
}

// EmbeddedElement looks up the embedded sub-language contract for elementKind
// inside host grammar lang.
func EmbeddedElement(lang, elementKind string) (EmbeddedElementSpec, bool) {
	norm := strings.ToLower(strings.TrimSpace(lang))
	if parent, ok := supportedDialects[norm]; ok {
		norm = parent
	}
	spec, ok := supportedLanguageByName[norm]
	if !ok {
		return EmbeddedElementSpec{}, false
	}
	for _, emb := range spec.embedded {
		if emb.ElementKind == elementKind {
			return emb, true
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
	if _, ok := supportedLanguageByName[name]; ok {
		return name
	}
	return ""
}
