package projectsource

import (
	"errors"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

func validRecoveryReceipt(plan *sourceMutationPlan, key string) bool {
	return key != "" && plan.Disposal == sourceDisposalDiscard && nativeTrashReceiptRecorded(plan) &&
		plan.NativeTrash.RecoveryKey == key && filepath.IsAbs(plan.RootPath) &&
		plan.NativeTrash.Receipt.Path == filepath.Join(settingsoverlay.RecoveryDir(plan.RootPath), recoverySlotName(key))
}

func validRecoveryMove(row *sourceMutationRow) bool {
	plan := &row.Plan
	return row.Status == SourceMutationCommitted && plan.Kind == sourcePlanDelete && row.Kind == string(plan.Kind) &&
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
		// A published restore can diverge before commit. Its action
		// is then unavailable and its settled move can expire.
		return undo.NativeTrash.Reclaimed || e.Unavailable
	}
	return (!row.Plan.NativeTrash.PutBack || e.Unavailable) && moveHistoryID(row) == e.ID && row.ProjectID == e.ProjectID &&
		(row.ID == e.ID || row.Plan.HistoryTransition == "redo") &&
		row.Plan.RootID == undo.RootID && row.Plan.Path == undo.Path &&
		row.Plan.NativeTrash.Receipt == undo.NativeTrash.Receipt &&
		row.Plan.NativeTrash.Reclaimed == undo.NativeTrash.Reclaimed
}

func (p *recoveryPass) checkHistory(entries []*sourceHistoryEntry, records []*sourceMutationRow) {
	p.moves = make(map[string]*sourceMutationRow)
	for _, row := range records {
		plan := &row.Plan
		if row.Status != SourceMutationCommitted || plan.Kind != sourcePlanDelete || plan.Disposal != sourceDisposalDiscard {
			continue
		}
		if plan.NativeTrash == nil {
			if !plan.Unrecoverable && plan.RecoveryCount <= 0 {
				p.hold(row.ProjectID, row.ID, errors.New("missing recovery account"))
			}
			continue
		}
		if !validRecoveryMove(row) {
			p.hold(row.ProjectID, row.ID, errors.New("incomplete recovery receipt"))
			continue
		}
		p.moves[row.ID] = row
	}
	history := make(map[string]*sourceHistoryEntry)
	for _, entry := range entries {
		if !historyMoveMatches(entry, p.moves) {
			p.hold(entry.ProjectID, entry.ID, errors.New("incomplete recovery history"))
		}
		history[entry.ID] = entry
	}
	for _, row := range p.moves {
		if p.held[row.ProjectID] || !row.Plan.NativeTrash.canRetire() {
			continue
		}
		entry := history[moveHistoryID(row)]
		if entry == nil {
			continue
		}
		if entry.State != "applied" || entry.UndoPlan.NativeTrash == nil || entry.UndoPlan.NativeTrash.RecoveryKey != row.ID {
			p.hold(row.ProjectID, row.ID, errors.New("unaccounted recovery copy"))
		}
	}
}

func (p *recoveryPass) active(entry *sourceHistoryEntry) bool {
	plan := &entry.UndoPlan
	if entry.State != "applied" || plan.Disposal != sourceDisposalDiscard || plan.NativeTrash == nil {
		return false
	}
	move := p.moves[plan.NativeTrash.RecoveryKey]
	if move == nil {
		return false
	}
	// A crash can leave only the history projection marked. The
	// journal decides whether the copy is still available to quota.
	trash := move.Plan.NativeTrash
	return trash.canRetire() && !trash.Reclaiming
}
