package projectremoval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/project"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// ManagedFiles removes the folders the host keeps for a deleted project: its data,
// known by an operation marker inside, and its draft, known by its recorded identity.
// A moved folder remains operation-owned even if deleting its leaves is interrupted.
type ManagedFiles struct {
	DataDir  string
	Projects project.RootHolder
}

// removalProof is what deleting the project row would lose. It lies beside the
// moved folders, because a marker in a draft would be one of the person's files.
type removalProof struct {
	ProjectID string `json:"project_id"`
	// Roots are the folders the person chose for the project.
	Roots []string `json:"roots,omitempty"`
	// Drafts identify the project's draft folders.
	Drafts []string `json:"drafts,omitempty"`
}

func (m ManagedFiles) paths(projectID, operationID string) (string, string, error) {
	if _, err := uuid.Parse(operationID); err != nil || !filepath.IsLocal(projectID) || filepath.Base(projectID) != projectID || projectID == "." {
		return "", "", fmt.Errorf("invalid managed removal identity")
	}
	original := project.HostDataDir(m.DataDir, projectID)
	if original == "" {
		return "", "", fmt.Errorf("managed project directory unavailable")
	}
	// A sibling on the same filesystem makes the rename atomic.
	staged := filepath.Join(enginepaths.ProjectRemovalsRootUnder(filepath.Dir(filepath.Dir(original))), operationID)
	return original, staged, nil
}

func proofPath(staged string) string { return staged + ".json" }

// Prepare creates and marks the project's folder early and records which folders
// the operation may remove, before the project goes. Work that ends during the
// removal then writes into the folder the removal cleans.
func (m ManagedFiles) Prepare(ctx context.Context, row *project.Project, operationID string) error {
	original, staged, err := m.paths(row.ID, operationID)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	base := filepath.Dir(filepath.Dir(original))
	folders := bloblifecycle.Folders(base)
	folders.Lock()
	defer folders.Unlock()
	proof, err := json.Marshal(proveRemoval(ctx, base, row))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(staged), 0o700); err != nil {
		return err
	}
	if _, err := fseffect.CreateExclusive(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(proofPath(staged)), Source: bytes.NewReader(proof), Mode: 0o600, DirMode: 0o700,
	}); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		existing, readErr := readProof(proofPath(staged), row.ID)
		if readErr != nil {
			return readErr
		}
		if existing.ProjectID != row.ID {
			return fmt.Errorf("project removal proof missing project identity")
		}
	}
	if err := markManagedData(base, original, operationID); err != nil {
		return errors.Join(err, os.Remove(proofPath(staged)))
	}
	return nil
}

func proveRemoval(ctx context.Context, base string, row *project.Project) removalProof {
	proof := removalProof{ProjectID: row.ID}
	folders := project.DraftFolders(base, row.ID)
	for _, root := range row.Roots {
		if !row.IsDraft || !project.SamePath(root.Path, folders[0]) {
			proof.Roots = append(proof.Roots, root.Path)
		}
	}
	for _, folder := range folders {
		identity, err := folderIdentity(folder)
		if err != nil {
			slog.WarnContext(ctx, "draft folder stays after project removal: it cannot be identified", "project_id", row.ID, "err", err)
			continue
		}
		if identity != "" {
			proof.Drafts = append(proof.Drafts, identity)
		}
	}
	return proof
}

// folderIdentity is empty unless name is a folder that no later one can be taken for.
func folderIdentity(name string) (string, error) {
	info, err := os.Lstat(name)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !info.IsDir()) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	identity, err := fspath.EntryIdentity(name)
	if err != nil || !fspath.HasEntryGeneration(identity) {
		return "", err
	}
	return identity, nil
}

