package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// EffectStatus tracks whether a distinct promotion effect (files vs Git refs) has completed.
type EffectStatus string

// PromotionState identifies the durable state of a promotion record.
type PromotionState string

// ApplyFaultStage identifies a boundary inside a checkpoint promotion.
type ApplyFaultStage string

const (
	EffectCompleted                EffectStatus    = "completed"
	EffectSkipped                  EffectStatus    = "skipped"
	PromotionStateApplied          PromotionState  = "applied"
	ApplyFaultMidFileApply         ApplyFaultStage = "mid_file_apply"
	ApplyFaultAfterFilesBeforeRefs ApplyFaultStage = "after_files_before_refs"
)

// PromotionJournalRecord records a promotion outcome. An applied record exists only after every
// effect happened, and rollback removes it with them.
type PromotionJournalRecord struct {
	TransactionID       string                    `json:"transaction_id"`
	CheckpointID        string                    `json:"checkpoint_id"`
	PreviewID           string                    `json:"preview_id"`
	State               PromotionState            `json:"state"`
	FilePromotionStatus EffectStatus              `json:"file_promotion_status"`
	RefImportStatus     EffectStatus              `json:"ref_import_status"`
	ImportedRefs        map[string]string         `json:"imported_refs,omitempty"`
	MissingCommits      []MissingCommit           `json:"missing_commits,omitempty"`
	AppliedPaths        []layeredfs.QualifiedPath `json:"applied_paths,omitempty"`
	DroppedPaths        []layeredfs.QualifiedPath `json:"dropped_paths,omitempty"`
	TargetRoots         map[string]string         `json:"target_roots,omitempty"`
	UpdatedAt           time.Time                 `json:"updated_at"`
}

// ApplyRequest specifies a validated PromotionPreview to apply.
type ApplyRequest struct {
	TransactionID string
	Preview       *PromotionPreview
	ImportGitRefs bool
	FaultInjector func(stage ApplyFaultStage) error
	// IndexDrops joins ancestor references to a new landing. A replay never
	// derives fresh references from a different plan.
	IndexDrops func(*PromotionJournalRecord) error
}

// ApplyCheckpoint revalidates the preview's target observations and applies its file and ref effects.
// Any failure restores the original target before returning.
func (txn *Transaction) ApplyCheckpoint(ctx context.Context, pr *Promoter, req ApplyRequest) (*PromotionJournalRecord, error) {
	pr.applyMu.Lock()
	defer pr.applyMu.Unlock()
	pr.targets.holdRoots()
	defer pr.targets.releaseRoots()
	rec, err := txn.applyCheckpoint(ctx, pr, req)
	if err != nil {
		return nil, errors.Join(err, txn.rollback(context.WithoutCancel(ctx)))
	}
	return rec, nil
}

