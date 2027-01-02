package projectadmin

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/repochange"
	sessioncheckpoint "github.com/lycaon/lycaon/internal/session/checkpoint"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
)

// StatusWatchRootAttached reports whether any attached project root uses
// watchRoot as its Git status watch directory.
func StatusWatchRootAttached(projects []project.Project, watchRoot string) bool {
	want := gitrepo.CanonicalDir(watchRoot)
	if want == "" {
		return false
	}
	for i := range projects {
		for _, root := range projects[i].Roots {
			if git.StatusWatchRoot(root.Path) == want {
				return true
			}
		}
	}
	return false
}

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
	watchRoot := git.StatusWatchRoot(path)
	parentRepoWatch := watchRoot != "" && watchRoot != gitrepo.CanonicalDir(path)
	lockPaths := []string{path}
	if parentRepoWatch {
		lockPaths = append(lockPaths, watchRoot)
	}
	unlock, err := project.LockAttachmentPaths(ctx, lockPaths...)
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
	retireErr := s.ScanCadence.RetireRoot(ctx, path, s.rootAttached)
	if project.HasPath(projects, path) {
		return retireErr
	}
	// Releasing the stores first waits out any catalog call that opened the
	// watch while the root was attached; closing the watch then covers it.
	releaseErr := sourcecatalog.Process().Trees.ReleaseTreeRoot(ctx, path)
	repochange.ReleaseRoot(path)
	if parentRepoWatch && !project.HasPath(projects, watchRoot) && !StatusWatchRootAttached(projects, watchRoot) {
		repochange.ReleaseRoot(watchRoot)
	}
	if releaseErr != nil || s.sourceWorkspace.SourceLedger == nil || s.sourceWorkspace.SourceLedger.Snapshots == nil {
		return errors.Join(retireErr, releaseErr)
	}
	return errors.Join(retireErr, s.sourceWorkspace.SourceLedger.Snapshots.ReleaseRoots(ctx, []sourcesnapshot.Root{{Path: path}}))
}

func (s *Roots) rootAttached(ctx context.Context, root string) (bool, error) {
	return project.RootAttached(ctx, s.Registry, root)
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
	keys := sessioncheckpoint.RootKeys(root)
	for _, key := range keys {
		if err := s.Checkpoints.DropRootCheckpoints(ctx, projectID, key); err != nil {
			return err
		}
	}
	if attached, err := project.HasFolder(projects, root); err != nil || attached {
		return err
	}
	return sessioncheckpoint.RemoveRootCheckpoints(s.DataDir, keys)
}
