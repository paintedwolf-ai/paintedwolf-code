package filekind

import "strings"

// caseInsensitiveLanguages fold callable identifier case per grammar rules.
var caseInsensitiveLanguages = map[string]bool{
	"apex":       true,
	"commonlisp": true,
	"hack":       true,
	"php":        true,
	"powershell": true,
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

// IsNavigationSupported reports whether lang is a supported product language
// or recognized dialect participating in source navigation.
func IsNavigationSupported(lang string) bool {
	norm := strings.ToLower(strings.TrimSpace(lang))
	if norm == "" {
		return false
	}
	if _, ok := supportedDialects[norm]; ok {
		return true
	}
	return supportFor(norm).StructuralNavigation
}

// LanguageFamily returns the interoperating language family for reach matching.
// Dialects that interoperate across files share one family; all other languages
// default to their normalized grammar name.
func LanguageFamily(lang string) string {
	norm := strings.ToLower(strings.TrimSpace(lang))
	switch norm {
	case "":
		return ""
	case "javascript", "typescript", "tsx", "jsx":
		return "js_ts"
	case "c", "cpp":
		return "c_cpp"
	default:
		return norm
	}
}

// LanguageMatchesFamily reports whether a file whose grammar is lang can
// participate in a reach query targeting targetFamily, deriving embedded host
// eligibility from the grammar support catalog.
func LanguageMatchesFamily(lang, targetFamily string) bool {
	if targetFamily == "" {
		return false
	}
	if LanguageFamily(lang) == targetFamily {
		return true
	}
	for _, emb := range EmbeddedElements(lang) {
		if LanguageFamily(emb.DefaultLang) == targetFamily {
			return true
		}
	}
	return false
}

// IsCallableLanguage reports whether lang's grammar expresses callable
// declarations and call sites for reach analysis. Unknown or undeclared
// grammars fail closed (false).
func IsCallableLanguage(lang string) bool {
	spec := supportFor(parentGrammar(lang))
	return spec.StructuralNavigation && spec.Callable
}

// NormalizeIdentifier applies grammar-native case and quoting rules for
// identifier comparison while preserving original spelling for display.
func NormalizeIdentifier(lang, name string) string {
	normLang := strings.ToLower(strings.TrimSpace(lang))
	ident := strings.TrimSpace(name)
	if ident == "" {
		return ""
	}
	switch normLang {
	case "c_sharp":
		ident = strings.TrimPrefix(ident, "@")
	case "kotlin", "swift", "scala":
		if len(ident) >= 2 && ident[0] == '`' && ident[len(ident)-1] == '`' {
			ident = ident[1 : len(ident)-1]
		}
	case "json", "yaml":
		if len(ident) >= 2 && ((ident[0] == '"' && ident[len(ident)-1] == '"') || (ident[0] == '\'' && ident[len(ident)-1] == '\'')) {
			ident = ident[1 : len(ident)-1]
		}
	}
	if caseInsensitiveLanguages[normLang] {
		return strings.ToLower(ident)
	}
	return ident
}

// SameIdentifier reports whether two identifiers match within the same language
// family according to grammar-native spelling and case rules.
func SameIdentifier(langA, nameA, langB, nameB string) bool {
	famA := LanguageFamily(langA)
	famB := LanguageFamily(langB)
	if famA == "" || famA != famB {
		return false
	}
	a := NormalizeIdentifier(langA, nameA)
	b := NormalizeIdentifier(langB, nameB)
	return a != "" && a == b
}
