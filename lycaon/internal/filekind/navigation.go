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
	_, ok := supportedLanguageByName[norm]
	return ok
}

// embeddedLanguageFamilies maps host document grammars to callable language
// families whose blocks they embed (e.g. HTML/Vue <script> blocks).
var embeddedLanguageFamilies = map[string][]string{
	"html": {"js_ts"},
	"vue":  {"js_ts"},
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
// participate in a reach query targeting targetFamily, including embedded
// script hosts (HTML/Vue for js_ts).
func LanguageMatchesFamily(lang, targetFamily string) bool {
	if targetFamily == "" {
		return false
	}
	if LanguageFamily(lang) == targetFamily {
		return true
	}
	norm := strings.ToLower(strings.TrimSpace(lang))
	for _, embedded := range embeddedLanguageFamilies[norm] {
		if embedded == targetFamily {
			return true
		}
	}
	return false
}

// IsCallableLanguage reports whether lang's grammar expresses callable
// declarations and call sites for reach analysis. Unknown or undeclared
// grammars fail closed (false).
func IsCallableLanguage(lang string) bool {
	norm := strings.ToLower(strings.TrimSpace(lang))
	if parent, ok := supportedDialects[norm]; ok {
		norm = parent
	}
	spec, ok := supportedLanguageByName[norm]
	return ok && spec.callable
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