func markManagedData(base, original, operationID string) error {
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	original, err = filepath.Rel(base, original)
	if err != nil {
		return err
	}
	info, err := root.Lstat(original)
	if err == nil && !info.IsDir() {
		return fmt.Errorf("managed project storage is not a directory")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := root.MkdirAll(original, 0700); err != nil {
		return err
	}
	dir, err := root.OpenRoot(original)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	marker := removalMarker(operationID)
	f, err := dir.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		info, statErr := dir.Lstat(marker)
		if statErr != nil {
			return statErr
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("managed project removal marker is not a regular file")
		}
		return nil
	}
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

// managedTree is one folder of a removal. ours reports whether the folder at a
// path is the one the operation recorded.
type managedTree struct {
	original, staged string
	ours             func(path string) (bool, error)
	// marker is the file in the folder that ours reads, if it reads one.
	marker string
}

// Remove returns retained when a folder is no longer the recorded one, or when a
// project has a root in it.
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
	folders := bloblifecycle.Folders(base)
	folders.Lock()
	defer folders.Unlock()
	proof, err := readProof(proofPath(staged), projectID)
	if err != nil {
		return wire.ManagedFilesStatePending, err
	}
	state := wire.ManagedFilesStateRetained
	if projectDeleted {
		state = wire.ManagedFilesStateRemoved
		marker := removalMarker(operationID)
		trees := []managedTree{{original: original, staged: staged, marker: marker, ours: func(path string) (bool, error) {
			return holdsMarker(path, marker)
		}}}
		for n, folder := range project.DraftFolders(base, projectID) {
			trees = append(trees, managedTree{original: folder, staged: fmt.Sprintf("%s-draft-%d", staged, n), ours: proof.namesDraft})
		}
		for _, tree := range trees {
			removed, err := m.removeTree(ctx, root, tree, proof.Roots)
			if err != nil {
				return wire.ManagedFilesStatePending, err
			}
			if !removed {
				state = wire.ManagedFilesStateRetained
			}
		}
	}
	if !projectDeleted || state == wire.ManagedFilesStateRetained {
		if err := unmarkManagedData(root, original, operationID); err != nil {
			return wire.ManagedFilesStatePending, err
		}
	}
	if err := os.Remove(proofPath(staged)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return wire.ManagedFilesStatePending, err
	}
	return state, nil
}

func unmarkManagedData(root *os.Root, original, operationID string) error {
	rel, err := filepath.Rel(root.Name(), original)
	if err != nil {
		return err
	}
	info, err := root.Lstat(rel)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !info.IsDir()) {
		return nil
	}
	if err != nil {
		return err
	}
	dir, err := root.OpenRoot(rel)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	marker := removalMarker(operationID)
	markerInfo, err := dir.Lstat(marker)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !markerInfo.Mode().IsRegular()) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := dir.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// readProof returns an empty proof for an operation that recorded none.
func readProof(path, projectID string) (removalProof, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- host-owned record named by a validated operation id
	if errors.Is(err, os.ErrNotExist) {
		return removalProof{}, nil
	}
	if err != nil {
		return removalProof{}, err
	}
	var proof removalProof
	if err := json.Unmarshal(data, &proof); err != nil {
		return removalProof{}, fmt.Errorf("read project removal proof: %w", err)
	}
	if proof.ProjectID != projectID {
		return removalProof{}, fmt.Errorf("project removal proof names another project")
	}
	return proof, nil
}

func (p removalProof) namesDraft(path string) (bool, error) {
	identity, err := folderIdentity(path)
	if err != nil || identity == "" {
		return false, err
	}
	return slices.ContainsFunc(p.Drafts, func(recorded string) bool {
		return fspath.SameEntryAcrossRestart(recorded, identity)
	}), nil
}

func removalMarker(operationID string) string { return ".removal-" + operationID }

func holdsMarker(path, name string) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return false, err
	}
	marker, err := os.Lstat(filepath.Join(path, name))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil && marker.Mode().IsRegular(), err
}

