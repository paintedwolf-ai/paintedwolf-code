// Package credentialname answers whether a field or URL query parameter name
// carries a credential. The declared catalog config.CredentialNames is the only
// source; ./task codegen:credential-names validates it and generates the table
// this package reads, and every redactor that decides by name asks here.
package credentialname

import (
	"slices"
	"strings"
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
	return []Context{Field, URL}
}

// Entries returns the declared entries in catalog order.
func (c Catalog) Entries() []Entry {
	out := slices.Clone(c.entries)
	for i := range out {
		out[i].In = slices.Clone(out[i].In)
	}
	return out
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

// Matches reports whether name, appearing in ctx, carries a credential.
func (c Catalog) Matches(ctx Context, name string) bool {
	n := Normalize(name)
	if n == "" {
		return false
	}
	segments := "_" + n + "_"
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
			if strings.Contains(segments, "_"+e.Name+"_") {
				return true
			}
		}
	}
	return false
}
