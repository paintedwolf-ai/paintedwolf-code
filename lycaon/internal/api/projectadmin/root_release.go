package projectadmin

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/repochange"
	sessioncheckpoint "github.com/lycaon/lycaon/internal/session/checkpoint"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
)

// releaseUnattachedSourceRoots gives up per-root source state for candidates
// no project attaches any more. Call it after the registry write, so the
// attachment picture excludes what was just removed.
func (s *Roots) releaseUnattachedSourceRoots(ctx context.Context, candidates []string) {
	for _, candidate := range candidates {
		path := filepath.Clean(strings.TrimSpace(candidate))
		if path == "." {
			continue
		}
		if err := s.releaseUnattachedSourceRoot(ctx, path); err != nil {
			slog.WarnContext(ctx, "release unattached source root", "err", err)
		}
	}
}

func (s *Roots) releaseUnattachedSourceRoot(ctx context.Context, path string) error {
	unlock, err := project.LockAttachmentPaths(ctx, path)
	if err != nil {
		return err
	}
	defer unlock()
	projects, err := s.Registry.List(ctx)
	if err != nil {
		return err
	}
	// Scans belong to the folder. Stores, watch and snapshots are kept by the
	// stored path, so another path to the same folder holds its own.
	retireErr := s.ScanCadence.RetireRoot(ctx, path, s.rootStillAttached)
	if project.HasPath(projects, path) {
		return retireErr
	}
	// Releasing the stores first waits out any catalog call that opened the
	// watch while the root was attached; closing the watch then covers it.
	releaseErr := sourcecatalog.Process().Trees.ReleaseTreeRoot(ctx, path)
	repochange.ReleaseRoot(path)
	if releaseErr != nil || s.sourceWorkspace.SourceLedger == nil || s.sourceWorkspace.SourceLedger.Snapshots == nil {
		return errors.Join(retireErr, releaseErr)
	}
	return errors.Join(retireErr, s.sourceWorkspace.SourceLedger.Snapshots.ReleaseRoots(ctx, []sourcesnapshot.Root{{Path: path}}))
}

// rootStillAttached keeps the scans of a folder while an unresolved root may
// name it. Startup asks too, and must not stop for a root that is away.
func (s *Roots) rootStillAttached(ctx context.Context, root string) (bool, error) {
	attached, err := project.RootAttached(ctx, s.Registry, root)
	if errors.Is(err, project.ErrFolderUnknown) {
		slog.WarnContext(ctx, "scan demand kept: a project root cannot be resolved", "path", root, "err", err)
		return true, nil
	}
	return attached, err
}

func rootPathsOf(p *project.Project) []string {
	if p == nil {
		return nil
	}
	out := make([]string, 0, len(p.Roots))
	for _, root := range p.Roots {
		if path := strings.TrimSpace(root.Path); path != "" {
			out = append(out, path)
		}
	}
	return out
}

// RootCheckpoints drops the checkpoint references a detached root owned.
type RootCheckpoints interface {
	DropRootCheckpoints(ctx context.Context, projectID, root string) error
}

// removeRootCheckpoints drops what a detached root saved: the project's
// references once it has the folder under no other root, and the files once no
// project has it.
func (s *Roots) removeRootCheckpoints(ctx context.Context, projectID, root string) error {
	unlock, err := project.LockAttachmentPaths(ctx, root)
	if err != nil {
		return err
	}
	defer unlock()
	projects, err := s.Registry.List(ctx)
	if err != nil {
		return err
	}
	own := slices.DeleteFunc(slices.Clone(projects), func(p project.Project) bool { return p.ID != projectID })
	if attached, err := project.HasFolder(own, root); err != nil || attached {
		return err
	}
	// A link still names its folder while the disk behind it is away.
	if folder, resolved := fspath.CanonicalPathOrMissing(root); resolved {
		root = folder
	}
	if err := s.Checkpoints.DropRootCheckpoints(ctx, projectID, enginepaths.ProjectKey(root)); err != nil {
		return err
	}
	if attached, err := project.HasFolder(projects, root); err != nil || attached {
		return err
	}
	return sessioncheckpoint.RemoveProjectCheckpoints(s.DataDir, root)
}
