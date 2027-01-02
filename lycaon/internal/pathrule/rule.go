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
	// Folder is the attached folder that the rule comes from and holds in, or
	// "" for a rule that holds in every one.
	Folder string `json:"folder,omitempty"`
	// Project marks the closed folders of ClosedToChanges.
	Project bool `json:"project,omitempty"`
	// Message is what that project rule says, and File the file that holds it.
	Message string `json:"message,omitempty"`
	File    string `json:"file,omitempty"`
	// WritesOpen is a pattern below the folder Below. What it covers stays open
	// for writing.
	WritesOpen string `json:"writes_open,omitempty"`
	// Asks reports that the person can open places in the rule. Otherwise it
	// stays closed.
	Asks bool `json:"asks,omitempty"`
	// ShowsAttributes leaves the size and dates of a file visible on macOS, as
	// they are on Linux. What the file holds stays closed.
	ShowsAttributes bool `json:"shows_attributes,omitempty"`
	// Reads and Writes are approved places, with everything below them. An
	// approved write also reads.
	Reads  []string `json:"reads,omitempty"`
	Writes []string `json:"writes,omitempty"`
	// ReadEntries and WriteEntries are approved without what lies below them.
	ReadEntries  []string `json:"read_entries,omitempty"`
	WriteEntries []string `json:"write_entries,omitempty"`
}

// Key names the rule in the approvals given for it. Two folders can each have a
// rule of the same pattern.
func Key(folder, pattern string) string {
	if folder == "" {
		return pattern
	}
	return folder + ":" + pattern
}

// Key names the rule in the approvals given for it.
func (r Rule) Key() string { return Key(r.Folder, r.Named) }

// Readable reports why no rule can be made of a person's pattern.
func Readable(pattern string) error {
	for _, rule := range For(pattern, []Folder{{Project: "/home/person/project", Here: "/home/person/project"}}) {
		if _, err := rule.Compile(); err != nil {
			return err
		}
	}
	return nil
}

