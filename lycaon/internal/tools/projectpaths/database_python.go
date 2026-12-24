package projectpaths

import (
	"context"
	"errors"
	"io/fs"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/tools"
)

// importFolder is the folder a Python program imports its own modules from.
// The session scratch folder has no root ID and no branch.
type importFolder struct {
	dir    string
	rootID string
	branch sourcebranch.ID
}

var errNoImportFolder = errors.New("no readable folder to import from")

func workspaceImportFolder(tc tools.ToolContext) (importFolder, error) {
	if !hasProjectFolder(tc) {
		dir := strings.TrimSpace(tc.Host.SessionScratchDir)
		if dir == "" || confine.PathObservationRestricted(dir) {
			return importFolder{}, errNoImportFolder
		}
		return importFolder{dir: dir}, nil
	}
	if len(tc.Source.Roots) == 0 {
		// A truly rootless session mounts an empty in-memory workspace in
		// Portable Python, so no project file can shadow stdlib imports.
		return ctx.Err() == nil
	}
	active, err := projectroot.ActiveRoot(tc.Source.Roots, tc.Source.ActiveRootID)
	if err != nil {
		return importFolder{}, err
	}
	if active.Outside || active.Path == "" || confine.PathObservationRestricted(active.Path) {
		return importFolder{}, errNoImportFolder
	}
	dir, err := tools.CallerRootDir(tc, active)
	if err != nil {
		return importFolder{}, err
	}
	if confine.PathObservationRestricted(dir) {
		return importFolder{}, errNoImportFolder
	}
	branch, err := tc.SourceBranch(active.ID)
	return importFolder{dir: dir, rootID: active.ID, branch: branch}, err
}

// WorkspaceImportAvailable inspects only exact import candidates. The same
// branch, actor and directory resolution applies to teaching and invocation.
func WorkspaceImportAvailable(ctx context.Context, tc tools.ToolContext, b *sandbox.Boundary) bool {
	if !b.DatabasePythonAllowed(ctx, tc.Identity.SessionID, tc.ProfileID()) {
		return false
	}
	folder, err := workspaceImportFolder(tc)
	if err != nil {
		return false
	}
	docs, canReadEditor := tools.ProjectDocuments(tc)
	candidates := pythonruntime.WorkspaceImportCandidates()
	for _, name := range candidates {
		if ctx.Err() != nil || b.AssertReadGlobs(ctx, name, tc.ProfileID()) != nil {
			return false
		}
		if canReadEditor && folder.rootID != "" {
			if err := docs.VisitUnsavedDocuments(ctx, tc.Identity.ProjectID, folder.branch, folder.rootID, name, true, func(tools.EditorDocumentState) error {
				return errors.New("module is shadowed")
			}); err != nil {
				return false
			}
		}
	}
	if ctx.Err() != nil {
		return false
	}
	root, err := fseffect.OpenReadRoot(folder.dir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	for _, name := range candidates {
		_, err := root.Stat(name, false, func(actual string) error { return b.AssertReachedReadScope(ctx, folder.dir, name, actual, tc.ProfileID()) })
		if !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	return ctx.Err() == nil
}
