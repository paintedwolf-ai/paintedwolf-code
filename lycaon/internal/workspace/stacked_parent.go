package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

// ErrUnpinnedSealedBase reports that a sealed overlay changed a file whose
// baseline did not pin its bytes, so it cannot be published as a checkpoint.
var ErrUnpinnedSealedBase = errors.New("sealed overlay base was not pinned")

// SealedOverlay names a finished materialized worker's immutable result.
type SealedOverlay struct {
	JobID        string
	ProjectID    string
	BaselinePath string
	OverlayPath  string
	Roots        []projectroot.RootRef
	// ParentCheckpointID names the checkpoint this worker was itself stacked on, if any.
	ParentCheckpointID string
}

// SealedCheckpointID names the publication of an immutable overlay.
func SealedCheckpointID(overlayPath string) string {
	return "sealed-" + filepath.Base(overlayPath)
}

// CheckpointCoordinator returns the recovery coordinator this Manager's checkpoints live under.
func (m *Manager) CheckpointCoordinator() (*recovery.Coordinator, error) {
	services, err := m.layered()
	if err != nil {
		return nil, err
	}
	return services.recovery, nil
}

// PublishSealedOverlayCheckpoint states a sealed overlay as a checkpoint, so a stacked child starts
// from immutable content however its parent ran. It is idempotent per overlay. An overlay whose
// unchanged-size base was never pinned has no exact base to record, and refuses.
func (m *Manager) PublishSealedOverlayCheckpoint(ctx context.Context, sealed SealedOverlay) (string, error) {
	services, err := m.layered() //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	if err != nil {
		return "", err
	}
	store := services.recovery.CheckpointStore()
	checkpointID := SealedCheckpointID(sealed.OverlayPath)
	if existing, err := store.LoadManifest(checkpointID); err == nil {
		if existing.TaskID != sealed.JobID || existing.ProjectID != sealed.ProjectID {
			return "", checkpoint.ErrInvalidManifest
		}
		return checkpointID, nil
	} else if !errors.Is(err, checkpoint.ErrCheckpointNotFound) {
		return "", err
	}
	manifest := checkpoint.Manifest{
		CheckpointID: checkpointID, WorkerID: sealed.JobID, TaskID: sealed.JobID, ProjectID: sealed.ProjectID,
		SourceGeneration: "1", Trigger: checkpoint.TriggerWorkerCompletion,
	}
	var parentLayers []layeredfs.ParentLayer
	if sealed.ParentCheckpointID != "" {
		manifest.ParentCheckpoints = []string{sealed.ParentCheckpointID}
		layers, _, lErr := services.recovery.OpenCheckpointChainLayers(ctx, manifest.ParentCheckpoints)
		if lErr != nil {
			return "", lErr
		}
		parentLayers = layers
	}
	for _, root := range sealed.Roots {
		manifest.SelectedRoots = append(manifest.SelectedRoots, layeredfs.RootSpec{ID: root.ID, Label: root.Label, TrunkPath: root.Path, IsPrimary: root.IsPrimary})
	}
	err = workspacebaseline.EachOverlayChange(ctx, sealed.BaselinePath, sealed.OverlayPath, sealed.Roots, func(change workspacebaseline.OverlayChange) error {
		entry, err := sealedManifestEntry(store, change)
		if err != nil {
			return err
		}
		fromParent, err := hasExplicitParentEntry(parentLayers, entry.Path)
		if err != nil {
			return err
		}
		if fromParent {
			entry.Base.Layer = layeredfs.LayerParent
		}
		manifest.Entries = append(manifest.Entries, entry)
		return nil
	})
	if err != nil {
		return "", err
	}
	retention := func(ctx context.Context, blobs, gitObjects []string) error {
		return services.recovery.CommitCheckpointRetention(ctx, sealed.JobID, checkpointID, blobs, gitObjects, manifest.ParentCheckpoints)
	}
	if err := store.PublishComposedManifest(ctx, manifest, retention); err != nil {
		return "", err
	}
	return checkpointID, nil
}

