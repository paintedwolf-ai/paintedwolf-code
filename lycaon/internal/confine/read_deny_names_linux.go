package confine

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"syscall"

	"github.com/lycaon/lycaon/internal/confine/linuxsandbox"
)

// hideNamedFiles covers each existing file a name filter refuses, because a
// mount needs a path. The search has no limit: a launch whose search did not
// finish is refused.
func (pc *planCompiler) hideNamedFiles(matches []fsMatch) error {
	patterns := map[string][]*regexp.Regexp{}
	for _, m := range matches {
		if m.regex == "" {
			continue
		}
		pattern, err := regexp.Compile(m.regex)
		if err != nil || m.subpath == "" || !m.files {
			return &linuxsandbox.Unsupported{Code: linuxsandbox.UnsupportedFilesystemRule, Detail: "read filter " + m.regex}
		}
		patterns[m.subpath] = append(patterns[m.subpath], pattern)
	}
	for below, names := range patterns {
		paths, err := unreadableBelow(below, func(name string) bool {
			return slices.ContainsFunc(names, func(pattern *regexp.Regexp) bool { return pattern.MatchString("/" + name) })
		})
		if err != nil {
			return &linuxsandbox.Unsupported{Code: linuxsandbox.UnsupportedFilesystemRule, Detail: "find protected files: " + err.Error()}
		}
		for _, path := range paths {
			pc.hidden[path] = true
			delete(pc.restored, path)
		}
	}
	return nil
}

// unreadableBelow lists the regular files below root that named selects, and
// the folders it may not list: their files can still be opened by name.
func unreadableBelow(root string, named func(string) bool) ([]string, error) {
	var out []string
	pending := []string{root}
	for len(pending) > 0 {
		dir := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		entries, err := os.ReadDir(dir)
		switch {
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
			// Removed or replaced since its parent was listed.
			continue
		case errors.Is(err, fs.ErrPermission):
			out = append(out, dir)
			continue
		case err != nil:
			return nil, fmt.Errorf("list %s: %w", dir, err)
		}
		for _, entry := range entries {
			path := filepath.Join(dir, entry.Name())
			if entry.IsDir() {
				pending = append(pending, path)
			} else if entry.Type().IsRegular() && named(entry.Name()) {
				out = append(out, path)
			}
		}
	}
	return out, nil
}
