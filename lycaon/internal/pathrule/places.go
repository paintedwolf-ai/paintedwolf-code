package pathrule

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/pkg/pathglob"
)

// Folder is one project folder and where a call has it: in the project itself,
// or in the copy that a worker changes.
type Folder struct {
	Project string
	Here    string
	// ID and Label name the attached folder. Primary marks the project's first.
	ID      string
	Label   string
	Primary bool
	// Area marks a folder of the chat itself, which only a pattern that starts
	// with its @label names.
	Area bool
}

// FoldersIn returns folders, with projectDir when a call states no project
// folder.
func FoldersIn(folders []Folder, projectDir string) []Folder {
	projectDir = strings.TrimSpace(projectDir)
	if projectDir == "" || slices.ContainsFunc(folders, func(folder Folder) bool { return !folder.Area }) {
		return folders
	}
	return append([]Folder{{Project: projectDir, Here: projectDir}}, folders...)
}

// For turns a person's pattern into the rules that hold for a call. A pattern
// without "/" names an entry anywhere, one that starts at "/" or "~" a place on
// this computer, one that starts with a folder's @label a place in that folder,
// and any other a place in each project folder. A file in a worker's copy counts
// as the project file it stands for. A pattern that names no place gives a rule
// that does not compile, so the caller can say so.
func For(pattern string, folders []Folder) []Rule { return rulesFor(pattern, folders, folders, true) }

// In is For where the pattern holds for the files of folders[at] alone. A place
// on this computer stays one, in the copy of any of folders too.
func In(pattern string, folders []Folder, at int) []Rule {
	rules := rulesFor(pattern, folders[at:at+1], folders, false)
	for i := range rules {
		rules[i].Folder = folders[at].ID
	}
	return rules
}

// rulesFor reads pattern in the folders it is of, among those of the call.
func rulesFor(pattern string, of, folders []Folder, everywhere bool) []Rule {
	named := strings.TrimSpace(pattern)
	pattern = named
	if pattern == "~" || strings.HasPrefix(pattern, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			// Without a home folder the rest of the pattern holds anywhere.
			home = "/**"
		}
		pattern = home + strings.TrimPrefix(pattern, "~")
	}
	var rules []Rule
	add := func(below, pattern string) {
		rule := Rule{Below: below, Pattern: pattern, Named: named}
		if !slices.ContainsFunc(rules, func(r Rule) bool { return r.Below == below && r.Pattern == pattern }) {
			rules = append(rules, rule)
		}
	}
	switch {
	case filepath.IsAbs(pattern):
		for _, pattern := range []string{pattern, resolved(pattern)} {
			add("/", pattern)
			addCopies(add, Rule{Below: "/", Pattern: pattern}, folders)
		}
	case pattern != "." && pattern != ".." && !strings.Contains(strings.TrimSuffix(pattern, "/"), "/"):
		if folder, rest, ok := labelled(pattern, of); ok {
			addBelow(add, []Folder{folder}, folders, rest)
			break
		}
		if !everywhere {
			addBelow(add, of, folders, pattern)
			break
		}
		add("/", pattern)
		rules[0].Writes = fromFolders(add, rules[0], folders)
	default:
		if folder, rest, ok := labelled(pattern, of); ok {
			addBelow(add, []Folder{folder}, folders, rest)
			break
		}
		addBelow(add, slices.DeleteFunc(slices.Clone(of), func(folder Folder) bool { return folder.Area }), folders, pattern)
	}
	return rules
}

// labelled splits a pattern that starts with the @label of one of folders.
func labelled(pattern string, folders []Folder) (Folder, string, bool) {
	label, rest, _ := strings.Cut(pattern, "/")
	if len(label) < 2 || label[0] != '@' {
		return Folder{}, "", false
	}
	at := slices.IndexFunc(folders, func(folder Folder) bool { return strings.EqualFold(folder.Label, label[1:]) })
	if at < 0 {
		return Folder{}, "", false
	}
	return folders[at], "./" + rest, true
}

// addBelow counts pattern from each folder in of. One that climbs out of the
// folder counts from the project's place alone: what lies beside a copy is not
// what lies beside the project.
func addBelow(add func(below, pattern string), of, folders []Folder, pattern string) {
	climbs := slices.Contains(strings.Split(pattern, "/"), "..")
	for _, folder := range of {
		own, others := folder, folders
		if climbs {
			own.Here = own.Project
		} else {
			others = slices.DeleteFunc(slices.Clone(folders), func(other Folder) bool { return other == folder })
		}
		for _, place := range placesOf(own) {
			add(place, pattern)
			addCopies(add, Rule{Below: place, Pattern: pattern}, others)
		}
	}
}