func sealedManifestEntry(store *checkpoint.Store, change workspacebaseline.OverlayChange) (checkpoint.ManifestEntry, error) {
	path := layeredfs.QualifiedPath{RootID: change.RootID, Rel: change.Rel}
	entry := checkpoint.ManifestEntry{Path: path, ContentChanged: true}
	entry.Base = layeredfs.BaseCapture{Path: path, Layer: layeredfs.LayerTrunk, Kind: layeredfs.EntryAbsent}
	if change.BaseExists {
		mode := fs.FileMode(change.Base.Mode)
		entry.Base.Kind, entry.Base.Mode, entry.Base.Size = layeredfs.KindFromMode(mode), mode, change.Base.Size
		if entry.Base.Kind == "" || entry.Base.Kind.IsSpecial() {
			return entry, fmt.Errorf("unsupported sealed base mode %v at %q", mode, change.Rel)
		}
		if mode.IsDir() {
			entry.Base.Mode = 0
		}
		entry.Base.LinkTarget = change.Base.LinkTarget
		if entry.Base.Kind == layeredfs.EntryRegular {
			if !change.Base.HasContent() {
				return entry, fmt.Errorf("%w: %q", ErrUnpinnedSealedBase, change.Rel)
			}
			body, err := change.Body(change.Base.SHA256)
			if err != nil {
				return entry, err
			}
			if entry.Base.SHA256, _, err = store.WriteBlobBytes(body); err != nil {
				return entry, err
			}
		}
	}
	if change.Final.Deleted {
		entry.Deleted, entry.Kind = true, layeredfs.EntryAbsent
		return entry, nil
	}
	mode := fs.FileMode(change.Final.Mode)
	entry.Kind = layeredfs.KindFromMode(mode)
	entry.DirectoryReplaced = layeredfs.ReplacesDirectory(entry.Base.Kind, entry.Kind)
	if entry.Kind == "" || entry.Kind.IsSpecial() {
		return entry, fmt.Errorf("unsupported sealed mode %v at %q", mode, change.Rel)
	}
	entry.Final = layeredfs.ChangeFinalAttr{Mode: mode, Size: change.Final.Size, LinkTarget: change.Final.LinkTarget}
	if entry.Kind == layeredfs.EntryRegular {
		body, err := change.Body(change.Final.SHA256)
		if err != nil {
			return entry, err
		}
		if entry.Final.SHA256, _, err = store.WriteBlobBytes(body); err != nil {
			return entry, err
		}
	}
	return entry, nil
}

func hasExplicitParentEntry(layers []layeredfs.ParentLayer, path layeredfs.QualifiedPath) (bool, error) {
	for _, pl := range layers {
		if pl == nil {
			continue
		}
		pe, ok, err := pl.Lookup(path)
		if err != nil {
			return false, err
		}
		if ok && !pe.Synthetic {
			return true, nil
		}
	}
	return false, nil
}

type parentCheckpointReader interface {
	WorkerParents(context.Context, string, []string) (recovery.StackedParents, error)
}

// The folder record can contradict the claim but cannot create one.
func (meta JobMeta) checkedParents(ctx context.Context, root string, reader parentCheckpointReader) (recovery.StackedParents, error) {
	return reader.WorkerParents(ctx, BranchName(root), meta.ParentCheckpointIDs)
}

func (meta JobMeta) surveyParents(ctx context.Context, stateRoot, root string, storage *recovery.WorkingProof) (recovery.StackedParents, error) {
	if storage != nil {
		return meta.checkedParents(ctx, root, storage)
	}
	if len(meta.ParentCheckpointIDs) == 0 {
		return recovery.StackedParents{}, nil
	}
	store, _, err := meta.OpenPublication(stateRoot, meta.ParentCheckpointIDs[0])
	if err != nil {
		return recovery.StackedParents{}, fmt.Errorf("%w: %w", recovery.ErrIncompleteCheckpoint, err)
	}
	return recovery.ReadWorkerParents(ctx, store, BranchName(root), meta.ParentCheckpointIDs)
}
