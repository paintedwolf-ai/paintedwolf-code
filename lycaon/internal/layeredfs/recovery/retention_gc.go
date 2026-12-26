package recovery

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

// ClaimKind classifies the holder of a durable retention claim.
type ClaimKind string

const (
	ClaimActiveView           ClaimKind = "active_view"
	ClaimCheckpoint           ClaimKind = "checkpoint"
	ClaimStackedChild         ClaimKind = "stacked_child"
	ClaimPromotion            ClaimKind = "promotion"
	ClaimUnresolvedSettlement ClaimKind = "unresolved_settlement"
)

// ReleasedWithWorkerResult reports whether releasing a worker's result drops
// its claims of this kind. Promotion and unresolved-settlement claims outlive
// that release, as does any kind not named here.
func (k ClaimKind) ReleasedWithWorkerResult() bool {
	return k == ClaimActiveView || k == ClaimCheckpoint || k == ClaimStackedChild
}

// RetentionClaim pins checkpoint manifests, parent chains, blobs, and private Git objects.
type RetentionClaim struct {
	FormatVersion int       `json:"format_version"`
	ClaimID       string    `json:"claim_id"`
	Kind          ClaimKind `json:"kind"`
	HolderID      string    `json:"holder_id"`
	WorkerID      string    `json:"worker_id"`
	ViewID        string    `json:"view_id,omitempty"`
	CheckpointIDs []string  `json:"checkpoint_ids,omitempty"`
	Blobs         []string  `json:"blobs,omitempty"`
	GitObjects    []string  `json:"git_objects,omitempty"`
	GitLeaseID    string    `json:"git_lease_id,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

// EvictionReport summarizes disposable working material removed after checkpoint verification.
type EvictionReport struct {
	WorkerID       string
	ViewID         string
	CheckpointID   string
	ReclaimedBytes int64
	RemovedPaths   []string
}

// GarbageCollectionReport summarizes retained and collected objects across checkpoint and Git stores.
type GarbageCollectionReport struct {
	RetainedCheckpoints  []string
	RetainedBlobs        []string
	CollectedBlobs       []string
	CollectedCheckpoints []string
	CollectedGitObjects  int
}

// CommitCheckpointRetention publishes durable retention claims atomically with checkpoint publication.
func (c *Coordinator) CommitCheckpointRetention(ctx context.Context, workerID, checkpointID string, blobs, gitObjects, parentCheckpoints []string) error {
	return commitCheckpointRetention(ctx, c, workerID, checkpointID, blobs, gitObjects, parentCheckpoints)
}

func commitCheckpointRetention(_ context.Context, c *Coordinator, workerID, checkpointID string, blobs, gitObjects, parentCheckpoints []string) error {
	if err := injectFault(c, PhasePublication, "on_retention_commit"); err != nil {
		return err
	}
	if c.cfg.GitStore != nil && len(gitObjects) > 0 {
		if _, err := c.cfg.GitStore.RetainForCheckpoint(checkpointID, gitObjects); err != nil {
			return err
		}
	}
	cpIDs := append([]string{checkpointID}, parentCheckpoints...)
	claim := RetentionClaim{
		FormatVersion: FormatVersion,
		ClaimID:       "claim-cp-" + checkpointID,
		Kind:          ClaimCheckpoint,
		HolderID:      checkpointID,
		WorkerID:      workerID,
		CheckpointIDs: cpIDs,
		Blobs:         append([]string(nil), blobs...),
		GitObjects:    append([]string(nil), gitObjects...),
		CreatedAt:     time.Now().UTC(),
	}
	if err := c.AcquireClaim(claim); err != nil {
		return err
	}
	cpPath := filepath.Join(c.cfg.CheckpointStore.RootDir(), "checkpoints", checkpointID)
	return c.UpsertInventoryEntry(InventoryEntry{
		ID:           checkpointInventoryID(checkpointID),
		Bucket:       BucketRetainedWorkerResults,
		WorkerID:     workerID,
		CheckpointID: checkpointID,
		Path:         cpPath,
		PinnedBy:     []string{claim.ClaimID},
	})
}

// AcquireClaim persists a durable retention claim.
func (c *Coordinator) AcquireClaim(claim RetentionClaim) error {
	return acquireClaim(c, claim)
}

func acquireClaim(c *Coordinator, claim RetentionClaim) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if strings.TrimSpace(claim.ClaimID) == "" || claim.Kind == "" {
		return fmt.Errorf("%w: claim_id and kind are required", ErrCorruptRecoveryMetadata)
	}
	claim.FormatVersion = FormatVersion
	if claim.CreatedAt.IsZero() {
		claim.CreatedAt = time.Now().UTC()
	}
	return writeAtomicJSON(c, c.retentionDir, claim.ClaimID+".json", claim)
}

// ReleaseClaim removes a settled retention claim and releases any stacked-child Git lease it holds.
// Checkpoint Git leases live as long as their checkpoint and are reconciled when checkpoints are removed.
func (c *Coordinator) ReleaseClaim(claimID string) error {
	return releaseClaim(c, claimID)
}

func releaseClaim(c *Coordinator, claimID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := filepath.Join(c.retentionDir, claimID+".json")
	raw, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	var claim RetentionClaim
	if dErr := decodeVersionedJSON(raw, &claim); dErr != nil {
		return dErr
	}
	if c.cfg.GitStore != nil {
		switch claim.Kind {
		case ClaimStackedChild:
			if claim.HolderID != "" && len(claim.CheckpointIDs) > 0 && claim.CheckpointIDs[0] != "" {
				if lErr := c.cfg.GitStore.ReleaseStackedChildLease(claim.HolderID, claim.CheckpointIDs[0]); lErr != nil {
					return lErr
				}
			}
		case ClaimCheckpoint, ClaimActiveView, ClaimPromotion, ClaimUnresolvedSettlement:
		}
	}
	if rErr := os.Remove(p); rErr != nil && !errors.Is(rErr, fs.ErrNotExist) {
		return rErr
	}
	return nil
}

// reconcileOrphanedCheckpointLeases releases persisted checkpoint Git leases whose checkpoint no
// longer exists (and deduplicates any extra leases for a live checkpoint). It fails closed
// without releasing anything if claims, checkpoints, or any lease file cannot be read.
func reconcileOrphanedCheckpointLeases(c *Coordinator) error {
	if c.cfg.GitStore == nil || c.cfg.CheckpointStore == nil {
		return nil
	}
	stored, err := c.cfg.CheckpointStore.CheckpointIDs()
	if err != nil {
		return fmt.Errorf("reconcile checkpoint leases: list checkpoints: %w", err)
	}
	claims, err := c.ListClaims()
	if err != nil {
		return fmt.Errorf("reconcile checkpoint leases: list claims: %w", err)
	}
	heldCheckpoints := make(map[string]bool, len(stored))
	for _, id := range stored {
		heldCheckpoints[id] = true
	}
	for _, cl := range claims {
		if cl.Kind == ClaimCheckpoint && cl.HolderID != "" {
			heldCheckpoints[cl.HolderID] = true
		}
		for _, cpID := range cl.CheckpointIDs {
			heldCheckpoints[cpID] = true
		}
	}
	return c.cfg.GitStore.ReleaseOrphanedCheckpointLeases(func(checkpointID string) (bool, error) {
		return heldCheckpoints[checkpointID], nil
	})
}

// ListClaims returns all active retention claims.
func (c *Coordinator) ListClaims() ([]RetentionClaim, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return listClaimsLocked(c)
}

func listClaimsLocked(c *Coordinator) ([]RetentionClaim, error) {
	entries, err := os.ReadDir(c.retentionDir)
	if err != nil {
		return nil, err
	}
	var out []RetentionClaim
	for _, d := range entries {
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(c.retentionDir, d.Name()))
		if err != nil {
			return nil, err
		}
		var cl RetentionClaim
		if err := decodeVersionedJSON(raw, &cl); err != nil {
			return nil, fmt.Errorf("claim %s: %w", d.Name(), err)
		}
		out = append(out, cl)
	}
	slices.SortFunc(out, func(a, b RetentionClaim) int { return strings.Compare(a.ClaimID, b.ClaimID) })
	return out, nil
}

// EvictDisposableWorkingMaterial checks backing storage and the caller's
// physical view against the same reconstructible publication before clearing either.
func (c *Coordinator) EvictDisposableWorkingMaterial(ctx context.Context, workerID, viewID, backingDir string, verify func(checkpoint.Manifest) error) (*EvictionReport, error) {
	if verify == nil {
		return nil, fmt.Errorf("%w: missing worker folder check", ErrEvictUnsealedWorkRefused)
	}
	j, err := c.LoadWorkerJournal(workerID)
	if err != nil {
		return nil, err
	}
	if j.LastPublishedCheckpointID == "" || j.ActivePhase != "" {
		return nil, fmt.Errorf("%w: worker=%s checkpoint=%q active_phase=%q",
			ErrEvictUnsealedWorkRefused, workerID, j.LastPublishedCheckpointID, j.ActivePhase)
	}
	claims, err := c.ListClaims()
	if err != nil {
		return nil, err
	}
	for _, cl := range claims {
		if cl.Kind == ClaimUnresolvedSettlement && (cl.WorkerID == workerID || (viewID != "" && cl.ViewID == viewID)) {
			return nil, fmt.Errorf("%w: unresolved settlement claim %s", ErrEvictUnsealedWorkRefused, cl.ClaimID)
		}
	}
	manifest, err := c.VerifyCheckpointReconstructible(ctx, j.LastPublishedCheckpointID)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrEvictUnsealedWorkRefused, err)
	}
	proof, err := c.inspectWorkingStorage(ctx, viewID, backingDir, manifest)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrEvictUnsealedWorkRefused, err)
	}
	if proof == nil {
		return nil, fmt.Errorf("%w: backing dir has unsealed mutations beyond %s", ErrEvictUnsealedWorkRefused, manifest.CheckpointID)
	}

	if err := verify(manifest); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrEvictUnsealedWorkRefused, err)
	}

	var reclaimed int64
	var removed []string
	for _, sub := range []string{"working", "bases"} {
		target := filepath.Join(backingDir, sub)
		reclaimed += dirSizeBytes(target)
		if err := clearDirEntries(target); err != nil {
			return nil, err
		}
		removed = append(removed, target)
	}
	if viewID != "" {
		_ = c.RemoveInventoryEntry("inv-runtime-" + viewID)
	}
	return &EvictionReport{
		WorkerID:       workerID,
		ViewID:         viewID,
		CheckpointID:   manifest.CheckpointID,
		ReclaimedBytes: reclaimed,
		RemovedPaths:   removed,
	}, nil
}
