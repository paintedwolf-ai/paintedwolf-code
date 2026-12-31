package recovery

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
)

// StackedParents is the immutable checkpoint chain a stacked child starts from, newest first.
type StackedParents struct {
	CheckpointIDs []string
	Manifests     []checkpoint.Manifest
	Layers        []layeredfs.ParentLayer
}

func (c *Coordinator) stackedParents(ctx context.Context, first string) (StackedParents, error) {
	layers, manifests, err := c.OpenCheckpointChainLayers(ctx, []string{first})
	if err != nil {
		return StackedParents{}, err
	}
	parents := StackedParents{Manifests: manifests, Layers: layers}
	for _, m := range manifests {
		parents.CheckpointIDs = append(parents.CheckpointIDs, m.CheckpointID)
	}
	return parents, nil
}

// WorkerParents opens only the ordered chain retained by the child's
// preparation. Other records can veto that choice, never supply it.
func (c *Coordinator) WorkerParents(ctx context.Context, worker string, ids []string) (StackedParents, error) {
	claims, err := c.ListClaims()
	if err != nil {
		return StackedParents{}, err
	}
	journal, err := c.LoadWorkerJournal(worker)
	if err == nil {
		if journal.WorkerID != worker || !slices.Equal(ids, journal.ParentCheckpointIDs) {
			return StackedParents{}, ErrUnresolvedSettlement
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return StackedParents{}, err
	}
	var retained []string
	for _, claim := range claims {
		if claim.Kind != ClaimStackedChild || claim.WorkerID != worker && claim.HolderID != worker {
			continue
		}
		if retained != nil || claim.HolderID != worker || claim.WorkerID != worker || len(ids) == 0 || !slices.Equal(ids, claim.CheckpointIDs) {
			return StackedParents{}, ErrUnresolvedSettlement
		}
		retained = claim.CheckpointIDs
	}
	if len(ids) == 0 {
		return StackedParents{}, nil
	}
	if len(retained) == 0 {
		return StackedParents{}, ErrUnresolvedSettlement
	}
	parents, err := c.stackedParents(ctx, retained[0])
	if err != nil {
		return StackedParents{}, err
	}
	if !slices.Equal(ids, parents.CheckpointIDs) {
		return StackedParents{}, ErrUnresolvedSettlement
	}
	return parents, nil
}

// StackedViewRequest specifies a stacked child worker view. Prepare builds the view over the parents,
// through whichever claim path the worker's adapter takes, and Release undoes it if a later step fails.
type StackedViewRequest struct {
	ChildWorkerID      string
	ChildViewID        string
	TaskID             string
	ProjectID          string
	ParentCheckpointID string
	AdapterID          adapter.AdapterID
	Prepare            func(context.Context, StackedParents) (*adapter.PreparedView, error)
	Release            func(context.Context, *adapter.PreparedView) error
}

// StackedWorkerSession holds the prepared child worker view and its pinned parent chain claims.
type StackedWorkerSession struct {
	ChildWorkerID    string
	ChildViewID      string
	Parents          StackedParents
	PreparedView     *adapter.PreparedView
	RetentionClaimID string
	GitLeaseID       string
}

// PrepareStackedWorkerView verifies the parent checkpoint chain is reconstructible, pins retention
// claims and private Git object leases for the stacked child, opens the immutable chain as read-only
// layers over live trunk, and prepares the child worker view.
func (c *Coordinator) PrepareStackedWorkerView(ctx context.Context, req StackedViewRequest) (*StackedWorkerSession, error) {
	if strings.TrimSpace(req.ChildWorkerID) == "" || strings.TrimSpace(req.ParentCheckpointID) == "" || req.Prepare == nil {
		return nil, fmt.Errorf("recovery: ChildWorkerID, ParentCheckpointID, and Prepare are required")
	}
	if err := injectFault(c, PhasePreparation, "stacked_prepare_start"); err != nil {
		return nil, err
	}
	parents, err := c.stackedParents(ctx, req.ParentCheckpointID)
	if err != nil {
		return nil, err
	}
	manifests := parents.Manifests
	blobSet := make(map[string]bool)
	gitObjSet := make(map[string]bool)
	for _, m := range manifests {
		collectManifestBlobs(m, blobSet)
		for _, oid := range m.PrivateGit.RetainedObjects {
			if oid != "" {
				gitObjSet[oid] = true
			}
		}
	}
	var blobs, gitObjs []string
	for b := range blobSet {
		blobs = append(blobs, b)
	}
	for g := range gitObjSet {
		gitObjs = append(gitObjs, g)
	}
	var gitLeaseID string
	if c.cfg.GitStore != nil && len(gitObjs) > 0 {
		lid, lErr := c.cfg.GitStore.RetainForStackedChild(req.ChildWorkerID, req.ParentCheckpointID, gitObjs)
		if lErr != nil {
			return nil, lErr
		}
		gitLeaseID = lid
	}
	releaseGitLease := func() error {
		if c.cfg.GitStore == nil || gitLeaseID == "" {
			return nil
		}
		if err := c.cfg.GitStore.ReleaseLease(gitLeaseID); err != nil && !errors.Is(err, privategit.ErrLeaseNotFound) {
			return err
		}
		return nil
	}
	claimID := fmt.Sprintf("claim-stacked-%s-%s", req.ChildWorkerID, req.ParentCheckpointID)
	if err := c.AcquireClaim(RetentionClaim{
		ClaimID: claimID, Kind: ClaimStackedChild, HolderID: req.ChildWorkerID, WorkerID: req.ChildWorkerID, ViewID: req.ChildViewID,
		CheckpointIDs: parents.CheckpointIDs, Blobs: blobs, GitObjects: gitObjs,
	}); err != nil {
		return nil, errors.Join(err, releaseGitLease())
	}
	view, err := req.Prepare(ctx, parents)
	if err != nil {
		return nil, errors.Join(err, releaseGitLease(), c.ReleaseClaim(claimID))
	}
	abort := func(cause error) (*StackedWorkerSession, error) {
		settleCtx := context.WithoutCancel(ctx)
		var released error
		if req.Release != nil {
			released = req.Release(settleCtx, view)
		}
		if c.cfg.GitManager != nil && view != nil && view.ViewID != "" {
			released = errors.Join(released, c.cfg.GitManager.ReleaseView(view.ViewID))
		}
		return nil, errors.Join(cause, released, releaseGitLease(), c.ReleaseClaim(claimID))
	}
	if len(manifests) > 0 {
		if err := applyPrivateGitSnapshotToView(ctx, c, view, req.ChildWorkerID, manifests[0].PrivateGit); err != nil {
			return abort(err)
		}
	}
	// A materialized child has no view to rebuild; its claim alone keeps the chain retained.
	if _, jErr := c.LoadWorkerJournal(req.ChildWorkerID); view.Facts.PreparationKind == adapter.PreparationMounted || jErr == nil {
		if err := c.recordStackedWorker(req, parents, view); err != nil {
			return abort(err)
		}
	}
	return &StackedWorkerSession{
		ChildWorkerID: req.ChildWorkerID, ChildViewID: view.ViewID, Parents: parents, PreparedView: view,
		RetentionClaimID: claimID, GitLeaseID: gitLeaseID,
	}, nil
}

// recordStackedWorker keeps what a claim already recorded for this worker and adds its parent chain,
// which garbage collection and rebuild both read.
func (c *Coordinator) recordStackedWorker(req StackedViewRequest, parents StackedParents, view *adapter.PreparedView) error {
	journal, err := c.LoadWorkerJournal(req.ChildWorkerID)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	journal.FormatVersion, journal.WorkerID, journal.ViewID = FormatVersion, req.ChildWorkerID, view.ViewID
	journal.AdapterID, journal.BootID, journal.UpdatedAt = req.AdapterID, c.cfg.CurrentBootID, time.Now().UTC()
	journal.ParentCheckpointIDs = parents.CheckpointIDs
	journal.ProjectID, journal.TaskID = req.ProjectID, req.TaskID
	if len(parents.Manifests) > 0 {
		if journal.ProjectID == "" {
			journal.ProjectID = parents.Manifests[0].ProjectID
		}
		if journal.TaskID == "" {
			journal.TaskID = parents.Manifests[0].TaskID
		}
	}
	return c.SaveWorkerJournal(journal)
}

// OverlayParentChainOnMaterializedView writes a parent chain into a materialized view's own tree,
// oldest first, reading only immutable checkpoint content.
func (c *Coordinator) OverlayParentChainOnMaterializedView(view *adapter.PreparedView, newestToOldest []checkpoint.Manifest) error {
	for i := len(newestToOldest) - 1; i >= 0; i-- {
		entries := slices.Clone(newestToOldest[i].Entries)
		slices.SortFunc(entries, compareEntriesForReconstruction)
		groupPrimary := make(map[string]layeredfs.QualifiedPath)
		for _, e := range entries {
			matRoot, matPath := materializedRootForEntry(view, e.Path)
			if matPath == "" {
				continue
			}
			if err := c.overlayParentEntry(matRoot, matPath, e, groupPrimary); err != nil {
				return fmt.Errorf("overlay parent entry %s: %w", e.Path.Rel, err)
			}
		}
	}
	return nil
}

func (c *Coordinator) overlayParentEntry(
	matRoot, matPath string,
	e checkpoint.ManifestEntry,
	groupPrimary map[string]layeredfs.QualifiedPath,
) error {
	if err := checkMaterializedParentsNoSymlink(matRoot, e.Path.Rel); err != nil {
		return err
	}
	if e.Deleted || e.Kind == layeredfs.EntryAbsent {
		return removeMaterializedPath(matPath)
	}
	if e.DirectoryReplaced {
		if err := removeMaterializedPath(matPath); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(matPath), 0o755); err != nil {
		return err
	}
	switch e.Kind {
	case layeredfs.EntryDirectory:
		if info, statErr := os.Lstat(matPath); statErr == nil && !info.IsDir() {
			if err := removeMaterializedPath(matPath); err != nil {
				return err
			}
		}
		return os.MkdirAll(matPath, e.Final.Mode.Perm()|0o700)
	case layeredfs.EntrySymlink:
		if err := removeMaterializedPath(matPath); err != nil {
			return err
		}
		return os.Symlink(e.Final.LinkTarget, matPath)
	case layeredfs.EntryRegular:
		if grp := e.Final.HardLinkGroup; grp != "" {
			if src, ok := groupPrimary[grp]; ok && src.RootID == e.Path.RootID {
				srcMat := filepath.Join(matRoot, filepath.FromSlash(src.Rel))
				if err := removeMaterializedPath(matPath); err != nil {
					return err
				}
				return os.Link(srcMat, matPath)
			}
			groupPrimary[grp] = e.Path
		}
		raw, err := c.cfg.CheckpointStore.ReadBlob(e.Final.SHA256)
		if err != nil {
			return err
		}
		mode := e.Final.Mode.Perm()
		if mode == 0 {
			mode = 0o644
		}
		if err := removeMaterializedPath(matPath); err != nil {
			return err
		}
		return os.WriteFile(matPath, raw, mode)
	default:
	}
	return nil
}
