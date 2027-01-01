package projectroot

import (
	"path/filepath"
	"strings"
)

// WorkerBranchRelative maps root-qualified paths into the isolated branch layout.
func WorkerBranchRelative(roots []RootRef, activeRootID, modelPath string) (branchRel, displayPath string, err error) {
	abs, root, err := ResolveAbs(roots, activeRootID, modelPath)
	if err != nil {
		return "", "", err
	}
	displayPath = Qualify(roots, activeRootID, root, abs)
	scopeRel := ScopeRel(root, abs)
	if len(roots) == 1 {
		return scopeRel, displayPath, nil
	}
	dir, err := BranchDirForID(root.ID)
	if err != nil {
		return "", "", err
	}
	return filepath.ToSlash(filepath.Join(dir, scopeRel)), displayPath, nil
}

// BranchDisplayPath is the display spelling of a branch-relative path. Branch
// metadata belongs to no folder and keeps its own path.
func BranchDisplayPath(roots []RootRef, activeRootID, branchRel string) string {
	rel := filepath.ToSlash(filepath.Clean(branchRel))
	if len(roots) == 1 {
		return DisplayPath(roots, activeRootID, roots[0].ID, rel)
	}
	root, ok := RootForBranchRel(roots, rel)
	if !ok {
		return rel
	}
	_, within, _ := strings.Cut(rel, "/")
	return DisplayPath(roots, activeRootID, root.ID, within)
}

// BranchTargetDirs maps each root ID to its directory inside branchRoot.
// A single-root branch fills branchRoot; a multi-root branch gives each root
// its own subdirectory and leaves no project root at the container itself.
func BranchTargetDirs(branchRoot string, rootIDs []string) (map[string]string, error) {
	targets := make(map[string]string, len(rootIDs))
	if len(rootIDs) == 1 {
		targets[rootIDs[0]] = branchRoot
		return targets, nil
	}
	for _, id := range rootIDs {
		dir, err := BranchDirForID(id)
		if err != nil {
			return nil, err
		}
		targets[id] = filepath.Join(branchRoot, dir)
	}
	return targets, nil
}

// BranchRootPaths returns the directories that belong to branchRoot in source
// order. It shares the single layout rule with BranchTargetDirs so write
// confinement, comparison, and removal judge the same directories.
func BranchRootPaths(branchRoot string, roots []RootRef) ([]string, error) {
	if len(roots) <= 1 {
		return []string{branchRoot}, nil
	}
	ids := make([]string, len(roots))
	for i, r := range roots {
		ids[i] = r.ID
	}
	targets, err := BranchTargetDirs(branchRoot, ids)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(roots))
	for _, r := range roots {
		out = append(out, targets[r.ID])
	}
	return out, nil
}

// ActiveBranchRoot returns the directory that the active root has inside branchRoot.
func ActiveBranchRoot(branchRoot string, roots []RootRef, activeRootID string) (string, error) {
	active, err := ActiveRoot(roots, activeRootID)
	if err != nil {
		return "", err
	}
	ids := make([]string, len(roots))
	for i, r := range roots {
		ids[i] = r.ID
	}
	targets, err := BranchTargetDirs(branchRoot, ids)
	return targets[active.ID], err
}

// RootForBranchRel identifies the attached root whose isolated branch directory
// prefixes a worker-branch-relative path, replacing display-string round trips
// as the structural check that a branch location belongs to the layout.
func RootForBranchRel(roots []RootRef, branchRel string) (RootRef, bool) {
	dir, _, _ := strings.Cut(filepath.ToSlash(filepath.Clean(branchRel)), "/")
	if dir == "" || dir == "." || dir == ".." {
		return RootRef{}, false
	}
	for _, root := range roots {
		if branchDir, err := BranchDirForID(root.ID); err == nil && branchDir == dir {
			return root, true
		}
	}
	return RootRef{}, false
}
