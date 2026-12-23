package filekind

import "strings"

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

// LanguageFamily returns the interoperating language family for reach matching.
// Dialects that interoperate across files share one family; all other languages
// default to their normalized grammar name.
func LanguageFamily(lang string) string {
	name := parentGrammar(lang)
	if family := supportFor(name).Identifiers.Family; family != "" {
		return family
	}
	return name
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
	return CallableFacts(lang) != nil
}

// NormalizeIdentifier applies grammar-native case and quoting rules for
// identifier comparison while preserving original spelling for display.
func NormalizeIdentifier(lang, name string) string {
	rules := supportFor(parentGrammar(lang)).Identifiers
	ident := strings.TrimPrefix(strings.TrimSpace(name), rules.Prefix)
	if last := len(ident) - 1; last > 0 && ident[0] == ident[last] && strings.IndexByte(rules.Quotes, ident[0]) >= 0 {
		ident = ident[1:last]
	}
	if rules.IgnoreCase {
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
