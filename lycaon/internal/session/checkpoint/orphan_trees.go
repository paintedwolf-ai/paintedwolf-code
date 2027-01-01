package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/project"
)

// ReconcileRoots removes checkpoint trees for source roots that are
// no longer attached to any durable project. While a root cannot be resolved,
// any tree may be its own, and all stay.
func ReconcileRoots(ctx context.Context, stateRoot string, projects project.RootHolder) (int, error) {
	if strings.TrimSpace(stateRoot) == "" {
		return 0, fmt.Errorf("checkpoint reconciliation requires state root")
	}
	live := attachedTrees{keys: map[string]struct{}{}, roots: map[string]struct{}{}}
	var stored []string
	if err := projects.HoldRoots(ctx, func(paths []string) error {
		stored = paths
		return nil
	}); err != nil {
		return 0, err
	}
	// A disk can be slow to answer, so most roots are resolved before any is held.
	if !live.add(stored) {
		return 0, nil
	}
	root := enginepaths.SessionCheckpointsRootUnder(stateRoot)
	if orphans, err := live.orphans(root); err != nil || len(orphans) == 0 {
		return 0, err
	}
	aside, err := setOrphansAside(ctx, stateRoot, root, projects, live)
	errs := []error{err}
	var removed int
	for _, path := range aside {
		if err := bloblifecycle.RemoveTree(stateRoot, path); err != nil {
			errs = append(errs, fmt.Errorf("remove orphan checkpoint root %s: %w", path, err))
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}

// setOrphansAside renames the orphan trees while no root can be attached. A project
// that attaches one of these folders next starts a new tree.
func setOrphansAside(ctx context.Context, stateRoot, root string, projects project.RootHolder, live attachedTrees) ([]string, error) {
	folders := &bloblifecycle.ForDevice(stateRoot).Folders
	folders.Lock()
	defer folders.Unlock()
	var aside []string
	err := projects.HoldRoots(ctx, func(paths []string) error {
		if !live.add(paths) {
			return nil
		}
		orphans, err := live.orphans(root)
		if err != nil {
			return err
		}
		for _, name := range orphans {
			next := ".orphan-" + uuid.NewString()
			if err := fseffect.RenameNoReplace(root, name, next); err != nil {
				return err
			}
			aside = append(aside, filepath.Join(root, next))
		}
		return nil
	})
	return aside, err
}

// attachedTrees names the checkpoint trees of the roots it was given.
type attachedTrees struct{ keys, roots map[string]struct{} }

// add is false when a root cannot be resolved.
func (a attachedTrees) add(roots []string) bool {
	for _, dir := range roots {
		if _, known := a.roots[dir]; known || strings.TrimSpace(dir) == "" {
			continue
		}
		keys, resolved := RootKeys(dir)
		if !resolved {
			slog.Warn("orphan checkpoints kept: a project root cannot be resolved", "path", dir)
			return false
		}
		a.roots[dir] = struct{}{}
		for _, key := range keys {
			a.keys[key] = struct{}{}
		}
	}
	return true
}

func (a attachedTrees) orphans(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var names []string
	for _, entry := range entries {
		if _, attached := a.keys[entry.Name()]; !attached {
			names = append(names, entry.Name())
		}
	}
	return names, err
}
