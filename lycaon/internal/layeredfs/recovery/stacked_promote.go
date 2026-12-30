package recovery

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

// StackedPromotionRequest specifies parameters for resolving and promoting a stacked child checkpoint.
// Transaction is the promotion it joins; the caller commits it at its own commit fact.
// When Plan is provided, PromoteStackedCheckpoint applies that bound plan without recomposing.
type StackedPromotionRequest struct {
	ChildCheckpointID string
	TargetRoots       map[string]string
	Promoter          *checkpoint.Promoter
	Transaction       *checkpoint.Transaction
	Plan              *StackedPromotionPlan
	Resolutions       map[layeredfs.QualifiedPath]checkpoint.ConflictResolution
	ImportGitRefs     bool
	TransactionID     string
	// CheckAncestorRejected, when set, is called for each ancestor checkpoint in
	// the resolved chain; returning a non-nil error refuses the plan and promotion.
	CheckAncestorRejected func(ctx context.Context, ancestor checkpoint.Manifest) error
}

// StackedPromotionPlan contains the composed effective manifest and three-way preview for a stacked checkpoint.
type StackedPromotionPlan struct {
	ChildCheckpointID     string
	EffectiveCheckpointID string
	ResolvedChain         []string
	LandedAncestors       []string
	UnlandedAncestors     []string
	IncludedAncestorIDs   []string
	EffectiveManifest     checkpoint.Manifest
	Preview               *checkpoint.PromotionPreview
	chainManifests        map[string]checkpoint.Manifest
	ancestorStates        map[string]ancestorLandingState
}

// ResolveStackedPromotionPlan resolves the complete parent checkpoint chain (with deletions, whiteouts,
// and replacements), checks recorded landing receipts + target state to avoid double-applying landed
// parents, and computes a deterministic PromotionPreview relative to trunk bases.
func (c *Coordinator) ResolveStackedPromotionPlan(ctx context.Context, req StackedPromotionRequest) (*StackedPromotionPlan, error) {
	return resolveStackedPromotionPlan(ctx, c, req)
}

func resolveStackedPromotionPlan(ctx context.Context, c *Coordinator, req StackedPromotionRequest) (*StackedPromotionPlan, error) {
	if strings.TrimSpace(req.ChildCheckpointID) == "" || req.Promoter == nil {
		return nil, fmt.Errorf("recovery: ChildCheckpointID and Promoter are required")
	}
	_, newestToOldest, err := c.OpenCheckpointChainLayers(ctx, []string{req.ChildCheckpointID})
	if err != nil {
		return nil, err
	}
	chain := slices.Clone(newestToOldest)
	slices.Reverse(chain)

	chainManifests := make(map[string]checkpoint.Manifest, len(chain))
	ancestorStates := make(map[string]ancestorLandingState)
	var resolvedIDs []string
	for i, m := range chain {
		chainManifests[m.CheckpointID] = m
		resolvedIDs = append(resolvedIDs, m.CheckpointID)
		if i == len(chain)-1 {
			continue
		}
		if req.CheckAncestorRejected != nil {
			if err := req.CheckAncestorRejected(ctx, m); err != nil {
				return nil, err
			}
		}
		hasFact, dropped, hadDirect, err := c.loadCheckpointLandingOutcome(m.CheckpointID)
		if err != nil {
			return nil, err
		}
		if hasFact {
			ancestorStates[m.CheckpointID] = ancestorLandingState{
				landed:    true,
				hadDirect: hadDirect,
				dropped:   dropped,
			}
		}
	}

	type landedPathHistory struct {
		contribs       []checkpoint.ManifestEntry
		contributorIDs []string
	}
	landedHistory := make(map[layeredfs.QualifiedPath]*landedPathHistory)
	for _, m := range chain[:len(chain)-1] {
		st := ancestorStates[m.CheckpointID]
		if !st.landed {
			continue
		}
		for _, e := range m.Entries {
			if st.dropped[e.Path] {
				continue
			}
			hist, exists := landedHistory[e.Path]
			if !exists {
				hist = &landedPathHistory{}
				landedHistory[e.Path] = hist
			}
			hist.contribs = append(hist.contribs, e)
			hist.contributorIDs = append(hist.contributorIDs, m.CheckpointID)
		}
	}
	histories := make([][]checkpoint.ManifestEntry, 0, len(landedHistory))
	for _, hist := range landedHistory {
		histories = append(histories, hist.contribs)
	}
	slices.SortFunc(histories, func(a, b []checkpoint.ManifestEntry) int {
		ap, bp := a[0].Path, b[0].Path
		return strings.Compare(ap.RootID+":"+ap.Rel, bp.RootID+":"+bp.Rel)
	})
	undoneSuffixes, ancestorObservations, err := req.Promoter.ObserveUndonePathHistory(histories)
	if err != nil {
		return nil, err
	}
	undoneEntries := make(map[layeredfs.QualifiedPath]checkpoint.ManifestEntry, len(undoneSuffixes))
	for p, suffix := range undoneSuffixes {
		undoneEntries[p] = suffix.Entry
		hist := landedHistory[p]
		for _, cid := range hist.contributorIDs[suffix.StartIdx:] {
			st := ancestorStates[cid]
			if st.undone == nil {
				st.undone = make(map[layeredfs.QualifiedPath]bool)
			}
			st.undone[p] = true
			ancestorStates[cid] = st
		}
	}

	var landedIDs, unlandedIDs, includedAncestorIDs []string
	seenIncluded := make(map[string]bool)
	addIncluded := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seenIncluded[id] {
			return
		}
		seenIncluded[id] = true
		includedAncestorIDs = append(includedAncestorIDs, id)
	}
	for _, m := range chain[:len(chain)-1] {
		st := ancestorStates[m.CheckpointID]
		if st.landed && len(st.undone) == 0 {
			landedIDs = append(landedIDs, m.CheckpointID)
			continue
		}
		unlandedIDs = append(unlandedIDs, m.CheckpointID)
		addIncluded(m.WorkerID)
		addIncluded(m.TaskID)
	}

	childManifest := chain[len(chain)-1]
	effective := composeEffectiveStackedManifest(childManifest, chain, ancestorStates, undoneEntries)
	if err := saveManifestToCheckpointStore(c, effective); err != nil {
		return nil, err
	}

	preview, err := req.Promoter.Preview(ctx, checkpoint.PreviewRequest{
		CheckpointID:      effective.CheckpointID,
		ExpectedWorkerID:  effective.WorkerID,
		ExpectedTaskID:    effective.TaskID,
		ExpectedProjectID: effective.ProjectID,
		Resolutions:       req.Resolutions,
	})
	if err != nil {
		return nil, err
	}
	preview.BranchCheckpointID = req.ChildCheckpointID
	if preview.TargetObservations == nil && len(ancestorObservations) > 0 {
		preview.TargetObservations = make(map[string]checkpoint.TargetObservation, len(ancestorObservations))
	}
	maps.Copy(preview.TargetObservations, ancestorObservations)
	return &StackedPromotionPlan{
		ChildCheckpointID:     req.ChildCheckpointID,
		EffectiveCheckpointID: effective.CheckpointID,
		ResolvedChain:         resolvedIDs,
		LandedAncestors:       landedIDs,
		UnlandedAncestors:     unlandedIDs,
		IncludedAncestorIDs:   includedAncestorIDs,
		EffectiveManifest:     effective,
		Preview:               preview,
		chainManifests:        chainManifests,
		ancestorStates:        ancestorStates,
	}, nil
}

