package progress

import "slices"

// RequestSnapshot projects the model-visible session progress state without internal UUIDs or hashes.
type RequestSnapshot struct {
	ScopeSessionID         string              `json:"scope_session_id"`
	Rows                   []RequestRow        `json:"rows"`
	Summary                Summary             `json:"summary"`
	InitializationRequired bool                `json:"initialization_required"`
	UnaccountedResults     []UnaccountedResult `json:"unaccounted_results"`
}

// RequestRow is a plan item with the ID that its row in the plan table has.
type RequestRow struct {
	ID           uint64              `json:"id"`
	State        string              `json:"state"`
	Label        string              `json:"label"`
	Verification *VerificationRecord `json:"verification,omitempty"`
}

// OpenItem returns the ID of the first pending item, or 0.
func (s RequestSnapshot) OpenItem() uint64 {
	for _, row := range s.Rows {
		if row.State == ProgressStatePending {
			return row.ID
		}
	}
	return 0
}

// ForRequest formats snapshot for the turn state.
func ForRequest(scope string, snapshot Snapshot) (RequestSnapshot, error) {
	rows := make([]RequestRow, len(snapshot.Rows))
	for i, row := range snapshot.Rows {
		number, err := ItemNumber(row.ID)
		if err != nil {
			return RequestSnapshot{}, err
		}
		rows[i] = RequestRow{ID: number, State: row.State, Label: row.Label, Verification: row.Verification}
	}
	unaccounted := []UnaccountedResult{}
	if snapshot.Reconciliation != nil && len(snapshot.Reconciliation.Unaccounted) > 0 {
		unaccounted = slices.Clone(snapshot.Reconciliation.Unaccounted)
	}
	return RequestSnapshot{
		ScopeSessionID:         scope,
		Rows:                   rows,
		Summary:                snapshot.Summary(),
		InitializationRequired: snapshot.Missing(),
		UnaccountedResults:     unaccounted,
	}, nil
}
