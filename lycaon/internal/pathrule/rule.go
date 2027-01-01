// Package pathrule holds a person's path rules as a sandbox enforces them: a
// pattern below a folder, and the exact places the person opened in it.
package pathrule

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/pkg/pathglob"
)

// Rule keeps the places Pattern covers below the folder Below closed.
type Rule struct {
	Below   string `json:"below"`
	Pattern string `json:"pattern"`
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
	return Compiled{cover: cover, reads: r.Reads, writes: r.Writes}, err
}

// At is how far path has come through the rule's pattern.
func (c Compiled) At(path string) pathglob.Progress { return c.cover.At(path) }

// Exact is the one place the rule names, or "" for a pattern.
func (c Compiled) Exact() string { return c.cover.Exact() }

// Opened reports an approval of access to path.
func (c Compiled) Opened(path string, access Access) bool {
	opens := func(place string) bool {
		return path == place || strings.HasPrefix(path, strings.TrimSuffix(place, "/")+"/")
	}
	return slices.ContainsFunc(c.writes, opens) || access == Read && slices.ContainsFunc(c.reads, opens)
}

// Holds reports whether the rule keeps path closed for access.
func (c Compiled) Holds(path string, access Access) bool {
	return c.cover.Covers(path) && !c.Opened(path, access)
}
