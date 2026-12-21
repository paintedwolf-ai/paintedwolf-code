package filekind

import (
	"strings"
)

type supportedLanguageSpec struct {
	name     string
	callable bool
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
	{name: "html", callable: false},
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
	{name: "vue", callable: false},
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