func (txn *Transaction) applyCheckpoint(ctx context.Context, pr *Promoter, req ApplyRequest) (*PromotionJournalRecord, error) {
	if txn.closed {
		return nil, errors.New("checkpoint: promotion transaction is closed")
	}
	if len(txn.journal.Targets) > 0 {
		return nil, errAppliedTwice
	}
	if req.Preview == nil {
		return nil, ErrUnresolvedConflict
	}
	m, err := pr.cfg.Store.LoadManifest(req.Preview.CheckpointID)
	if err != nil {
		return nil, err
	}
	txID := req.TransactionID
	if txID == "" {
		txID = "tx-" + m.CheckpointID
	}
	existing, found, err := pr.cfg.Store.LoadPromotionRecord(txID)
	if err != nil {
		return nil, err
	}
	if found && existing.State == PromotionStateApplied {
		return &existing, nil
	}
	if len(req.Preview.Conflicts) > 0 {
		return nil, ErrUnresolvedConflict
	}
	if err := txn.addRoots(appliedRootsForCheckpoint(pr.cfg.TargetRoots, pr.cfg.PrimaryRoot, m, req.Preview.PlannedChanges, req.ImportGitRefs)); err != nil {
		return nil, err
	}
	txn.targets.store = pr.cfg.Store
	storeDir, err := filepath.Abs(pr.cfg.Store.RootDir())
	if err != nil {
		return nil, err
	}
	txn.journal.Checkpoint = &journalCheckpoint{StoreDir: storeDir, ID: m.CheckpointID, WorkerID: m.WorkerID}
	refStatus := EffectSkipped
	if req.ImportGitRefs && m.PrivateGit.HasRefs() {
		if err := pr.cfg.Store.bindPriorRefs(&m, txn.journal.Roots, pr.cfg.PrimaryRoot); err != nil {
			return nil, err
		}
		refStatus = EffectCompleted
		if txn.journal.Refs, err = txn.prepareRefs(ctx, m, pr.cfg.TargetRoots, pr.cfg.PrimaryRoot); err != nil {
			return nil, err
		}
	}
	changes, names, err := txn.canonicalChanges(req.Preview.PlannedChanges)
	if err != nil {
		return nil, err
	}
	if err := txn.addTargets(changes, names); err != nil {
		return nil, err
	}
	promotions, err := filepath.Abs(pr.cfg.Store.promotionsDir)
	if err != nil {
		return nil, err
	}
	records := []string{filepath.Join(promotions, txID+".json"), filepath.Join(promotions, gitImportRecordName(m.WorkerID, m.CheckpointID, ""))}
	for key := range m.PrivateGit.Roots {
		records = append(records, filepath.Join(promotions, gitImportRecordName(m.WorkerID, m.CheckpointID, key)))
	}
	if err := txn.JoinRecords(records...); err != nil {
		return nil, err
	}
	verify := func() error {
		return verifyRecordedPreview(txn.journal.Targets, txn.respelled, pr, req.Preview)
	}
	if err := txn.mutateTargets(ctx, changes, verify, req.FaultInjector); err != nil {
		return nil, err
	}
	if err := txn.reach(StepFilesApplied, ""); err != nil {
		return nil, err
	}
	if req.FaultInjector != nil {
		if err := req.FaultInjector(ApplyFaultAfterFilesBeforeRefs); err != nil {
			return nil, err
		}
	}
	rec := PromotionJournalRecord{
		TransactionID: txID, CheckpointID: m.CheckpointID, PreviewID: req.Preview.PreviewID, State: PromotionStateApplied,
		FilePromotionStatus: EffectCompleted, RefImportStatus: refStatus,
		DroppedPaths: slices.Clone(req.Preview.DroppedPaths), TargetRoots: NormalizeTargetRoots(pr.cfg.TargetRoots), UpdatedAt: time.Now().UTC(),
	}
	for _, change := range req.Preview.PlannedChanges {
		rec.AppliedPaths = append(rec.AppliedPaths, change.Path)
	}
	if refStatus == EffectCompleted {
		rec.ImportedRefs, err = ImportAndValidateCheckpointGitRefs(ctx, GitObjectSources{StoreDir: pr.cfg.Store.RootDir(), Retained: pr.cfg.RetainedGitObjects, resolveGitDirs: txn.verifyRecordedRootGitDirs}, m.CheckpointID, m.WorkerID, m.PrivateGit, pr.cfg.TargetRoots, pr.cfg.PrimaryRoot, txn.cfg.AuthorizedGitDirs...)
		if err != nil {
			return nil, err
		}
		if len(rec.ImportedRefs) == 0 {
			rec.RefImportStatus = EffectSkipped
		}
		if rec.MissingCommits, err = txn.missingInnerCommits(ctx, m, pr.cfg.TargetRoots, pr.cfg.PrimaryRoot); err != nil {
			return nil, err
		}
	}
	if req.IndexDrops != nil && len(rec.DroppedPaths) != 0 {
		if err := req.IndexDrops(&rec); err != nil {
			return nil, err
		}
	}
	if err := pr.savePromotionRecord(rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

// appliedRootsForCheckpoint narrows transaction root locking and identity capture
// to roots that receive planned file changes or Git ref imports.
func appliedRootsForCheckpoint(
	targetRoots map[string]string,
	primaryRoot string,
	m Manifest,
	changes []PlannedChange,
	importGitRefs bool,
) map[string]string {
	used := make(map[string]string, len(targetRoots))
	for _, ch := range changes {
		if dir, ok := targetRoots[ch.Path.RootID]; ok {
			used[ch.Path.RootID] = dir
		}
	}
	if importGitRefs {
		for _, rootID := range m.AffectedRootIDs(primaryRoot) {
			if dir, ok := targetRoots[rootID]; ok {
				used[rootID] = dir
			}
		}
	}
	return used
}

func verifyRecordedPreview(targets []targetUndo, respelled map[layeredfs.QualifiedPath]bool, pr *Promoter, preview *PromotionPreview) error {
	for _, target := range targets {
		if respelled[target.Path] {
			continue
		}
		if obs, ok := preview.TargetObservations[pathKey(target.Path)]; ok && !obs.ExactName {
			if !sameTargetImageAndObservation(target.Before, obs) {
				return fmt.Errorf("%w: path %s:%s changed before apply", ErrStalePreviewTargetChanged, obs.Path.RootID, obs.Path.Rel)
			}
		}
	}
	return pr.RevalidatePreviewTargets(preview)
}

func sameTargetImageAndObservation(img targetImage, obs TargetObservation) bool {
	if img.Kind != obs.Kind || !sameAttributes(img.Xattrs, obs.Xattrs) {
		return false
	}
	switch obs.Kind {
	case layeredfs.EntryAbsent:
		return true
	case layeredfs.EntryRegular:
		return img.SHA256 == obs.SHA256 && img.Size == obs.Size && img.Mode.Perm() == obs.Mode.Perm()
	case layeredfs.EntrySymlink:
		return img.LinkTarget == obs.LinkTarget
	case layeredfs.EntryDirectory:
		return img.Mode.Perm() == obs.Mode.Perm()
	case layeredfs.EntryFIFO, layeredfs.EntrySocket:
		return false
	}
	return false
}

// RevalidatePreviewTargets checks the bound target facts still hold.
func (pr *Promoter) RevalidatePreviewTargets(preview *PromotionPreview) error {
	pr.targets.holdRoots()
	defer pr.targets.releaseRoots()
	plan := newTargetPlan(pr.targets, pr.cfg.ApprovedWritePaths)
	for _, obs := range preview.TargetObservations {
		if obs.ExactName {
			if strings.TrimSpace(pr.targets.roots[obs.Path.RootID]) == "" {
				continue
			}
			cur, err := pr.targets.observeExactTarget(obs.Path)
			if err != nil {
				return err
			}
			if !sameTargetObservation(obs, cur) {
				return fmt.Errorf("%w: path %s:%s changed before apply", ErrStalePreviewTargetChanged, obs.Path.RootID, obs.Path.Rel)
			}
			continue
		}
		target, err := plan.locate(obs.Path)
		if err != nil {
			return err
		}
		if obs.target.RootID != "" && !plan.names.samePlace(obs.target, target) {
			return fmt.Errorf("%w: destination of %s changed", ErrStalePreviewTargetChanged, pathKey(obs.Path))
		}
		cur, err := pr.targets.observeTarget(target)
		if err != nil {
			return err
		}
		if !sameTargetObservation(obs, cur) {
			return fmt.Errorf("%w: path %s:%s changed before apply", ErrStalePreviewTargetChanged, obs.Path.RootID, obs.Path.Rel)
		}
	}
	return plan.names.unknown
}

func sameTargetObservation(a, b TargetObservation) bool {
	if a.Kind != b.Kind || a.Unreadable != b.Unreadable || !sameAttributes(a.Xattrs, b.Xattrs) {
		return false
	}
	if a.Unreadable {
		return a.Mode == b.Mode && a.Size == b.Size && a.ModTime.Equal(b.ModTime)
	}
	switch a.Kind {
	case layeredfs.EntryAbsent:
		return true
	case layeredfs.EntryRegular:
		return a.SHA256 == b.SHA256 && a.Size == b.Size && a.Mode.Perm() == b.Mode.Perm()
	case layeredfs.EntrySymlink:
		return a.LinkTarget == b.LinkTarget
	case layeredfs.EntryDirectory:
		return a.DirEmpty == b.DirEmpty && a.Mode.Perm() == b.Mode.Perm() && a.DirectorySHA256 == b.DirectorySHA256
	default:
	}
	return false
}

// NormalizeTargetRoots canonicalizes target root paths to cleaned absolute paths.
func NormalizeTargetRoots(roots map[string]string) map[string]string {
	if len(roots) == 0 {
		return nil
	}
	out := make(map[string]string, len(roots))
	for id, dir := range roots {
		if id == "" || id != strings.TrimSpace(id) || strings.TrimSpace(dir) == "" {
			continue
		}
		if abs, err := filepath.Abs(dir); err == nil {
			out[id] = filepath.Clean(abs)
		} else {
			out[id] = filepath.Clean(dir)
		}
	}
	return out
}
