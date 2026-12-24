package projectremoval

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// ManagedFiles binds cleanup to an operation marker inside the original managed directory.
// The moved directory remains operation-owned even if deleting its leaves is interrupted.
type ManagedFiles struct{ DataDir string }

func (m ManagedFiles) paths(projectID, operationID string) (string, string, error) {
	if _, err := uuid.Parse(operationID); err != nil || !filepath.IsLocal(projectID) || filepath.Base(projectID) != projectID || projectID == "." {
		return "", "", fmt.Errorf("invalid managed removal identity")
	}
	original := project.HostDataDir(m.DataDir, projectID)
	if original == "" {
		return "", "", fmt.Errorf("managed project directory unavailable")
	}
	// A sibling on the same filesystem makes the rename atomic.
	staged := filepath.Join(filepath.Dir(filepath.Dir(original)), "pending-project-removals", operationID)
	return original, staged, nil
}

func (m ManagedFiles) Prepare(ctx context.Context, projectID, operationID string) error {
	original, _, err := m.paths(projectID, operationID)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	base := filepath.Dir(filepath.Dir(original))
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	original, err = filepath.Rel(base, original)
	if err != nil {
		return err
	}
	lock := bloblifecycle.ForDevice(base)
	lock.Lock()
	defer lock.Unlock()
	info, err := root.Lstat(original)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("managed project storage is not a directory")
	}
	dir, err := root.OpenRoot(original)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	f, err := dir.OpenFile(".removal-"+operationID, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	parent, err := dir.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(parent.Sync(), parent.Close())
}

// Remove deletes a deleted project's managed tree and draft workspace. It returns
// retained when the source no longer identifies the original project tree.
func (m ManagedFiles) Remove(ctx context.Context, projectID, operationID string, projectDeleted bool) (wire.ManagedFilesState, error) {
	original, staged, err := m.paths(projectID, operationID)
	if err != nil {
		return wire.ManagedFilesStatePending, err
	}
	if err := ctx.Err(); err != nil {
		return wire.ManagedFilesStatePending, err
	}
	base := filepath.Dir(filepath.Dir(original))
	root, err := os.OpenRoot(base)
	if err != nil {
		return wire.ManagedFilesStatePending, err
	}
	defer func() { _ = root.Close() }()
	original, err = filepath.Rel(base, original)
	if err != nil {
		return wire.ManagedFilesStatePending, err
	}
	staged, err = filepath.Rel(base, staged)
	if err != nil {
		return wire.ManagedFilesStatePending, err
	}
	draft, err := filepath.Rel(base, enginepaths.DraftWorkspaceUnder(base, projectID))
	if err != nil {
		return wire.ManagedFilesStatePending, err
	}
	lock := bloblifecycle.ForDevice(base)
	lock.Lock()
	defer lock.Unlock()
	state, err := removeManagedTree(root, original, staged, operationID, projectDeleted)
	if err != nil || !projectDeleted {
		return state, err
	}
	if err := root.RemoveAll(draft); err != nil {
		return wire.ManagedFilesStatePending, err
	}
	return state, nil
}

func removeManagedTree(root *os.Root, original, staged, operationID string, projectDeleted bool) (wire.ManagedFilesState, error) {
	if _, err := root.Lstat(staged); errors.Is(err, os.ErrNotExist) {
		if !projectDeleted {
			return wire.ManagedFilesStateRetained, nil
		}
		info, err := root.Lstat(original)
		if errors.Is(err, os.ErrNotExist) {
			return wire.ManagedFilesStateRemoved, nil
		}
		if err != nil {
			return wire.ManagedFilesStatePending, err
		}
		if !info.IsDir() {
			return wire.ManagedFilesStateRetained, nil
		}
		marker, err := root.Lstat(filepath.Join(original, ".removal-"+operationID))
		if errors.Is(err, os.ErrNotExist) {
			return wire.ManagedFilesStateRetained, nil
		}
		if err != nil {
			return wire.ManagedFilesStatePending, err
		}
		if !marker.Mode().IsRegular() {
			return wire.ManagedFilesStateRetained, nil
		}
		if err := root.MkdirAll(filepath.Dir(staged), 0700); err != nil {
			return wire.ManagedFilesStatePending, err
		}
		if err := root.Rename(original, staged); err != nil {
			return wire.ManagedFilesStatePending, err
		}
	} else if err != nil {
		return wire.ManagedFilesStatePending, err
	}
	if err := root.RemoveAll(staged); err != nil {
		return wire.ManagedFilesStatePending, err
	}
	return wire.ManagedFilesStateRemoved, nil
}
