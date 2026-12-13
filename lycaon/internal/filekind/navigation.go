package filekind

import (
	"sort"
	"strings"

	"github.com/odvcencio/gotreesitter/grammars"
)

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
	for _, supported := range supportedLanguages {
		if supported == norm {
			return true
		}
	}
	return false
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

// IsCallableLanguage reports whether lang's grammar expresses callable
// declarations and call sites for reach analysis.
func IsCallableLanguage(lang string) bool {
	norm := strings.ToLower(strings.TrimSpace(lang))
	if !IsNavigationSupported(norm) {
		return false
	}
	return !nonCallableLanguages[norm]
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

// RegisteredFileForms returns the sorted, deduplicated sample filenames
// (extensions and special filenames) that production detection resolves to
// lang, resolving overlapping extension claims by the production winner.
func RegisteredFileForms(lang string) []string {
	norm := strings.ToLower(strings.TrimSpace(lang))
	if norm == "" {
		return nil
	}
	entry := grammars.DetectLanguageByName(norm)
	if entry == nil {
		return nil
	}
	seen := make(map[string]struct{})
	addIfWinner := func(sample string) {
		winner := GrammarForPath(sample)
		if winner == nil || !strings.EqualFold(winner.Name, entry.Name) {
			return
		}
		if _, dup := seen[sample]; dup {
			return
		}
		seen[sample] = struct{}{}
	}
	for _, ext := range entry.Extensions {
		e := strings.TrimSpace(ext)
		if e == "" {
			continue
		}
		if !strings.HasPrefix(e, ".") {
			addIfWinner(e)
		} else {
			addIfWinner("sample" + e)
		}
	}
	// Include production special filenames and fallbacks not listed as extensions.
	switch norm {
	case "dockerfile":
		addIfWinner("Dockerfile")
	case "groovy":
		addIfWinner("build.gradle")
	case "javascript":
		addIfWinner("sample.jsx")
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}
