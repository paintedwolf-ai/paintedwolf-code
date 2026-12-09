// Package credentialname answers whether a field or URL query parameter name
// carries a credential. The declared catalog config.CredentialNames is the only
// source; every redactor that decides by name asks this package.
package credentialname

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
)

// Match is how a catalog entry compares with a normalized name.
type Match string

const (
	// MatchExact matches a name equal to the entry.
	MatchExact Match = "exact"
	// MatchContains matches a name that contains the entry.
	MatchContains Match = "contains"
)

// Entry is one declared credential name.
type Entry struct {
	Name  string `yaml:"name"`
	Match Match  `yaml:"match"`
}

// Catalog is the loaded credential-name catalog.
type Catalog struct {
	entries  []Entry
	exact    map[string]bool
	contains []string
}

type catalogFile struct {
	Version int     `yaml:"version"`
	Names   []Entry `yaml:"names"`
}

var bundled = sync.OnceValues(func() (Catalog, error) {
	raw, err := config.Read(config.CredentialNames)
	if err != nil {
		return Catalog{}, fmt.Errorf("credential name catalog: %w", err)
	}
	return Parse(raw)
})

// Bundled returns the stock catalog.
func Bundled() (Catalog, error) {
	return bundled()
}

// Parse decodes and validates a catalog document.
func Parse(raw []byte) (Catalog, error) {
	var file catalogFile
	if err := config.DecodeYAML(raw, &file); err != nil {
		return Catalog{}, fmt.Errorf("credential name catalog: %w", err)
	}
	if file.Version != 1 {
		return Catalog{}, fmt.Errorf("credential name catalog version %d is not supported", file.Version)
	}
	if len(file.Names) == 0 {
		return Catalog{}, errors.New("credential name catalog names nothing")
	}
	c := Catalog{entries: file.Names, exact: map[string]bool{}}
	seen := map[string]bool{}
	for _, e := range file.Names {
		if e.Name == "" || Normalize(e.Name) != e.Name {
			return Catalog{}, fmt.Errorf("credential name %q must be normalized (lowercase, _ for - and space, no surrounding space)", e.Name)
		}
		if seen[e.Name] {
			return Catalog{}, fmt.Errorf("credential name %q is listed twice", e.Name)
		}
		seen[e.Name] = true
		switch e.Match {
		case MatchExact:
			c.exact[e.Name] = true
		case MatchContains:
			c.contains = append(c.contains, e.Name)
		default:
			return Catalog{}, fmt.Errorf("credential name %q has unknown match %q", e.Name, e.Match)
		}
	}
	for _, e := range file.Names {
		for _, frag := range c.contains {
			if frag != e.Name && strings.Contains(e.Name, frag) {
				return Catalog{}, fmt.Errorf("credential name %q is already covered by contains entry %q", e.Name, frag)
			}
		}
	}
	return c, nil
}

// Normalize lowercases name, trims it and turns "-" and " " into "_".
func Normalize(name string) string {
	return strings.NewReplacer("-", "_", " ", "_").Replace(strings.ToLower(strings.TrimSpace(name)))
}

// Entries returns the declared entries in catalog order.
func (c Catalog) Entries() []Entry {
	return append([]Entry(nil), c.entries...)
}

// Names returns the declared names with the given match mode, in catalog order.
func (c Catalog) Names(match Match) []string {
	var out []string
	for _, e := range c.entries {
		if e.Match == match {
			out = append(out, e.Name)
		}
	}
	return out
}

// Matches reports whether name carries a credential under this catalog.
func (c Catalog) Matches(name string) bool {
	n := Normalize(name)
	if n == "" {
		return false
	}
	if c.exact[n] {
		return true
	}
	for _, frag := range c.contains {
		if strings.Contains(n, frag) {
			return true
		}
	}
	return false
}

// IsCredential reports whether name carries a credential under the bundled
// catalog. An unreadable catalog answers true, so callers redact.
func IsCredential(name string) bool {
	c, err := bundled()
	if err != nil {
		return true
	}
	return c.Matches(name)
}