// removeTree moves the folder aside before deleting it, so that nothing reaches it by
// its path any more, and reports whether nothing was kept.
func (m ManagedFiles) removeTree(ctx context.Context, root *os.Root, tree managedTree, chosen []string) (bool, error) {
	original, err := filepath.Rel(root.Name(), tree.original)
	if err != nil {
		return false, err
	}
	staged, err := filepath.Rel(root.Name(), tree.staged)
	if err != nil {
		return false, err
	}
	if _, err := root.Lstat(staged); err == nil {
		if removed, err := m.settleStaged(ctx, root, tree, original, staged, chosen); err != nil || !removed {
			return false, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if _, err := root.Lstat(original); errors.Is(err, os.ErrNotExist) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	if removable, err := m.removable(ctx, tree, tree.original, chosen); err != nil || !removable {
		return false, err
	}
	if err := root.MkdirAll(filepath.Dir(staged), 0o700); err != nil {
		return false, err
	}
	if err := root.Rename(original, staged); err != nil {
		return false, err
	}
	return m.settleStaged(ctx, root, tree, original, staged, chosen)
}

// settleStaged deletes the folder that was moved aside if it is the recorded one, or
// holds nothing, and no project has it. Otherwise it goes back, or stays aside when its place is taken.
func (m ManagedFiles) settleStaged(ctx context.Context, root *os.Root, tree managedTree, original, staged string, chosen []string) (bool, error) {
	opened, err := m.inUse(ctx, tree.staged, chosen)
	if opened {
		return false, err
	}
	var removable, empty bool
	if err == nil {
		removable, err = tree.ours(tree.staged)
	}
	if err == nil && !removable {
		// A deletion that stopped after the marker leaves the folder empty.
		empty, err = isEmptyFolder(root, staged)
		removable = empty
	}
	if err == nil && removable {
		var used bool
		used, err = m.inUse(ctx, tree.original, chosen)
		removable = !used
	}
	if err == nil && removable && empty {
		err := root.Remove(staged)
		return err == nil, err
	}
	if err == nil && removable {
		err := deleteStaged(root, staged, tree.marker)
		return err == nil, err
	}
	return false, errors.Join(err, putBack(ctx, root.Name(), staged, original))
}

// deleteStaged deletes the marker last, so that an interrupted deletion can still be
// told from a folder that is not the operation's.
func deleteStaged(root *os.Root, staged, marker string) error {
	if marker != "" {
		entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(staged))
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.Name() == marker {
				continue
			}
			if err := root.RemoveAll(filepath.Join(staged, entry.Name())); err != nil {
				return err
			}
		}
	}
	return root.RemoveAll(staged)
}

func isEmptyFolder(root *os.Root, path string) (bool, error) {
	info, err := root.Lstat(path)
	if err != nil || !info.IsDir() {
		return false, err
	}
	entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(path))
	return err == nil && len(entries) == 0, err
}

func putBack(ctx context.Context, base, staged, original string) error {
	err := fseffect.RenameNoReplace(base, staged, original)
	if errors.Is(err, os.ErrExist) {
		slog.WarnContext(ctx, "folder stays aside after project removal: its place is taken", "folder", filepath.Join(base, staged), "place", filepath.Join(base, original))
		return nil
	}
	return err
}

func (m ManagedFiles) removable(ctx context.Context, tree managedTree, path string, chosen []string) (bool, error) {
	if ours, err := tree.ours(path); err != nil || !ours {
		return false, err
	}
	used, err := m.inUse(ctx, path, chosen)
	return !used, err
}

// inUse reports whether a folder that a person chose for a project is at path or in it.
func (m ManagedFiles) inUse(ctx context.Context, path string, chosen []string) (bool, error) {
	roots := make([]project.Root, 0, len(chosen))
	for _, folder := range chosen {
		roots = append(roots, project.Root{Path: folder})
	}
	if own, err := project.TreeHasRoot(path, roots); err != nil || own {
		return own, err
	}
	return project.TreeAttached(ctx, m.Projects, path)
}
