package recovery

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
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
	claims, err := c.claimsFor(worker)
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
// through whichever claim path the worker's adapter takes, and Releaser gives it up if a later step fails.
type StackedViewRequest struct {
	ChildWorkerID      string
	ChildViewID        string
	TaskID             string
	ProjectID          string
	ParentCheckpointID string
	AdapterID          adapter.AdapterID
	Prepare            func(context.Context, StackedParents) (*adapter.PreparedView, error)
	Releaser           ViewReleaser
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
	if strings.TrimSpace(req.ChildWorkerID) == "" || strings.TrimSpace(req.ParentCheckpointID) == "" || req.Prepare == nil || req.Releaser == nil {
		return nil, fmt.Errorf("recovery: ChildWorkerID, ParentCheckpointID, Prepare and Releaser are required")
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
	claimID := fmt.Sprintf("claim-stacked-%s-%s", req.ChildWorkerID, req.ParentCheckpointID)
	if err := c.AcquireClaim(RetentionClaim{
		ClaimID: claimID, Kind: ClaimStackedChild, HolderID: req.ChildWorkerID, WorkerID: req.ChildWorkerID, ViewID: req.ChildViewID,
		CheckpointIDs: parents.CheckpointIDs, Blobs: blobs, GitObjects: gitObjs,
	}); err != nil {
		if gitLeaseID != "" {
			err = errors.Join(err, c.cfg.GitStore.ReleaseLease(gitLeaseID))
		}
		return nil, err
	}
	view, err := req.Prepare(ctx, parents)
	if err != nil {
		if held, heldErr := c.viewAwaitsSettlement(req.ChildWorkerID, req.ChildViewID); held || heldErr != nil {
			// The view outlived its own rollback and still reads the parents.
			return nil, errors.Join(err, heldErr)
		}
		return nil, errors.Join(err, c.ReleaseClaim(claimID))
	}
	abort := func(cause error) (*StackedWorkerSession, error) {
		// The claim holds the parents and their Git lease until the view is gone.
		released := releaseUnownedView(ctx, c, req.Releaser, req.ChildWorkerID, view, claimID)
		if released != nil {
			released = errors.Join(released, c.recordAbandonedChild(req, parents))
		}
		return nil, errors.Join(cause, released)
	}
	if len(manifests) > 0 {
		if err := applyPrivateGitSnapshotToView(ctx, c, view, req.ChildWorkerID, manifests[0].PrivateGit); err != nil {
			return abort(err)
		}
	}
	// A materialized child has no view to rebuild; its claim alone keeps the chain retained.
	if _, jErr := c.LoadWorkerJournal(req.ChildWorkerID); view.Facts.PreparationKind == adapter.PreparationMounted || jErr == nil {
		if err := c.recordStackedWorker(req, parents, view.ViewID); err != nil {
			return abort(err)
		}
	}
	return &StackedWorkerSession{
		ChildWorkerID: req.ChildWorkerID, ChildViewID: view.ViewID, Parents: parents, PreparedView: view,
		RetentionClaimID: claimID, GitLeaseID: gitLeaseID,
	}, nil
}

// viewAwaitsSettlement reports whether a record still names viewID for a later settlement.
func (c *Coordinator) viewAwaitsSettlement(workerID, viewID string) (bool, error) {
	if _, recorded, err := c.LoadMountIdentity(workerID, viewID); err != nil || recorded {
		return recorded, err
	}
	claims, err := c.ListClaims()
	return slices.ContainsFunc(claims, func(claim RetentionClaim) bool {
		return claim.Kind == ClaimUnresolvedSettlement && claim.WorkerID == workerID && claim.ViewID == viewID
	}), err
}

// recordAbandonedChild gives a child without a journal one, because settlement reads it to find the
// view that could not be released. It names no view: the worker never had one.
func (c *Coordinator) recordAbandonedChild(req StackedViewRequest, parents StackedParents) error {
	if _, err := c.LoadWorkerJournal(req.ChildWorkerID); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return c.recordStackedWorker(req, parents, "")
}

// recordStackedWorker keeps what a claim already recorded for this worker and adds its parent chain,
// which garbage collection and rebuild both read.
func (c *Coordinator) recordStackedWorker(req StackedViewRequest, parents StackedParents, viewID string) error {
	journal, err := c.LoadWorkerJournal(req.ChildWorkerID)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	journal.FormatVersion, journal.WorkerID, journal.ViewID = FormatVersion, req.ChildWorkerID, viewID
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
