package tools

import (
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcescope"
)

// SourceBranch is the line of source history this call's writes record against.
func (tc ToolContext) SourceBranch(rootID string) (sourcebranch.ID, error) {
	if rootID != "" && rootID == tc.Source.OutsideRoot.ID {
		return sourcebranch.Trunk, nil
	}
	branch, err := sourcebranch.FromKindAndJob(tc.Source.SourceWorkspaceKind, tc.Identity.WorkerJobID)
	if err == nil && !branch.IsWorker() {
		return tc.ProjectBranch(rootID), nil
	}
	return branch, err
}

// ProjectBranch names the project checkout the chat works in for one root. A
// worker's own copy lands in that checkout, so its activity is shown there.
func (tc ToolContext) ProjectBranch(rootID string) sourcebranch.ID {
	if rootID != "" && rootID == tc.Source.OutsideRoot.ID {
		return sourcebranch.Trunk
	}
	if branch, ok := tc.Source.ProjectRootBranches[rootID]; ok {
		return branch
	}
	return tc.Source.ProjectSourceBranch
}

// SourceLocation maps a touched path to the project root and root-relative path
// source history records. Absolute paths in a worker branch map back to the root
// the branch mirrors; other absolute paths are outside that branch.
func (tc ToolContext) SourceLocation(path string) (projectroot.RootRef, string, bool) {
	if branch := strings.TrimSpace(tc.Source.WorkerBranchRoot); branch != "" && filepath.IsAbs(path) {
		rel, ok := branchRel(branch, path)
		if !ok {
			return projectroot.RootRef{}, "", false
		}
		return branchSourceLocation(tc.Source.Roots, rel)
	}
	abs, root, err := projectroot.ResolveAbs(tc.Source.Roots, tc.Source.ActiveRootID, path)
	if err != nil || root.ID == "" || root.External {
		return projectroot.RootRef{}, "", false
	}
	return root, projectroot.ScopeRel(root, abs), true
}

// RecordedLocation maps a touched path to where source history records it: an
// attached root, or the outside namespace for any other host path.
func (tc ToolContext) RecordedLocation(path string) (projectroot.RootRef, string, bool) {
	if root, rel, ok := tc.SourceLocation(path); ok {
		return root, rel, true
	}
	return tc.outsideLocation(path)
}

// OutsideRecordingPolicy constructs the single host recording decision for
// outside paths using this invocation's scratch and context roots.
func (tc ToolContext) OutsideRecordingPolicy() sourcescope.OutsideRecordingPolicy {
	return sourcescope.NewOutsideRecordingPolicy(sourcescope.OutsideRecordingInputs{
		SessionScratch:   tc.Host.SessionScratchDir,
		UnrecordedExtras: tc.contextUnrecordedRoots(),
	})
}

// RecordedWriteLocation maps an authorized write destination to where source
// history records it: an attached root or any outside path allowed by the
// single location-independent OutsideRecordingPolicy.
func (tc ToolContext) RecordedWriteLocation(path string) (projectroot.RootRef, string, bool) {
	if root, rel, ok := tc.SourceLocation(path); ok {
		return root, rel, true
	}
	if tc.Source.OutsideRoot.ID == "" {
		return projectroot.RootRef{}, "", false
	}
	decision := tc.OutsideRecordingPolicy().Decide(path)
	if !decision.Allowed {
		return projectroot.RootRef{}, "", false
	}
	rel, ok := projectroot.OutsideRel(decision.Canonical)
	if !ok {
		return projectroot.RootRef{}, "", false
	}
	return tc.Source.OutsideRoot, rel, true
}

func (tc ToolContext) contextUnrecordedRoots() []string {
	roots := []string{tc.Source.WorkerBranchRoot, tc.Host.SessionOutputDir, tc.Host.HostDataDir}
	if tc.Host.SessionScratchDir != "" {
		roots = append(roots, enginepaths.ProgramTempUnder(tc.Host.SessionScratchDir))
	}
	for _, root := range tc.Source.Roots {
		if !root.External {
			roots = append(roots, root.Path)
		}
	}
	return roots
}

// InSessionScratch reports whether path lies in this session's own scratch.
func (tc ToolContext) InSessionScratch(path string) bool {
	return confine.WithinSessionDirectory(path, tc.Host.SessionScratchDir)
}

func (tc ToolContext) outsideLocation(path string) (projectroot.RootRef, string, bool) {
	if tc.Source.OutsideRoot.ID == "" || !filepath.IsAbs(path) {
		return projectroot.RootRef{}, "", false
	}
	abs := fspath.CanonicalPath(path)
	if abs == "" {
		abs = filepath.Clean(path)
	}
	// Session scratch lies inside the host's state, which is otherwise unrecorded.
	scratch := tc.InSessionScratch(abs)
	for _, root := range tc.unrecordedRoots() {
		if root == "" || scratch && confine.PathAtOrUnder(fspath.CanonicalPath(tc.Host.SessionScratchDir), fspath.CanonicalPath(root)) {
			continue
		}
		if confine.PathAtOrUnder(abs, fspath.CanonicalPath(root)) {
			return projectroot.RootRef{}, "", false
		}
	}
	rel, ok := projectroot.OutsideRel(abs)
	if !ok {
		return projectroot.RootRef{}, "", false
	}
	return tc.Source.OutsideRoot, rel, true
}

// unrecordedRoots are the folders whose paths never enter the outside
// namespace: the project's own trees, program temp and the host's state.
func (tc ToolContext) unrecordedRoots() []string {
	return append(confine.UnrecordedRoots(), tc.contextUnrecordedRoots()...)
}

// branchRel accepts the branch root as configured or canonicalized, since
// the sandbox boundary returns symlink-resolved paths.
func branchRel(branch, abs string) (string, bool) {
	abs = filepath.Clean(abs)
	candidates := []string{filepath.Clean(branch)}
	if canonical, err := filepath.EvalSymlinks(branch); err == nil && canonical != candidates[0] {
		candidates = append(candidates, canonical)
	}
	for _, candidate := range candidates {
		rel, err := filepath.Rel(candidate, abs)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		return filepath.ToSlash(rel), true
	}
	return "", false
}

// branchSourceLocation inverts the branch layout: one root fills the branch,
// several roots each own the directory BranchDirForID names.
func branchSourceLocation(roots []projectroot.RootRef, rel string) (projectroot.RootRef, string, bool) {
	switch len(roots) {
	case 0:
		return projectroot.RootRef{}, "", false
	case 1:
		if roots[0].ID == "" {
			return projectroot.RootRef{}, "", false
		}
		return roots[0], rel, true
	}
	dir, rest, _ := strings.Cut(rel, "/")
	for _, root := range roots {
		if rootDir, err := projectroot.BranchDirForID(root.ID); err == nil && rootDir == dir {
			if rest == "" {
				rest = "."
			}
			return root, rest, true
		}
	}
	return projectroot.RootRef{}, "", false
}
