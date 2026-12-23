package projectadmin

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/repochange"
	sessioncheckpoint "github.com/lycaon/lycaon/internal/session/checkpoint"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
)

// releaseUnattachedSourceRoots gives up per-root source state for candidates
// no project attaches any more. Call it after the registry write, so the
// attachment picture excludes what was just removed. Source snapshots and scan
// demand for a root another project still holds are left alone.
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
	attached, err := s.rootStillAttached(ctx, path)
	if err != nil || attached {
		return err
	}
	if err := s.ScanCadence.RetireRoot(ctx, path, s.rootStillAttached); err != nil {
		return err
	}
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
	held, err := s.attachedRootPaths(ctx)
	_, attached := held[root]
	return attached, err
}

// attachedRootPaths is every canonical root some project still holds.
func (s *Roots) attachedRootPaths(ctx context.Context) (map[string]struct{}, error) {
	projects, err := s.Registry.List(ctx)
	if err != nil {
		return nil, err
	}
	held := make(map[string]struct{}, len(projects))
	for i := range projects {
		for _, path := range rootPathsOf(&projects[i]) {
			held[filepath.Clean(path)] = struct{}{}
		}
	}
	return held, nil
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
	if err := s.Checkpoints.DropRootCheckpoints(ctx, projectID, enginepaths.ProjectKey(root)); err != nil {
		return err
	}
	unlock, err := project.LockAttachmentPaths(ctx, root)
	if err != nil {
		return err
	}
	defer unlock()
	held, err := s.attachedRootPaths(ctx)
	if err != nil {
		return err
	}
	if _, attached := held[filepath.Clean(root)]; attached {
		return nil
	}
	return sessioncheckpoint.RemoveProjectCheckpoints(s.DataDir, root)
}
