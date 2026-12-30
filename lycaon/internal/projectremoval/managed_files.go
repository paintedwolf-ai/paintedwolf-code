package projectremoval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/project"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type ManagedFiles struct {
	DataDir  string
	Projects project.ProjectLister
}

type removalProof struct {
	ProjectID string `json:"project_id"`
	Data      string `json:"data"`
	Draft     string `json:"draft"`
}

func (m ManagedFiles) paths(projectID, operationID string) (string, string, error) {
	if _, err := uuid.Parse(operationID); err != nil || !filepath.IsLocal(projectID) || filepath.Base(projectID) != projectID || projectID == "." {
		return "", "", fmt.Errorf("invalid managed removal identity")
	}
	original := project.HostDataDir(m.DataDir, projectID)
	if original == "" {
		return "", "", fmt.Errorf("managed project directory unavailable")
	}
	staged := filepath.Join(filepath.Dir(filepath.Dir(original)), "pending-project-removals", operationID)
	return original, staged, nil
}

// Prepare records both identities outside the trees. A copied workspace must
// not inherit the authority to remove it, even if it copied every hidden file.
func (m ManagedFiles) Prepare(ctx context.Context, row *project.Project, operationID string) error {
	original, staged, err := m.paths(row.ID, operationID)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	base := filepath.Dir(filepath.Dir(original))
	lock := bloblifecycle.ForDevice(base)
	lock.Lock()
	defer lock.Unlock()
	proof := removalProof{ProjectID: row.ID}
	saved, err := project.TreeHasRoot(original, *row)
	if err != nil {
		return err
	}
	if !saved {
		proof.Data, err = managedIdentity(original)
		if err != nil {
			return err
		}
	}
	expected := enginepaths.DraftWorkspaceUnder(base, row.ID)
	if draft, err := project.DraftPromotionRoot(row); err == nil && project.SamePath(draft.Path, expected) {
		proof.Draft, err = managedIdentity(expected)
		if err != nil {
			return err
		}
	}
	data, err := json.Marshal(proof)
	if err != nil {
		return err
	}
	_, err = fseffect.CreateExclusive(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(staged + ".json"),
		Source:   bytes.NewReader(data),
		Mode:     0600,
		DirMode:  0700,
	})
	return err
}

func managedIdentity(name string) (string, error) {
	info, err := os.Lstat(name)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !info.IsDir()) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	id, err := fspath.EntryIdentity(name)
	if err != nil || !fspath.HasEntryGeneration(id) {
		return "", err
	}
	return id, nil
}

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
	draft := enginepaths.DraftWorkspaceUnder(base, projectID)
	unlock, err := project.LockAttachmentTrees(ctx, original, staged, draft, staged+"-draft")
	if err != nil {
		return wire.ManagedFilesStatePending, err
	}
	defer unlock()
	lock := bloblifecycle.ForDevice(base)
	lock.Lock()
	defer lock.Unlock()
	rel, err := filepath.Rel(base, staged)
	if err != nil {
		return wire.ManagedFilesStatePending, err
	}
	file := rel + ".json"
	data, err := root.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return wire.ManagedFilesStateRetained, nil
	}
	if err != nil {
		return wire.ManagedFilesStatePending, err
	}
	var proof removalProof
	if json.Unmarshal(data, &proof) != nil || proof.ProjectID != projectID {
		return wire.ManagedFilesStateRetained, nil
	}
	state := wire.ManagedFilesStateRetained
	if projectDeleted {
		state = wire.ManagedFilesStateRemoved
		for _, tree := range []struct{ original, staged, id string }{
			{original, staged, proof.Data}, {draft, staged + "-draft", proof.Draft},
		} {
			removed, err := m.removeManagedTree(ctx, base, tree.original, tree.staged, tree.id)
			if err != nil {
				return wire.ManagedFilesStatePending, err
			}
			if !removed {
				state = wire.ManagedFilesStateRetained
			}
		}
	}
	if err := root.Remove(file); err != nil {
		return wire.ManagedFilesStatePending, err
	}
	return state, nil
}

// A previous pass may have moved the original and removed only some leaves.
// A replacement at the original name is never part of that cleanup.
func (m ManagedFiles) removeManagedTree(ctx context.Context, base, original, staged, id string) (bool, error) {
	_, err := os.Lstat(staged)
	move := errors.Is(err, os.ErrNotExist)
	if err != nil && !move {
		return false, err
	}
	_, err = os.Lstat(original)
	absent := errors.Is(err, os.ErrNotExist)
	if err != nil && !absent {
		return false, err
	}
	if absent && move {
		return true, nil
	}
	if !fspath.HasEntryGeneration(id) {
		return false, nil
	}
	to, err := filepath.Rel(base, staged)
	if err != nil {
		return false, err
	}
	for _, name := range []string{original, staged} {
		attached, err := project.TreeAttached(ctx, m.Projects, name)
		if err != nil || attached {
			return false, err
		}
	}
	if move {
		current, err := managedIdentity(original)
		if err != nil || !fspath.SameEntryAcrossRestart(id, current) {
			return false, err
		}
		from, err := filepath.Rel(base, original)
		if err != nil {
			return false, err
		}
		if err := fseffect.RenameGuarded(base, from, to, id); err != nil {
			return false, err
		}
	}
	current, err := managedIdentity(staged)
	if err != nil || !fspath.SameEntryAcrossRestart(id, current) {
		return false, err
	}
	if err := fseffect.RemoveTreeGuarded(fseffect.Location{Root: base, Rel: to}, id); err != nil {
		return false, err
	}
	return move || absent, nil
}
