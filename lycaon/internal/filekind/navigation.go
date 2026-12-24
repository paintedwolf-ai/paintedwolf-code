package filekind

import "strings"

// nonCallableLanguages are supported declarative, markup, schema, or query
// grammars that do not define user-authored callables.
var nonCallableLanguages = map[string]bool{
	"dockerfile": true,
	"hcl":        true,
	"html":       true,
	"json":       true,
	"markdown":   true,
	"promql":     true,
	"proto":      true,
	"vue":        true,
	"xml":        true,
	"yaml":       true,
}

// callableDialects are grammars whose files count as a supported language with
// callables.
var callableDialects = map[string]bool{"tsx": true, "jsx": true}

// IsCallableLanguage reports whether lang's grammar expresses callable
// declarations and call sites. A dialect answers as a supported language does.
func IsCallableLanguage(lang string) bool {
	norm := strings.ToLower(strings.TrimSpace(lang))
	return !nonCallableLanguages[norm] && (callableDialects[norm] || supportFor(norm).StructuralNavigation)
}
