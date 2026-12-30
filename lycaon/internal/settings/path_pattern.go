package settings

import (
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// PathPatternCovers reports whether a pattern written in a project's rules or
// workflows covers target, a path in the folder root or an absolute one.
//
// Only the bare spellings `*` and `**` cover every path. `./*` covers direct
// children of root, and `./**` covers everything below root. A path covers
// itself and everything below it, and a glob covers the paths it matches. Both
// are read from root unless they are absolute. A pattern without a slash also
// covers files and folders of that name at any depth inside root.
func PathPatternCovers(root, pattern, target string) bool {
	if strings.TrimSpace(pattern) == "" || strings.TrimSpace(target) == "" {
		return false
	}
	var folders []projectroot.RootRef
	if root != "" {
		folders = []projectroot.RootRef{{ID: projectroot.SingleRootID, Path: root}}
	}
	rule := PathRuleEverywhere(pattern, folders)
	if rule.Covers(placeForRootTarget(root, target)) {
		return true
	}
	// Folders and files may be spelled through links.
	canonRoot := fspath.CanonicalPath(root)
	absTarget := target
	if !filepath.IsAbs(absTarget) && root != "" {
		absTarget = filepath.Join(root, absTarget)
	}
	canonTarget := fspath.CanonicalPath(absTarget)
	if canonRoot == root && canonTarget == absTarget {
		return false
	}
	var canonFolders []projectroot.RootRef
	if canonRoot != "" {
		canonFolders = []projectroot.RootRef{{ID: projectroot.SingleRootID, Path: canonRoot}}
	}
	return PathRuleEverywhere(pattern, canonFolders).Covers(placeForRootTarget(canonRoot, canonTarget))
}

func placeForRootTarget(root, target string) projectroot.Place {
	if root == "" {
		if filepath.IsAbs(target) {
			return projectroot.Place{Abs: filepath.ToSlash(filepath.Clean(target))}
		}
		return projectroot.Place{Rel: filepath.ToSlash(filepath.Clean(target))}
	}
	folder := projectroot.RootRef{ID: projectroot.SingleRootID, Path: root}
	abs := target
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(root, target)
	}
	abs = filepath.Clean(abs)
	if rel, err := filepath.Rel(root, abs); err == nil && filepath.IsLocal(rel) {
		return projectroot.Place{
			Root: folder,
			Rel:  filepath.ToSlash(rel),
			Abs:  filepath.ToSlash(abs),
		}
	}
	return projectroot.Place{Abs: filepath.ToSlash(abs)}
}
