package projectadmin

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/repochange"
	sessioncheckpoint "github.com/lycaon/lycaon/internal/session/checkpoint"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
)

// releaseUnattachedSourceRoots gives up the source state that no project needs
// any more. Call it after the registry write, so the attachment picture excludes
// what was just removed.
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
	if !project.PathAttached(projects, path) {
		err = s.releaseSourcePath(ctx, path)
	}
	return errors.Join(err, s.ScanCadence.RetireRoot(ctx, path, s.rootStillAttached))
}

// releaseSourcePath closes what is kept by path. Another path to the same folder
// has its own watch, catalog and snapshots.
func (s *Roots) releaseSourcePath(ctx context.Context, path string) error {
	// Releasing the stores first waits out any catalog call that opened the
	// watch while the root was attached; closing the watch then covers it.
	releaseErr := sourcecatalog.Process().Trees.ReleaseTreeRoot(ctx, path)
	repochange.ReleaseRoot(path)
	if releaseErr != nil {
		return releaseErr
	}
	if s.sourceWorkspace.SourceLedger == nil || s.sourceWorkspace.SourceLedger.Snapshots == nil {
		return nil
	}
	return s.sourceWorkspace.SourceLedger.Snapshots.ReleaseRoots(ctx, []sourcesnapshot.Root{{Path: path}})
}

func (s *Roots) rootStillAttached(ctx context.Context, root string) (bool, error) {
	projects, err := s.Registry.List(ctx)
	if err != nil {
		return false, err
	}
	return mayBeAttached(ctx, projects, root)
}

// mayBeAttached is false only when no root of projects names the folder. A root
// that cannot be resolved might, so the folder's state is kept.
func mayBeAttached(ctx context.Context, projects []project.Project, root string) (bool, error) {
	attached, err := project.RootAttached(projects, root)
	if errors.Is(err, project.ErrRootUnresolved) {
		slog.WarnContext(ctx, "keep the state of a detached folder that another root may name", "path", root, "err", err)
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
	if kept, err := mayBeAttached(ctx, own, root); err != nil || kept {
		return err
	}
	if err := s.Checkpoints.DropRootCheckpoints(ctx, projectID, enginepaths.ProjectKey(root)); err != nil {
		return err
	}
	if kept, err := mayBeAttached(ctx, projects, root); err != nil || kept {
		return err
	}
	return sessioncheckpoint.RemoveProjectCheckpoints(s.DataDir, root)
}
