package progress

import "slices"

// UpdateReceipt is what one progress update did and what it leaves open. The
// request's standing snapshot carries the full checklist, so the receipt does
// not repeat it.
type UpdateReceipt struct {
	// Status is "updated" when the call changed the stored rows.
	Status string `json:"status"`
	// Message states the outcome in the pack's words.
	Message                    string                `json:"message,omitempty"`
	ChangedRows                []Row                 `json:"changed_rows,omitempty"`
	RemovedItemIDs             []string              `json:"removed_item_ids,omitempty"`
	OpenRows                   []Row                 `json:"open_rows"`
	AcknowledgedResults        []string              `json:"acknowledged_results,omitempty"`
	UnaccountedResults         []UnaccountedResult   `json:"unaccounted_results,omitempty"`
	WorkersStoppedWithWorkLeft []string              `json:"workers_stopped_with_work_left,omitempty"`
	SourceArtifact             *VerificationArtifact `json:"source_artifact,omitempty"`
}

// NewUpdateReceipt projects a settled mutation.
func NewUpdateReceipt(result MutationResult, source *VerificationArtifact) UpdateReceipt {
	receipt := UpdateReceipt{
		Status:                     "unchanged",
		ChangedRows:                result.ChangedRows,
		RemovedItemIDs:             result.RemovedItemIDs,
		OpenRows:                   []Row{},
		AcknowledgedResults:        result.AcknowledgedResults,
		WorkersStoppedWithWorkLeft: result.StoppedWithWorkLeft,
		SourceArtifact:             source,
	}
	if result.Updated {
		receipt.Status = "updated"
	}
	for _, row := range result.Snapshot.Rows {
		if row.State == ProgressStatePending {
			receipt.OpenRows = append(receipt.OpenRows, row)
		}
	}
	if result.Snapshot.Reconciliation != nil {
		receipt.UnaccountedResults = slices.Clone(result.Snapshot.Reconciliation.Unaccounted)
	}
	return receipt
}

// MessageFacts are the values the pack's receipt message is written from.
func (r UpdateReceipt) MessageFacts() map[string]any {
	ids := func(rows []Row) []string {
		out := make([]string, 0, len(rows))
		for _, row := range rows {
			out = append(out, row.ID)
		}
		return out
	}
	return map[string]any{
		"changed_ids":    ids(r.ChangedRows),
		"removed_ids":    r.RemovedItemIDs,
		"open_ids":       ids(r.OpenRows),
		"acknowledged":   len(r.AcknowledgedResults),
		"unacknowledged": len(r.UnaccountedResults),
		"rows_changed":   r.Status == "updated",
	}
}

func changedRows(before, after []Row) []Row {
	prior := make(map[string]Row, len(before))
	for _, row := range before {
		prior[row.ID] = row
	}
	var out []Row
	for _, row := range after {
		if old, existed := prior[row.ID]; !existed || !equalRows([]Row{old}, []Row{row}) {
			out = append(out, row)
		}
	}
	return out
}
