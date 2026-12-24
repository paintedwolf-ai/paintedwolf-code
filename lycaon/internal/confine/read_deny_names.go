package confine

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"syscall"

	"github.com/lycaon/lycaon/internal/protectedpath"
)

// ReadDenyNames refuses reading the files of some names at any depth below some
// folders. It covers the files that exist at launch: one the action creates is
// its own, such as the .env a project generator writes and reads back.
type ReadDenyNames struct {
	Below []string
	// Names are basename globs.
	Names []string
}

func (n ReadDenyNames) normalized() ReadDenyNames {
	names := slices.Clone(n.Names)
	slices.Sort(names)
	return ReadDenyNames{Below: normalizePathList(n.Below), Names: slices.Compact(names)}
}

func (n ReadDenyNames) clone() ReadDenyNames {
	return ReadDenyNames{Below: slices.Clone(n.Below), Names: slices.Clone(n.Names)}
}

// addReadDenyNames follows every rule that reopens a folder for reading, since
// an open folder does not open these files. Only an approval of the file does.
func addReadDenyNames(rules *FilesystemRules, c Confinement) error {
	below := outermost(resolveEach(c.ReadDenyNames.Below))
	var denied []fsMatch
	for _, name := range c.ReadDenyNames.Names {
		pattern, err := protectedpath.GlobRegex(name)
		if err != nil {
			return err
		}
		for _, root := range below {
			denied = append(denied, fsMatch{subpath: root, regex: pattern, files: true, layer: FloorReadConfigured})
		}
	}
	if len(denied) == 0 {
		return nil
	}
	var approved []fsMatch
	for _, match := range approvedReads(c) {
		// The approval lifts the name, not another floor over the same path.
		if underAny(matchPath(match), below) && rules.Verdict(AccessRead, matchPath(match)).Allowed {
			approved = append(approved, match)
		}
	}
	rules.add(fsRule{op: opRead, matches: denied})
	rules.add(fsRule{op: opRead, allow: true, matches: approved})
	return nil
}

func approvedReads(c Confinement) []fsMatch {
	out := literalMatches(resolveEach(c.GrantedPaths.ReadFiles), "")
	for _, grant := range slices.Concat(c.ProtectedReadGrants, c.ProtectedWriteGrants) {
		if grant.Subtree {
			out = append(out, fsMatch{subpath: grant.ResolvedPath})
		} else {
			out = append(out, fsMatch{literal: grant.ResolvedPath})
		}
	}
	return out
}

// outermost drops folders inside another listed folder.
func outermost(paths []string) []string {
	return slices.DeleteFunc(slices.Clone(paths), func(path string) bool {
		return strictlyUnderAny(path, paths)
	})
}

func existsAsOther(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && !info.Mode().IsRegular()
}

// withNamedFiles replaces each filter by name with the paths it covers now, and
// returns the files among them no approval opens. The search has no limit; when
// it can't finish, the action does not start.
func (r FilesystemRules) withNamedFiles() (FilesystemRules, []string, error) {
	out := r
	out.rules = slices.Clone(r.rules)
	var closed []string
	for i, rule := range out.rules {
		names := map[string][]*regexp.Regexp{}
		for _, m := range rule.matches {
			if m.files {
				names[m.subpath] = append(names[m.subpath], r.patterns[m.regex])
			}
		}
		if len(names) == 0 {
			continue
		}
		matches := slices.DeleteFunc(slices.Clone(rule.matches), func(m fsMatch) bool { return m.files })
		for _, root := range slices.Sorted(maps.Keys(names)) {
			files, unlistable, err := filesNamed(root, names[root])
			if err != nil {
				return r, nil, fmt.Errorf("confine: find protected files: %w", err)
			}
			matches = append(matches, literalMatches(files, FloorReadConfigured)...)
			matches = append(matches, subpathMatches(unlistable, FloorReadConfigured)...)
			closed = append(closed, files...)
		}
		out.rules[i].matches = matches
	}
	closed = slices.DeleteFunc(closed, func(path string) bool { return out.Verdict(AccessRead, path).Allowed })
	slices.Sort(closed)
	return out, closed, nil
}

// filesNamed lists the regular files below root that a pattern names, and the
// folders it may not list: files in them can still be opened by name.
func filesNamed(root string, patterns []*regexp.Regexp) (files, unlistable []string, err error) {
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
			unlistable = append(unlistable, dir)
			continue
		case err != nil:
			return nil, nil, fmt.Errorf("list %s: %w", dir, err)
		}
		for _, entry := range entries {
			path := filepath.Join(dir, entry.Name())
			named := func(pattern *regexp.Regexp) bool { return pattern.MatchString(path) }
			switch {
			case entry.IsDir():
				pending = append(pending, path)
			case entry.Type().IsRegular() && slices.ContainsFunc(patterns, named):
				files = append(files, path)
			}
		}
	}
	return files, unlistable, nil
}
