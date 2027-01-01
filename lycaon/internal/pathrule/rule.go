// Package pathrule holds a person's path rules as a sandbox enforces them: a
// pattern below a folder, and the exact places the person opened in it.
package pathrule

import (
	"slices"
	"strings"

	"golang.org/x/text/unicode/norm"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/pkg/pathglob"
)

// Rule keeps the places Pattern covers below the folder Below closed.
type Rule struct {
	Below   string `json:"below"`
	Pattern string `json:"pattern"`
	// Named is the pattern as the person wrote it.
	Named string `json:"named,omitempty"`
	// Asks reports that the person can open places in the rule. Otherwise it
	// stays closed.
	Asks bool `json:"asks,omitempty"`
	// Reads and Writes are approved places, with everything below them. An
	// approved write also reads.
	Reads  []string `json:"reads,omitempty"`
	Writes []string `json:"writes,omitempty"`
}

// Access is what a program would do at a place.
type Access int

const (
	Read Access = iota
	// Write also covers making, moving, linking and removing a name.
	Write
)

// Compiled is a Rule ready to decide places.
type Compiled struct {
	cover  pathglob.Cover
	reads  []string
	writes []string
}

// Compile reads the rule's pattern.
func (r Rule) Compile() (Compiled, error) {
	cover, err := pathglob.NewCover(r.Below, r.Pattern)
	if err == nil && fspath.NamesIgnoreCase {
		cover = cover.IgnoringCase()
	}
	return Compiled{cover: cover, reads: r.Reads, writes: r.Writes}, err
}

// Open adds an approval for a place the rule covers. An approval for a wider
// folder was not given for this rule and opens nothing in it.
func (r Rule) Open(place string, access Access) Rule {
	compiled, err := r.Compile()
	if err != nil || !r.Asks || !compiled.cover.Covers(place) {
		return r
	}
	if access == Write {
		r.Writes = append(slices.Clone(r.Writes), place)
	} else {
		r.Reads = append(slices.Clone(r.Reads), place)
	}
	return r
}

// At is how far path has come through the rule's pattern.
func (c Compiled) At(path string) pathglob.Progress { return c.cover.At(path) }

// Exact is the one place the rule names, or "" for a pattern.
func (c Compiled) Exact() string { return c.cover.Exact() }

// Expression is the rule's pattern for the macOS sandbox.
func (c Compiled) Expression() string { return c.cover.Expression() }

// Folders are the fixed folders above the places the rule covers.
func (c Compiled) Folders() []string { return c.cover.Folders() }

// Approved are the places opened for access.
func (c Compiled) Approved(access Access) []string {
	if access == Write {
		return c.writes
	}
	return slices.Concat(c.reads, c.writes)
}

// Opened reports an approval of access to path.
func (c Compiled) Opened(path string, access Access) bool {
	path = norm.NFC.String(path)
	opens := func(place string) bool {
		place = strings.TrimSuffix(norm.NFC.String(place), "/")
		if fspath.NamesIgnoreCase {
			place, path = strings.ToLower(place), strings.ToLower(path)
		}
		return path == place || strings.HasPrefix(path, place+"/")
	}
	return slices.ContainsFunc(c.writes, opens) || access == Read && slices.ContainsFunc(c.reads, opens)
}

// Holds reports whether the rule keeps path closed for access.
func (c Compiled) Holds(path string, access Access) bool {
	return c.cover.Covers(path) && !c.Opened(path, access)
}
