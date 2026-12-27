package projectsource

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

// A successful restore consumes a particular move. The name can be
// reused; even a new hard link to the restored file is not ours to delete.
type consumedCopy uint8

const (
	copyUnverified consumedCopy = iota + 1
	copyAbsent
)

func validRecoveryReceipt(plan *sourceMutationPlan, key string) bool {
	return key != "" && plan.Disposal == sourceDisposalDiscard && nativeTrashReceiptRecorded(plan) &&
		plan.NativeTrash.RecoveryKey == key && filepath.IsAbs(plan.RootPath) &&
		plan.NativeTrash.Receipt.Path == filepath.Join(settingsoverlay.RecoveryDir(plan.RootPath), recoverySlotName(key))
}

func validRecoveryMove(row *sourceMutationRow) bool {
	plan := &row.Plan
	return row.Status == SourceMutationCommitted && plan.Kind == sourcePlanDelete &&
		plan.ProjectID == row.ProjectID && plan.DeleteStarted && validRecoveryReceipt(plan, row.ID) &&
		fspath.SameEntryAcrossRestart(plan.DeleteIdentity, plan.NativeTrash.Receipt.Identity)
}

func moveHistoryID(row *sourceMutationRow) string {
	if row.Plan.HistoryEntryID != "" {
		return row.Plan.HistoryEntryID
	}
	return row.ID
}

// After Redo only the Undo plan points at the new move. The opposite
// plan can still describe the previously restored entry.
func historyMoveMatches(e *sourceHistoryEntry, moves map[string]*sourceMutationRow) bool {
	undo, redo := &e.UndoPlan, &e.RedoPlan
	if undo.Kind == "" || redo.Kind == "" || undo.ProjectID != e.ProjectID || redo.ProjectID != e.ProjectID {
		return false
	}
	if e.Kind != "delete" && undo.Disposal != sourceDisposalDiscard && redo.Disposal != sourceDisposalDiscard {
		return true
	}
	if e.Kind != "delete" || undo.Kind != sourcePlanRestore || redo.Kind != sourcePlanDelete {
		return false
	}
	if undo.NativeTrash == nil && redo.NativeTrash == nil {
		return undo.RecoveryCount > 0 && redo.RecoveryCount > 0 && undo.RecoveryID != "" && undo.RecoveryID == redo.RecoveryID
	}
	if undo.NativeTrash == nil || redo.NativeTrash == nil || !validRecoveryReceipt(undo, undo.NativeTrash.RecoveryKey) || !validRecoveryReceipt(redo, redo.NativeTrash.RecoveryKey) {
		return false
	}
	if e.State == "undone" {
		return true
	}
	row := moves[undo.NativeTrash.RecoveryKey]
	if row == nil {
		// Retention can retire a journal record after physical reclamation.
		return undo.NativeTrash.Reclaimed
	}
	return moveHistoryID(row) == e.ID && row.ProjectID == e.ProjectID &&
		(row.ID == e.ID || row.Plan.HistoryTransition == "redo") &&
		row.Plan.RootID == undo.RootID && row.Plan.Path == undo.Path &&
		row.Plan.NativeTrash.Receipt == undo.NativeTrash.Receipt &&
		row.Plan.NativeTrash.Reclaimed == undo.NativeTrash.Reclaimed
}

// Check both directions before quota selection. In particular a stale Undo
// can still name a valid earlier journal row after another deletion.
func (p *recoveryPass) checkHistory(entries []*sourceHistoryEntry, records []*sourceMutationRow) {
	moves := make(map[string]*sourceMutationRow)
	type restoredKey struct{ project, move string }
	restored := make(map[restoredKey]bool)
	for _, row := range records {
		plan := &row.Plan
		if row.Status != SourceMutationCommitted || plan.Disposal != sourceDisposalDiscard {
			continue
		}
		if plan.NativeTrash == nil {
			if !plan.Unrecoverable && plan.RecoveryCount <= 0 {
				p.hold(row.ProjectID, row.ID, errors.New("missing recovery account"))
			}
			continue
		}
		switch plan.Kind {
		case sourcePlanDelete:
			if !validRecoveryMove(row) {
				p.hold(row.ProjectID, row.ID, errors.New("incomplete recovery receipt"))
				continue
			}
			moves[row.ID] = row
		case sourcePlanRestore:
			key := plan.NativeTrash.RecoveryKey
			if !validRecoveryReceipt(plan, key) {
				p.hold(row.ProjectID, row.ID, errors.New("incomplete restore receipt"))
				continue
			}
			restored[restoredKey{row.ProjectID, key}] = true
		}
	}
	history := make(map[string]*sourceHistoryEntry)
	for _, entry := range entries {
		if !historyMoveMatches(entry, moves) {
			p.hold(entry.ProjectID, entry.ID, errors.New("incomplete recovery history"))
		}
		history[entry.ID] = entry
	}
	p.consumed = make(map[string]consumedCopy)
	p.reclaiming = make(map[string]bool)
	for _, row := range moves {
		if p.held[row.ProjectID] || row.Plan.NativeTrash.Reclaimed {
			continue
		}
		entry := history[moveHistoryID(row)]
		wasRestored := restored[restoredKey{row.ProjectID, row.ID}]
		if entry == nil && !wasRestored {
			continue
		}
		if entry != nil && entry.State == "applied" && entry.UndoPlan.NativeTrash != nil && entry.UndoPlan.NativeTrash.RecoveryKey == row.ID {
			// A crash can leave only the history projection marked. Decide
			// the quota again until the journal confirms retirement.
			p.reclaiming[entry.ID] = entry.UndoPlan.NativeTrash.Reclaiming && row.Plan.NativeTrash.Reclaiming
			if wasRestored {
				p.hold(row.ProjectID, row.ID, errors.New("undo names a consumed recovery copy"))
			}
			continue
		}
		p.consumed[row.ID] = copyUnverified
		_, err := fspath.EntryIdentity(row.Plan.NativeTrash.Receipt.Path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			p.consumed[row.ID] = copyAbsent
		case err != nil:
			p.err = errors.Join(p.err, fmt.Errorf("inspect consumed recovery copy %s: %w", row.ID, err))
		default:
			p.hold(row.ProjectID, row.ID, errors.New("unaccounted recovery copy"))
		}
	}
}

func (p *recoveryPass) active(entry *sourceHistoryEntry) bool {
	plan := &entry.UndoPlan
	return entry.State == "applied" && plan.Disposal == sourceDisposalDiscard &&
		plan.NativeTrash != nil && !plan.NativeTrash.Reclaimed && !p.reclaiming[entry.ID]
}
