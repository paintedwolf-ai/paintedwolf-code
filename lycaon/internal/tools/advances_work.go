package tools

import "github.com/lycaon/lycaon/internal/recordrelations"

// AdvancesWork reports whether this call's outcome moved the work forward.
// A call that explicitly advanced the plan wins; a call whose only recorded
// effect is non-advancing plan bookkeeping does not advance; any other real
// effect (such as changing a project file, a user database, or another
// relation) still counts as advancing.
func (o *ToolInvocationOut) AdvancesWork() bool {
	if o == nil {
		return true
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.Facts.WorkflowAdvanced != nil && *o.Facts.WorkflowAdvanced {
		return true
	}
	if o.hasOtherWorkEffectLocked() {
		return true
	}
	if o.Facts.WorkflowAdvanced != nil {
		return *o.Facts.WorkflowAdvanced
	}
	if o.onlyPlanRowWritesLocked() {
		return false
	}
	return true
}

func (o *ToolInvocationOut) hasOtherWorkEffectLocked() bool {
	if o.filesChanged || o.OverlayPromotion != nil || len(o.changedDatabases) > 0 ||
		len(o.workerStarts) > 0 || len(o.notes) > 0 || o.TurnEffect != nil ||
		o.WorkerReport != nil || o.pendingLanding || o.Process != nil ||
		o.Completion != nil || len(o.Command.Signaled) > 0 || len(o.Command.EndedJobs) > 0 {
		return true
	}
	for _, rel := range o.recordsWritten {
		if !isPlanProgressRelation(recordrelations.Name(rel)) {
			return true
		}
	}
	for _, w := range o.Facts.RowWrites {
		if w.Changed > 0 && !isPlanProgressRelation(w.Relation) {
			return true
		}
	}
	return false
}

func (o *ToolInvocationOut) onlyPlanRowWritesLocked() bool {
	if len(o.Facts.RowWrites) == 0 && len(o.recordsWritten) == 0 {
		return false
	}
	for _, rel := range o.recordsWritten {
		if !isPlanProgressRelation(recordrelations.Name(rel)) {
			return false
		}
	}
	for _, w := range o.Facts.RowWrites {
		if !isPlanProgressRelation(w.Relation) {
			return false
		}
	}
	return true
}

func isPlanProgressRelation(rel recordrelations.Name) bool {
	return rel == recordrelations.Plan || rel == recordrelations.PlanChecks || rel == recordrelations.ResultAcknowledgements
}
