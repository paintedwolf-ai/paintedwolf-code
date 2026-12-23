package projectpaths

import (
	"context"
	"errors"
	"io/fs"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools"
)

// WorkspaceImportAvailable inspects only exact import candidates. The same
// branch, actor and directory resolution applies to teaching and invocation.
func WorkspaceImportAvailable(ctx context.Context, tc tools.ToolContext, b *sandbox.Boundary) bool {
	if !b.DatabasePythonAllowed(ctx, tc.Identity.SessionID, tc.ProfileID()) {
		return false
	}
	if len(tc.Source.Roots) == 0 {
		// A truly rootless session mounts an empty in-memory workspace in
		// Portable Python, so no project file can shadow stdlib imports.
		return ctx.Err() == nil
	}
	active, err := projectroot.ActiveRoot(tc.Source.Roots, tc.Source.ActiveRootID)
	if err != nil || active.Outside || active.Path == "" || confine.PathObservationRestricted(active.Path) {
		return false
	}
	dir, err := tools.CallerRootDir(tc, active)
	if err != nil || confine.PathObservationRestricted(dir) {
		return false
	}
	branch, err := tc.SourceBranch(active.ID)
	if err != nil {
		return false
	}
	docs, canReadEditor := tools.ProjectDocuments(tc)
	candidates := pythonruntime.WorkspaceImportCandidates()
	for _, name := range candidates {
		if ctx.Err() != nil || b.AssertReadGlobs(ctx, name, tc.ProfileID()) != nil {
			return false
		}
		if canReadEditor {
			if err := docs.VisitUnsavedDocuments(ctx, tc.Identity.ProjectID, branch, active.ID, name, true, func(tools.EditorDocumentState) error {
				return errors.New("module is shadowed")
			}); err != nil {
				return false
			}
		}
	}
	if ctx.Err() != nil {
		return false
	}
	root, err := fseffect.OpenReadRoot(dir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	for _, name := range candidates {
		_, err := root.Stat(name, false, func(actual string) error { return b.AssertReachedReadScope(ctx, dir, name, actual, tc.ProfileID()) })
		if !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	return ctx.Err() == nil
}
