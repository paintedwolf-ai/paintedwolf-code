// Package credentialname answers whether a field or URL query parameter name
// carries a credential. The declared catalog config.CredentialNames is the only
// source; ./task codegen:credential-names validates it and generates the table
// this package reads, and every redactor that decides by name asks here.
package credentialname

import (
	"slices"
	"strings"
	"unicode"
)

// Match is how a catalog entry compares with a normalized name.
type Match string

const (
	// MatchToken matches a name equal to the entry or holding it as a run of segments.
	MatchToken Match = "token"
	// MatchContains matches a name that contains the entry anywhere.
	MatchContains Match = "contains"
)

// Context is where a name appears.
type Context string

const (
	// Field is a structured field or attribute name.
	Field Context = "field"
	// URL is a URL query parameter name.
	URL Context = "url"
	// Fragment permits matching inside unstructured diagnostic names.
	Fragment Context = "fragment"
)

// Entry is one declared credential name.
type Entry struct {
	Name  string
	Match Match
	In    []Context
}

// Catalog is a credential-name catalog.
type Catalog struct {
	entries []Entry
}

// Bundled returns the stock catalog, generated from config.CredentialNames.
func Bundled() Catalog {
	return Catalog{entries: bundledEntries}
}

// Normalize lowercases name, trims it and turns "-", "." and " " into "_".
func Normalize(name string) string {
	return strings.NewReplacer("-", "_", ".", "_", " ", "_").Replace(strings.ToLower(strings.TrimSpace(name)))
}

// Contexts returns every context a catalog entry may name.
func Contexts() []Context {
	return []Context{Field, URL, Fragment}
}

// Names returns the names that apply in ctx, in catalog order.
func (c Catalog) Names(ctx Context) []string {
	var out []string
	for _, e := range c.entries {
		if slices.Contains(e.In, ctx) {
			out = append(out, e.Name)
		}
	}
	return out
}

// Split camel-case words while keeping adjacent capitals in one acronym.
func wordSegments(name string) string {
	runes := []rune(name)
	var words strings.Builder
	for i, r := range runes {
		if i > 0 && unicode.IsUpper(r) {
			prev := runes[i-1]
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && i+1 < len(runes) && unicode.IsLower(runes[i+1])) {
				words.WriteByte('_')
			}
		}
		words.WriteRune(r)
	}
	return "_" + Normalize(words.String()) + "_"
}

// Matches reports whether name, appearing in ctx, carries a credential.
func (c Catalog) Matches(ctx Context, name string) bool {
	n := Normalize(name)
	if n == "" {
		return false
	}
	segments := "_" + n + "_"
	words := wordSegments(name)
	for _, e := range c.entries {
		if !slices.Contains(e.In, ctx) {
			continue
		}
		switch e.Match {
		case MatchContains:
			if strings.Contains(n, e.Name) {
				return true
			}
		case MatchToken:
			token := "_" + e.Name + "_"
			if strings.Contains(segments, token) || strings.Contains(words, token) {
				return true
			}
		}
	}
	return false
}