// PromoteStackedCheckpoint resolves the stacked promotion plan and applies its file and ref changes
// through the one promotion transaction, with landing receipts for the child and any folded ancestors
// as records of that transaction. A failure restores the original target and leaves no receipt.
func (c *Coordinator) PromoteStackedCheckpoint(ctx context.Context, req StackedPromotionRequest) (*checkpoint.PromotionJournalRecord, error) {
	if req.Transaction == nil {
		return nil, fmt.Errorf("recovery: a stacked promotion joins a transaction")
	}
	if err := injectFault(c, PhaseFilePromotion, "promote_start"); err != nil {
		return nil, errors.Join(err, req.Transaction.Rollback(context.WithoutCancel(ctx)))
	}
	plan := req.Plan
	if plan == nil {
		var err error
		plan, err = c.ResolveStackedPromotionPlan(ctx, req)
		if err != nil {
			return nil, errors.Join(err, req.Transaction.Rollback(context.WithoutCancel(ctx)))
		}
	}
	workerID := plan.EffectiveManifest.WorkerID
	if err := recordPromotionTransition(c, workerID, StateBegin, req.ChildCheckpointID, "promote_stacked"); err != nil {
		return nil, errors.Join(err, req.Transaction.Rollback(context.WithoutCancel(ctx)))
	}
	// The claim is durable before any target changes, and only settlement releases it, so a failed
	// promotion's whole chain stays available for repair.
	if err := c.AcquireClaim(RetentionClaim{
		ClaimID:       stackedPromotionClaim(req.ChildCheckpointID),
		Kind:          ClaimPromotion,
		HolderID:      req.ChildCheckpointID,
		WorkerID:      workerID,
		CheckpointIDs: plan.ResolvedChain,
	}); err != nil {
		return nil, errors.Join(err, req.Transaction.Rollback(context.WithoutCancel(ctx)))
	}
	txID := req.TransactionID
	if txID == "" {
		txID = "tx-" + req.ChildCheckpointID
	}
	rec, err := req.Transaction.ApplyCheckpoint(ctx, req.Promoter, checkpoint.ApplyRequest{
		TransactionID: txID,
		Preview:       plan.Preview,
		ImportGitRefs: req.ImportGitRefs,
		FaultInjector: func(stage checkpoint.ApplyFaultStage) error {
			if stage == checkpoint.ApplyFaultMidFileApply {
				return injectFault(c, PhaseFilePromotion, "mid_file_apply")
			}
			if stage == checkpoint.ApplyFaultAfterFilesBeforeRefs {
				return injectFault(c, PhaseRefImport, "before_ref_import")
			}
			return nil
		},
	})
	if err != nil {
		return nil, errors.Join(err, recordPromotionTransition(c, workerID, StateFailed, req.ChildCheckpointID, "promote_stacked"))
	}
	if err := c.recordStackedLandings(req, plan, rec); err != nil {
		return nil, errors.Join(err, req.Transaction.Rollback(context.WithoutCancel(ctx)), recordPromotionTransition(c, workerID, StateFailed, req.ChildCheckpointID, "promote_stacked"))
	}
	return rec, nil
}

