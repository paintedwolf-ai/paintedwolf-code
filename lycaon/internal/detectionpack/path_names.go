package detectionpack

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
)

// pathNames are the names one event field gives its files. A pattern compares
// a name the way the file's own filesystem does.
type pathNames struct {
	names []string
	folds map[string]bool
}

// eventPaths names files the way rules spell them. The home folder is ~/
// whatever the machine calls it, and a system folder is the link that leads to
// it, such as /etc.
func eventPaths(paths []string) pathNames {
	out := pathNames{folds: map[string]bool{}}
	home, _ := os.UserHomeDir()
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		location := path
		if rest, ok := strings.CutPrefix(path, "~/"); ok && home != "" {
			location = filepath.Join(home, rest)
		}
		folds := confine.FoldsCase(location)
		for _, name := range spellings(path, home) {
			out.names = append(out.names, name)
			out.folds[name] = out.folds[name] || folds
		}
	}
	out.names = canonicalBounded(out.names, len(out.names))
	return out
}

func spellings(path, home string) []string {
	if strings.TrimSpace(home) != "" {
		for _, folder := range []string{filepath.Clean(home), fspath.CanonicalPath(home)} {
			if rest, ok := below(path, folder); ok {
				return []string{"~" + rest}
			}
		}
	}
	names := []string{path}
	for folder, link := range fspath.RootLinks() {
		if rest, ok := below(path, folder); ok {
			names = append(names, link+rest)
		}
	}
	return names
}

// below returns what follows folder in a path at or under it.
func below(path, folder string) (string, bool) {
	if folder == "" || !filepath.IsAbs(path) || !confine.PathAtOrUnder(path, folder) {
		return "", false
	}
	depth := strings.Count(filepath.ToSlash(filepath.Clean(folder)), "/") + 1
	parts := strings.Split(filepath.ToSlash(filepath.Clean(path)), "/")
	if len(parts) <= depth {
		return "", true
	}
	return "/" + strings.Join(parts[depth:], "/"), true
}
