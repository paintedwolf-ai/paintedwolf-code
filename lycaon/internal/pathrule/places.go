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
}

// FoldersIn returns folders, or projectDir alone when a call states none.
func FoldersIn(folders []Folder, projectDir string) []Folder {
	projectDir = strings.TrimSpace(projectDir)
	if len(folders) > 0 || projectDir == "" {
		return folders
	}
	return []Folder{{Project: projectDir, Here: projectDir}}
}

// For turns a person's pattern into the rules that hold for a call. A pattern
// without "/" names an entry anywhere, one that starts at "/" or "~" a place on
// this computer, and any other a place in each project folder. A file in a
// worker's copy counts as the project file it stands for. A pattern that names
// no place gives a rule that does not compile, so the caller can say so.
func For(pattern string, folders []Folder) []Rule {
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
			addCopies(add, pattern, folders)
		}
	case pattern != "." && pattern != ".." && !strings.Contains(strings.TrimSuffix(pattern, "/"), "/"):
		add("/", pattern)
	default:
		for _, folder := range folders {
			for _, place := range []string{folder.Project, folder.Here} {
				add(filepath.Clean(place), pattern)
				add(fspath.CanonicalPath(place), pattern)
			}
		}
	}
	return rules
}

// addCopies adds what pattern covers of a project in the worker's copy of it.
func addCopies(add func(below, pattern string), pattern string, folders []Folder) {
	compiled, err := Rule{Below: "/", Pattern: pattern}.Compile()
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
	places := PlacesOf(path)
	return slices.ContainsFunc(For(pattern, folders), func(rule Rule) bool {
		compiled, err := rule.Compile()
		return err == nil && slices.ContainsFunc(places, compiled.cover.Covers)
	})
}
