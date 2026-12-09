// Package credentialname answers whether a field or URL query parameter name
// carries a credential. The declared catalog config.CredentialNames is the only
// source; every redactor that decides by name reads the catalog loaded here.
package credentialname

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/config"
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
	Name  string    `yaml:"name"`
	Match Match     `yaml:"match"`
	In    []Context `yaml:"in"`
}

// Catalog is the loaded credential-name catalog.
type Catalog struct {
	entries []Entry
}

type catalogFile struct {
	Version int     `yaml:"version"`
	Names   []Entry `yaml:"names"`
}

// bundled is loaded when the binary starts; an invalid bundle stops it.
var bundled = mustLoadBundled()

func mustLoadBundled() Catalog {
	raw, err := config.Read(config.CredentialNames)
	if err == nil {
		var c Catalog
		if c, err = Parse(raw); err == nil {
			return c
		}
	}
	panic(fmt.Sprintf("credential name catalog %s: %v", config.CredentialNames, err))
}

// Bundled returns the stock catalog.
func Bundled() Catalog {
	return bundled
}

// Parse decodes and validates a catalog document.
func Parse(raw []byte) (Catalog, error) {
	var file catalogFile
	if err := config.DecodeYAML(raw, &file); err != nil {
		return Catalog{}, err
	}
	if file.Version != 1 {
		return Catalog{}, fmt.Errorf("version %d is not supported", file.Version)
	}
	if len(file.Names) == 0 {
		return Catalog{}, errors.New("the catalog names nothing")
	}
	seen := map[string]bool{}
	for _, e := range file.Names {
		if e.Name == "" || Normalize(e.Name) != e.Name || slices.Contains(strings.Split(e.Name, "_"), "") {
			return Catalog{}, fmt.Errorf("name %q must be normalized", e.Name)
		}
		if seen[e.Name] {
			return Catalog{}, fmt.Errorf("name %q is listed twice", e.Name)
		}
		seen[e.Name] = true
		if e.Match != MatchToken && e.Match != MatchContains {
			return Catalog{}, fmt.Errorf("name %q has unknown match %q", e.Name, e.Match)
		}
		if len(e.In) == 0 {
			return Catalog{}, fmt.Errorf("name %q applies nowhere", e.Name)
		}
		for i, ctx := range e.In {
			if ctx != Field && ctx != URL {
				return Catalog{}, fmt.Errorf("name %q has unknown context %q", e.Name, ctx)
			}
			if slices.Contains(e.In[:i], ctx) {
				return Catalog{}, fmt.Errorf("name %q repeats context %q", e.Name, ctx)
			}
		}
	}
	return Catalog{entries: file.Names}, nil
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
	return slices.Clone(c.entries)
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
