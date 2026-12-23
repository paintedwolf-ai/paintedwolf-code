package filekind

import "strings"

// navigationSupport returns the catalog entry that governs source navigation
// in lang, which for a dialect is its parent's.
func navigationSupport(lang string) grammarSupport {
	entry := supportFor(strings.ToLower(strings.TrimSpace(lang)))
	if entry.DialectOf != "" {
		return supportFor(entry.DialectOf)
	}
	return entry
}

// IsNavigationSupported reports whether lang is a supported product language
// or recognized dialect participating in source navigation.
func IsNavigationSupported(lang string) bool {
	return navigationSupport(lang).StructuralNavigation
}

// LanguageFamily returns the interoperating language family for reach matching.
// A language outside every declared family is its own.
func LanguageFamily(lang string) string {
	entry := navigationSupport(lang)
	switch {
	case entry.Family != "":
		return entry.Family
	case entry.Name != "":
		return entry.Name
	default:
		return strings.ToLower(strings.TrimSpace(lang))
	}
}

// IsCallableLanguage reports whether lang's grammar expresses callable
// declarations and call sites for reach analysis.
func IsCallableLanguage(lang string) bool {
	entry := navigationSupport(lang)
	return entry.StructuralNavigation && entry.Callables != callableNamesNone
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
	if navigationSupport(normLang).Callables == callableNamesIgnoreCase {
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