// Unheld are the patterns of the rules that a program outside the sandbox can
// pass without an answer: those that deny, and any that names no place.
func Unheld(rules []Rule) []string {
	var out []string
	for _, rule := range rules {
		if _, err := rule.Compile(); err != nil || !rule.Asks {
			out = append(out, rule.Named)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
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
	cover pathglob.Cover
	// open covers WritesOpen, when the rule has it.
	open *pathglob.Cover
	rule Rule
}

// Compile reads the rule's pattern.
func (r Rule) Compile() (Compiled, error) {
	cover, err := r.coverOf(r.Pattern)
	compiled := Compiled{cover: cover, rule: r}
	if err == nil && r.WritesOpen != "" {
		var open pathglob.Cover
		open, err = r.coverOf(r.WritesOpen)
		compiled.open = &open
	}
	return compiled, err
}

func (r Rule) coverOf(pattern string) (pathglob.Cover, error) {
	cover, err := pathglob.NewCover(r.Below, pattern)
	if err == nil && fspath.NamesIgnoreCase {
		cover = cover.IgnoringCase()
	}
	return cover, err
}

// Open adds an approval for a place the rule covers, with everything below it. An approval for a wider
// folder was not given for this rule and opens nothing in it.
func (r Rule) Open(place string, access Access) Rule {
	compiled, err := r.Compile()
	if err != nil || !r.Asks || !compiled.coversFolder(place) {
		return r
	}
	if access == Write {
		r.Writes = append(slices.Clone(r.Writes), place)
	} else {
		r.Reads = append(slices.Clone(r.Reads), place)
	}
	return r
}

// OpenEntry is Open for the place alone. A file that does not exist yet can
// become a folder, and its approval was not for what is then put there.
func (r Rule) OpenEntry(place string, access Access) Rule {
	compiled, err := r.Compile()
	if err != nil || !r.Asks || !compiled.coversFolder(place) {
		return r
	}
	if access == Write {
		r.WriteEntries = append(slices.Clone(r.WriteEntries), place)
	} else {
		r.ReadEntries = append(slices.Clone(r.ReadEntries), place)
	}
	return r
}

// OpenEntries is OpenEntry for the places of one approved action that the rule
// still keeps closed.
func (r Rule) OpenEntries(reads, writes []string) Rule {
	compiled, err := r.Compile()
	if err != nil || !r.Asks {
		return r
	}
	held := func(places []string, access Access) []string {
		return slices.DeleteFunc(slices.Clone(places), func(place string) bool { return !compiled.Holds(place, access) })
	}
	r.ReadEntries = slices.Concat(r.ReadEntries, held(reads, Read))
	r.WriteEntries = slices.Concat(r.WriteEntries, held(writes, Write))
	return r
}

// LeaveCopy is the rule without what lies in folder, a copy of the person's
// files that the host judges by where they come from. Only a rule that names an
// entry wherever it lies would hold for the names in a copy.
func (r Rule) LeaveCopy(folder string) Rule {
	if compiled, err := r.Compile(); err != nil || !compiled.cover.Anywhere() {
		return r
	}
	r.Writes = append(slices.Clone(r.Writes), folder)
	return r
}

// At is how far path has come through the rule's pattern.
func (c Compiled) At(path string) pathglob.Progress { return c.cover.At(path) }

// anyName is a name that only a wildcard matches.
const anyName = "\x00any"

// coversFolder reports whether the rule covers place, or whatever is put in it.
func (c Compiled) coversFolder(place string) bool {
	return c.cover.Covers(place) || c.cover.Covers(strings.TrimSuffix(place, "/")+"/"+anyName)
}

// Exact is the one place the rule names, or "" for a pattern.
func (c Compiled) Exact() string { return c.cover.Exact() }

// Expression is the rule's pattern for the macOS sandbox.
func (c Compiled) Expression() string { return c.cover.Expression() }

// OpenExpression is the pattern of what stays open for writing, for the macOS
// sandbox, or "".
func (c Compiled) OpenExpression() string {
	if c.open == nil {
		return ""
	}
	return c.open.Expression()
}

// Folders are the fixed folders above the places the rule covers.
func (c Compiled) Folders() []string { return c.cover.Folders() }

// Approved are the places opened for access with everything below them.
func (c Compiled) Approved(access Access) []string {
	if access == Write {
		return c.rule.Writes
	}
	return slices.Concat(c.rule.Reads, c.rule.Writes)
}

// ApprovedEntries are the places opened for access alone.
func (c Compiled) ApprovedEntries(access Access) []string {
	if access == Write {
		return c.rule.WriteEntries
	}
	return slices.Concat(c.rule.ReadEntries, c.rule.WriteEntries)
}

// Opened reports an approval of access to path.
func (c Compiled) Opened(path string, access Access) bool {
	name := func(place string) string {
		place = norm.NFC.String(place)
		if fspath.NamesIgnoreCase {
			return strings.ToLower(place)
		}
		return place
	}
	if access == Write && c.open != nil && c.open.Covers(path) {
		return true
	}
	same := func(place string) bool { return name(place) == name(path) }
	return slices.ContainsFunc(c.ApprovedEntries(access), same) || c.OpenedBelow(path, access)
}

// OpenedBelow reports an approval that also opens what lies below path.
func (c Compiled) OpenedBelow(path string, access Access) bool {
	path = norm.NFC.String(path)
	opens := func(place string) bool {
		place = strings.TrimSuffix(norm.NFC.String(place), "/")
		if fspath.NamesIgnoreCase {
			place, path = strings.ToLower(place), strings.ToLower(path)
		}
		return path == place || strings.HasPrefix(path, place+"/")
	}
	return slices.ContainsFunc(c.Approved(access), opens)
}

// Holds reports whether the rule keeps path closed for access.
func (c Compiled) Holds(path string, access Access) bool {
	return c.cover.Covers(path) && !c.Opened(path, access)
}
