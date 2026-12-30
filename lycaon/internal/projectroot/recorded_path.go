package projectroot

import (
	"path/filepath"
	"slices"
	"strings"
)

// UnionPaths reports each recorded filename once. Leading and trailing
// whitespace can distinguish two files in the same folder.
func UnionPaths(groups ...[]string) []string {
	paths := slices.Concat(groups...)
	slices.Sort(paths)
	paths = slices.Compact(paths)
	if len(paths) > 0 && paths[0] == "" {
		paths = paths[1:]
	}
	return paths
}

// DisplayMergedFiles names the entries a merge changed. A link installed at
// one of these paths must not redirect the notice to its destination.
func DisplayMergedFiles(roots []RootRef, paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		if root, rel, err := rootForAbsolute(roots, path); filepath.IsAbs(path) && err == nil {
			path = rel
			if len(roots) > 1 {
				path = filepath.Join(root.Label, rel)
			}
		}
		out = append(out, filepath.ToSlash(path))
	}
	return out
}

// BindRecordedPath resolves a path another component recorded to the one root
// that holds it. An absolute path binds to its most specific root and an
// @label path to that root. A plain relative path names no root: bare is true,
// rel is its clean form, "." for the folder itself, and the caller knows whose
// it is. A path that escapes or is ambiguous returns nothing, and so does an
// absolute or @label path that names a root itself.
func BindRecordedPath(roots []RootRef, raw string) (rootID, rel string, bare bool) {
	if raw == "" {
		return "", "", false
	}
	if !strings.HasPrefix(raw, "@") {
		return BindUnlabeledPath(roots, raw)
	}
	root, rel, ok := ParseBaselinePath(roots, raw)
	if !ok || !namesFile(root.ID, rel) {
		return "", "", false
	}
	return root.ID, rel, false
}

// BindUnlabeledPath is BindRecordedPath for a component that writes no labels,
// such as a scanner: a leading @ is part of the file's name.
func BindUnlabeledPath(roots []RootRef, raw string) (rootID, rel string, bare bool) {
	if raw == "" || strings.Contains(raw, "\x00") {
		return "", "", false
	}
	if filepath.IsAbs(raw) {
		root, rel, ok := MatchRoot(roots, raw)
		if !ok || !namesFile(root.ID, rel) || sharesDepth(roots, root.ID, raw, rel) {
			return "", "", false
		}
		return root.ID, rel, false
	}
	clean := filepath.ToSlash(filepath.Clean(raw))
	if !baselineRelSafe(clean) {
		return "", "", false
	}
	return "", clean, true
}

// BindWorkerPath binds a path a worker recorded to the root that holds it. A
// plain relative path is in the folder of the worker's task, and keeps its name
// without a root when no folder is recorded for the task or roots lacks it.
func BindWorkerPath(roots []RootRef, taskRootID, raw string) (rootID, rel string) {
	rootID, rel, bare := BindRecordedPath(roots, raw)
	if !bare {
		return rootID, rel
	}
	taskRootID = strings.TrimSpace(taskRootID)
	if _, ok := RootRefByID(roots, taskRootID); len(roots) > 0 && !ok {
		return "", rel
	}
	return taskRootID, rel
}

// WorkerPathInReach reports whether a path a worker recorded is in one of the
// folders in reach. taskRootID is empty when the task or its folder is no longer
// recorded; nothing then says that a plain path is out of reach.
func WorkerPathInReach(roots []RootRef, reach map[string]bool, taskRootID, raw string) bool {
	if _, _, bare := BindRecordedPath(roots, raw); bare && strings.TrimSpace(taskRootID) == "" {
		return true
	}
	rootID, _ := BindWorkerPath(roots, taskRootID, raw)
	return reach[rootID]
}

// AttachedRootIDs names the project folders among roots.
func AttachedRootIDs(roots []RootRef) map[string]bool {
	attached := make(map[string]bool, len(roots))
	for _, root := range roots {
		if id := strings.TrimSpace(root.ID); !root.Outside && id != "" {
			attached[id] = true
		}
	}
	return attached
}

func namesFile(rootID, rel string) bool {
	return strings.TrimSpace(rootID) != "" && rel != "" && rel != "."
}

// sharesDepth reports whether a second root holds abs exactly as deep as rootID.
func sharesDepth(roots []RootRef, rootID, abs, rel string) bool {
	return slices.ContainsFunc(roots, func(other RootRef) bool {
		if other.ID == rootID {
			return false
		}
		_, otherRel, ok := MatchRoot([]RootRef{other}, abs)
		return ok && len(otherRel) == len(rel)
	})
}