// ClosedToChanges keeps every project folder among folders closed for writing
// and open for reading, as the project's rule asks. What Git records in a
// repository is not one of the project's files and stays open.
func ClosedToChanges(folders []Folder, rule Rule) []Rule {
	var rules []Rule
	for _, folder := range folders {
		if folder.Area {
			continue
		}
		for _, place := range placesOf(folder) {
			rule.Below, rule.Pattern, rule.WritesOpen, rule.Project = place, "**", "**/.git", true
			rule.Reads = []string{place}
			rules = append(rules, rule)
		}
	}
	return rules
}

// placesOf is where the files of folder lie, before and after links.
func placesOf(folder Folder) []string {
	var places []string
	for _, place := range []string{folder.Project, folder.Here} {
		places = append(places, filepath.Clean(place), fspath.CanonicalPath(place))
	}
	slices.Sort(places)
	return slices.Compact(places)
}

// fromFolders counts a name from the project folder. That folder and those above
// it can have the name too, which says nothing about the files of the project.
// Seen from another folder around it, its name counts like any other. It returns the places that everywhere leaves
// to the rules added here.
func fromFolders(add func(below, pattern string), everywhere Rule, folders []Folder) []string {
	compiled, err := everywhere.Compile()
	if err != nil {
		return nil
	}
	var left []string
	pattern := everywhere.Pattern
	for _, folder := range folders {
		for _, place := range placesOf(folder) {
			if !compiled.cover.Covers(place) {
				continue
			}
			left = append(left, place)
			add(place, pattern)
			for _, outer := range folders {
				for _, around := range placesOf(outer) {
					if around != place && fspath.NewRootMatcher(around).Contains(place) {
						add(around, pattern)
						addCopies(add, Rule{Below: around, Pattern: pattern}, []Folder{folder})
					}
				}
			}
		}
	}
	return left
}

// addCopies adds what rule covers of a project in the worker's copy of it.
func addCopies(add func(below, pattern string), rule Rule, folders []Folder) {
	compiled, err := rule.Compile()
	if err != nil {
		return
	}
	for _, folder := range folders {
		if folder.Here == folder.Project {
			continue
		}
		here := fspath.CanonicalPath(folder.Here)
		for _, project := range []string{filepath.Clean(folder.Project), fspath.CanonicalPath(folder.Project)} {
			patterns, all := compiled.cover.Below(project)
			if all {
				add("/", pathglob.Literal(here))
			}
			for _, pattern := range patterns {
				add(here, pattern)
			}
		}
	}
}

// resolved follows the links in the folders that pattern spells out.
func resolved(pattern string) string {
	parts := strings.Split(pattern, "/")
	plain := slices.IndexFunc(parts, func(part string) bool { return strings.ContainsAny(part, `*?[\`) })
	if plain < 0 {
		plain = len(parts)
	}
	head := strings.Join(parts[:plain], "/")
	if head == "" {
		return pattern
	}
	head = pathglob.Literal(fspath.CanonicalPath(head))
	return strings.Join(append([]string{head}, parts[plain:]...), "/")
}

// PlacesOf returns where path lies: the entry it names, and what a link there
// leads to.
func PlacesOf(path string) []string {
	places := []string{filepath.Join(fspath.CanonicalPath(filepath.Dir(path)), filepath.Base(path))}
	if target := fspath.CanonicalPath(path); target != "" && target != places[0] {
		places = append(places, target)
	}
	return places
}

// Covers reports whether the person's pattern covers the absolute path for a
// call with these folders.
func Covers(pattern string, folders []Folder, path string) bool {
	bound := Bind(For(pattern, folders))
	return slices.ContainsFunc(PlacesOf(path), bound.Covers)
}

// Bound decides many places against the rules of one pattern.
type Bound []Compiled

// Bind compiles the rules of one pattern. One that names no place covers none.
func Bind(rules []Rule) Bound {
	bound := make(Bound, 0, len(rules))
	for _, rule := range rules {
		if compiled, err := rule.Compile(); err == nil {
			bound = append(bound, compiled)
		}
	}
	return bound
}

// Covers reports whether the pattern covers the one place, which is not
// followed when it is a link.
func (b Bound) Covers(place string) bool {
	return slices.ContainsFunc(b, func(rule Compiled) bool { return rule.Holds(place, Write) })
}

// CoversFolder reports whether the pattern covers the folder at place, or every
// file put in it.
func (b Bound) CoversFolder(place string) bool {
	return slices.ContainsFunc(b, func(rule Compiled) bool { return rule.coversFolder(place) && !rule.OpenedBelow(place, Write) })
}
