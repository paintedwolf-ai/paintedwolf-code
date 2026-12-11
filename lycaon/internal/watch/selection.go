package watch

import awaitstore "github.com/lycaon/lycaon/internal/await"

// SelectRequest asks to either claim ready matches/terminal states in-turn or install an armed wait lease.
type SelectRequest struct {
	Owner        Owner
	Handles      []string
	ParkLease    awaitstore.Lease
	AllowPark    bool
	DirectWinner *awaitstore.Condition
}

// SelectResult describes either an immediate delivery or an armed wait lease.
type SelectResult struct {
	// SelectedConditions are the registered predicates behind the authorized handles.
	SelectedConditions []awaitstore.Condition `json:"-"`
	Parked             bool                   `json:"parked"`
	DeliveryID         string                 `json:"delivery_id,omitempty"`
	Matches            []RecordedMatch        `json:"matches,omitempty"`
	Terminal           *TerminalSelection     `json:"terminal,omitempty"`
	ActiveHandles      []string               `json:"active_handles,omitempty"`
	Lease              awaitstore.Lease       `json:"-"`
	Winner             awaitstore.Condition   `json:"winner,omitempty"`
	OverflowNotice     *OverflowSummary       `json:"overflow,omitempty"`
}

// TerminalSelection reports a selected handle that ended without undelivered matches.
type TerminalSelection struct {
	Handle    string          `json:"handle"`
	Outcome   TerminalOutcome `json:"outcome"`
	ReceiptID string          `json:"receipt_id,omitempty"`
}