func (c *Coordinator) recordStackedLandings(req StackedPromotionRequest, plan *StackedPromotionPlan, rec *checkpoint.PromotionJournalRecord) error {
	landed := append(append([]string(nil), plan.UnlandedAncestors...), req.ChildCheckpointID)
	paths := make([]string, 0, len(landed))
	for _, id := range landed {
		path, err := filepath.Abs(filepath.Join(c.landingsDir, id+".json"))
		if err != nil {
			return err
		}
		paths = append(paths, path)
	}
	if err := req.Transaction.JoinRecords(paths...); err != nil {
		return err
	}
	droppedInTx := make(map[layeredfs.QualifiedPath]bool, len(rec.DroppedPaths))
	for _, p := range rec.DroppedPaths {
		droppedInTx[p] = true
	}
	inEffective := make(map[layeredfs.QualifiedPath]bool, len(plan.EffectiveManifest.Entries))
	for _, e := range plan.EffectiveManifest.Entries {
		inEffective[e.Path] = true
	}
	recordedTargets := checkpoint.NormalizeTargetRoots(req.TargetRoots)
	for _, landedCP := range landed {
		m, ok := plan.chainManifests[landedCP]
		if !ok {
			var err error
			m, err = c.cfg.CheckpointStore.LoadManifest(landedCP)
			if err != nil {
				return err
			}
		}
		st := plan.ancestorStates[landedCP]
		droppedForCP := resolvedDroppedForCheckpoint(m, st, inEffective, droppedInTx)
		if err := c.RecordCheckpointLanded(LandingReceipt{
			FormatVersion:         FormatVersion,
			CheckpointID:          landedCP,
			TransactionID:         rec.TransactionID,
			WorkerID:              m.WorkerID,
			TaskID:                m.TaskID,
			ProjectID:             m.ProjectID,
			ParentCheckpoints:     m.ParentCheckpoints,
			TargetRoots:           recordedTargets,
			ImportedRefs:          rec.ImportedRefs,
			DroppedPaths:          droppedForCP,
			IncludesDirectLanding: st.hadDirect,
			LandedAt:              time.Now().UTC(),
		}); err != nil {
			return err
		}
	}
	return nil
}

func resolvedDroppedForCheckpoint(
	m checkpoint.Manifest,
	st ancestorLandingState,
	inEffective map[layeredfs.QualifiedPath]bool,
	droppedInTx map[layeredfs.QualifiedPath]bool,
) []layeredfs.QualifiedPath {
	nextDropped := make(map[layeredfs.QualifiedPath]bool)
	if st.landed {
		for _, e := range m.Entries {
			if st.dropped[e.Path] {
				nextDropped[e.Path] = true
			}
		}
		for p := range st.undone {
			if droppedInTx[p] {
				nextDropped[p] = true
			} else {
				delete(nextDropped, p)
			}
		}
	} else {
		for _, e := range m.Entries {
			if inEffective[e.Path] && droppedInTx[e.Path] {
				nextDropped[e.Path] = true
			}
		}
	}
	if len(nextDropped) == 0 {
		return nil
	}
	out := make([]layeredfs.QualifiedPath, 0, len(nextDropped))
	for p := range nextDropped {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b layeredfs.QualifiedPath) int {
		return strings.Compare(a.RootID+":"+a.Rel, b.RootID+":"+b.Rel)
	})
	return out
}

// SettleStackedPromotion closes a stacked promotion once its commit fact is durable.
func (c *Coordinator) SettleStackedPromotion(childCheckpointID string) error {
	m, err := c.cfg.CheckpointStore.LoadManifest(childCheckpointID)
	if err != nil {
		return err
	}
	if err := c.ReleaseClaim(stackedPromotionClaim(childCheckpointID)); err != nil {
		return err
	}
	return recordPromotionTransition(c, m.WorkerID, StateCommitted, childCheckpointID, "promote_stacked")
}

func stackedPromotionClaim(childCheckpointID string) string {
	return "claim-promote-" + childCheckpointID
}

// recordPromotionTransition journals a promotion of a worker that has a journal; a checkpoint can
// outlive its worker's journal once that worker's own result was released.
func recordPromotionTransition(c *Coordinator, workerID string, state TransitionState, checkpointID, op string) error {
	err := c.RecordTransition(workerID, "", PhaseFilePromotion, state, checkpointID, op, nil, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}


func saveManifestToCheckpointStore(c *Coordinator, m checkpoint.Manifest) error {
	cpDir := filepath.Join(c.cfg.CheckpointStore.RootDir(), "checkpoints", m.CheckpointID)
	if err := os.MkdirAll(cpDir, 0o700); err != nil {
		return err
	}
	return writeAtomicJSON(c, cpDir, "manifest.json", m)
}
