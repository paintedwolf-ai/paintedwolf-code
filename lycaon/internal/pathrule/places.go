package pathrule

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
)

// Folder is one project folder and where a call has it: in the project itself,
// or in the copy that a worker changes.
type Folder struct {
	Project string
	Here    string
}

type foldersKey struct{}

// WithFolders gives the rules of a call the folders it works in.
func WithFolders(ctx context.Context, folders []Folder) context.Context {
	return context.WithValue(ctx, foldersKey{}, slices.Clone(folders))
}

// FoldersOf returns the folders of the call, or projectDir alone.
func FoldersOf(ctx context.Context, projectDir string) []Folder {
	if folders, ok := ctx.Value(foldersKey{}).([]Folder); ok && len(folders) > 0 {
		return folders
	}
	if projectDir = strings.TrimSpace(projectDir); projectDir == "" {
		return nil
	}
	return []Folder{{Project: projectDir, Here: projectDir}}
}

// For turns a person's pattern into the rules that hold for a call. A pattern
// without "/" names an entry anywhere, one that starts at "/" or "~" a place on
// this computer, and any other a place in each project folder. A file in a
// worker's copy counts as the project file it stands for.
func For(pattern string, folders []Folder) ([]Rule, error) {
	pattern = strings.TrimSpace(pattern)
	if pattern == "~" || strings.HasPrefix(pattern, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		pattern = home + strings.TrimPrefix(pattern, "~")
	}
	var rules []Rule
	add := func(below, pattern string) {
		rule := Rule{Below: below, Pattern: pattern}
		if !slices.ContainsFunc(rules, func(r Rule) bool { return r.Below == below && r.Pattern == pattern }) {
			rules = append(rules, rule)
		}
	}
	if !filepath.IsAbs(pattern) {
		if !strings.Contains(strings.TrimSuffix(pattern, "/"), "/") {
			add("/", pattern)
		} else {
			for _, folder := range folders {
				for _, place := range []string{folder.Project, folder.Here} {
					add(filepath.Clean(place), pattern)
					add(fspath.CanonicalPath(place), pattern)
				}
			}
		}
		return rules, compiles(rules)
	}
	for _, pattern := range []string{pattern, resolved(pattern)} {
		add("/", pattern)
		compiled, err := Rule{Below: "/", Pattern: pattern}.Compile()
		if err != nil {
			return nil, err
		}
		for _, folder := range folders {
			if folder.Here == folder.Project {
				continue
			}
			here := fspath.CanonicalPath(folder.Here)
			for _, project := range []string{filepath.Clean(folder.Project), fspath.CanonicalPath(folder.Project)} {
				below, all := compiled.cover.Below(project)
				if all {
					below = []string{"/**"}
				}
				for _, pattern := range below {
					add(here, pattern)
				}
			}
		}
	}
	return rules, compiles(rules)
}

func compiles(rules []Rule) error {
	for _, rule := range rules {
		if _, err := rule.Compile(); err != nil {
			return err
		}
	}
	return nil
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
	head = fspath.CanonicalPath(head)
	// A resolved folder may hold characters that a pattern reads as its own.
	for _, special := range []string{`\`, "*", "?", "["} {
		head = strings.ReplaceAll(head, special, `\`+special)
	}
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
// call with these folders. A pattern that cannot be read covers everything.
func Covers(pattern string, folders []Folder, path string) bool {
	rules, err := For(pattern, folders)
	if err != nil {
		return true
	}
	places := PlacesOf(path)
	return slices.ContainsFunc(rules, func(rule Rule) bool {
		compiled, err := rule.Compile()
		return err != nil || slices.ContainsFunc(places, compiled.cover.Covers)
	})
}
