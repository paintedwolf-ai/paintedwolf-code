package checkpoint

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// LandedEntry is the file or link at one end of a promotion. The body is
// the immutable input to the writer. Links carry their own text.
type LandedEntry struct {
	Kind       layeredfs.EntryKind
	Body       []byte
	SHA256     string
	Size       int64
	LinkTarget string
}

type LandedChange struct{ Before, After LandedEntry }

func (image targetImage) landedEntry() LandedEntry {
	return LandedEntry{Kind: image.Kind, Body: image.body, SHA256: image.SHA256, Size: image.Size, LinkTarget: image.LinkTarget}
}

// Verify the published result before closing it. The record comes from the
// transaction, never from the destination of a link or a later writer.
func observeLanding(ctx context.Context, txn *Transaction, read func(map[string]LandedChange) error, working bool) error {
	var changes map[string]LandedChange
	if read != nil {
		changes = make(map[string]LandedChange)
	}
	for _, target := range txn.journal.Targets {
		after := target.After
		if err := context.Cause(ctx); err != nil {
			return err
		}
		placement, asked := txn.requested[target.Path]
		current, err := txn.captureTarget(target.Path)
		if err != nil {
			return err
		}
		if working {
			after.Mode = after.workingMode()
		}
		if !sameTarget(current, after) {
			return fmt.Errorf("%w: %s", ErrStalePreviewTargetChanged, pathKey(target.Path))
		}
		if source := placement.change.HardLinkSource; source != nil {
			peer, err := txn.captureTarget(*source)
			if err != nil {
				return err
			}
			if current.identity == "" || current.identity != peer.identity {
				return fmt.Errorf("%w: hard link %s", ErrStalePreviewTargetChanged, pathKey(target.Path))
			}
		}
		if changes == nil || !asked {
			continue
		}
		before := target.Before
		if before.Kind == layeredfs.EntryRegular {
			var kept keptBody
			if _, _, err := txn.targets.copyContent(&kept, txn.originalContent(target.Path, before)); err != nil {
				return err
			}
			before.body = kept.bytes()
		}
		name := filepath.Join(txn.targets.roots[placement.asked.RootID], placement.asked.Rel)
		changes[name] = LandedChange{Before: before.landedEntry(), After: after.landedEntry()}
	}
	if changes != nil {
		return read(changes)
	}
	return nil
}

// FinishLanding checks the effect after the caller has prepared its records,
// while every target is still accessible, then installs final permissions.
func FinishLanding(ctx context.Context, txn *Transaction, preview *PromotionPreview) error {
	if preview != nil && len(preview.PlannedChanges) > 0 && len(txn.journal.Targets) == 0 {
		return fmt.Errorf("%w: landing has no recorded targets", ErrStalePreviewTargetChanged)
	}
	roots, err := txn.rootIdentities()
	if err != nil {
		return err
	}
	if !maps.EqualFunc(roots, txn.journal.Roots, sameRoot) {
		return ErrStalePreviewTargetChanged
	}
	if preview != nil {
		if err := verifyKeptTargets(txn, preview); err != nil {
			return err
		}
	}
	if err := observeLanding(ctx, txn, nil, txn.permissionsPending); err != nil {
		return err
	}
	if txn.permissionsPending {
		if err := txn.finishPermissions(); err != nil {
			return err
		}
		txn.permissionsPending = false
	}
	return nil
}

func verifyKeptTargets(txn *Transaction, preview *PromotionPreview) error {
	plan := newTargetPlan(txn.targets, txn.cfg.ApprovedWritePaths)
	for _, obs := range preview.TargetObservations {
		if obs.ExactName || replacedParent(txn, obs.Path) {
			continue
		}
		target, err := plan.locate(obs.Path)
		if err != nil {
			return err
		}
		if obs.target.RootID != "" && !plan.names.samePlace(obs.target, target) {
			return fmt.Errorf("%w: destination of %s changed", ErrStalePreviewTargetChanged, pathKey(obs.Path))
		}
		if _, recorded := txn.index[target]; recorded {
			continue
		}
		if obs.Unreadable {
			current, err := txn.targets.observeTarget(target)
			if err != nil {
				return err
			}
			if !sameTargetObservation(obs, current) {
				return fmt.Errorf("%w: kept %s", ErrStalePreviewTargetChanged, pathKey(obs.Path))
			}
			continue
		}
		current, err := txn.captureTarget(target)
		if err != nil {
			return err
		}
		if !sameTargetImageAndObservation(current, obs) {
			return fmt.Errorf("%w: kept %s", ErrStalePreviewTargetChanged, pathKey(obs.Path))
		}
	}
	return plan.names.unknown
}

func replacedParent(txn *Transaction, path layeredfs.QualifiedPath) bool {
	for parent := range foldersAbove(path) {
		if index, ok := txn.index[parent]; ok && txn.journal.Targets[index].After.Kind != layeredfs.EntryDirectory {
			return true
		}
	}
	return false
}
