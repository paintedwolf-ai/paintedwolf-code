package progress

import (
	"errors"
	"strings"
)

// VerificationObjective is declared before any check may satisfy it. An item ID
// is session-monotonic; program receipts and browser observations also carry the
// initiating turn so that reusing a display ID cannot grant authority.
type VerificationObjective struct {
	SessionID string                `json:"session_id"`
	TurnID    string                `json:"turn_id"`
	ItemID    string                `json:"item_id"`
	Artifact  VerificationArtifact  `json:"artifact"`
	Predicate VerificationPredicate `json:"predicate"`
}

type VerificationArtifact struct {
	Kind     string `json:"kind"`
	Identity string `json:"identity"`
	Version  string `json:"version"`
}

// Selector names the specific transition or suite. For page_count it is empty;
// page count requires structural measurement. An exit expectation is explicit.
type VerificationPredicate struct {
	Kind     string `json:"kind"`
	Selector string `json:"selector,omitempty"`
	Expected string `json:"expected,omitempty"`
	Minimum  int    `json:"minimum,omitempty"`
	Maximum  int    `json:"maximum,omitempty"`
}

// VerificationObservation is produced by a host-owned adapter. Caller prose
// and command stdout cannot supply a structural measure or browser assertion.
type VerificationObservation struct {
	ReceiptID string                `json:"receipt_id"`
	Objective VerificationObjective `json:"objective"`
	Method    string                `json:"method"`
	Selector  string                `json:"selector,omitempty"`
	Observed  string                `json:"observed,omitempty"`
	Count     int                   `json:"count,omitempty"`
	Executed  bool                  `json:"executed,omitempty"`
	Skipped   bool                  `json:"skipped,omitempty"`
}

// VerificationDecision records the outcome for the exact requested subject.
type VerificationDecision struct {
	ReceiptID string `json:"receipt_id,omitempty"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
}

func (o VerificationObjective) Validate() error {
	if o.SessionID == "" || o.TurnID == "" || !IsValidRowID(o.ItemID) || o.Artifact.Identity == "" || o.Artifact.Version == "" {
		return errors.New("verification requires scoped item and versioned artifact")
	}
	switch o.Artifact.Kind {
	case "file", "source_tree", "deployment":
	default:
		return errors.New("unknown verification artifact kind")
	}
	p := o.Predicate
	switch p.Kind {
	case "page_count":
		if o.Artifact.Kind != "file" || p.Minimum < 1 || p.Maximum < p.Minimum || p.Selector != "" || p.Expected != "" {
			return errors.New("page count requires a positive inclusive range and a file")
		}
	case "transition", "suite", "exit_status":
		if strings.TrimSpace(p.Selector) == "" || strings.TrimSpace(p.Expected) == "" || p.Minimum != 0 || p.Maximum != 0 {
			return errors.New("verification requires a specific selector and expected result")
		}
	default:
		return errors.New("unknown verification predicate")
	}
	return nil
}

func (o VerificationObjective) Evaluate(current VerificationArtifact, observed VerificationObservation) VerificationDecision {
	d := VerificationDecision{Status: "unverified"}
	if o.Validate() != nil || current != o.Artifact {
		d.Reason = "unavailable_or_stale_subject"
		return d
	}
	if observed.ReceiptID == "" || observed.Objective != o {
		d.Reason = "unrelated_receipt"
		return d
	}
	d.ReceiptID = observed.ReceiptID
	if observed.Skipped {
		d.Status = "skipped"
		return d
	}
	if !observed.Executed || observed.Selector != o.Predicate.Selector {
		d.Reason = "assertion_not_executed"
		return d
	}
	passed := false
	switch o.Predicate.Kind {
	case "page_count":
		if observed.Method != "structural_pdf" || observed.Count < 1 {
			d.Reason = "no_structural_measurement"
			return d
		}
		passed = observed.Count >= o.Predicate.Minimum && observed.Count <= o.Predicate.Maximum
	case "transition":
		if observed.Method != "browser_transition" || observed.Observed == "" {
			d.Reason = "no_transition_observed"
			return d
		}
		passed = observed.Observed == o.Predicate.Expected
	case "suite":
		if observed.Method != "test_suite" || observed.Count < 1 {
			d.Reason = "no_tests_executed"
			return d
		}
		passed = observed.Observed == o.Predicate.Expected
	case "exit_status":
		if observed.Method != "child_exit" || observed.Observed == "" {
			d.Reason = "no_child_exit_status"
			return d
		}
		passed = observed.Observed == o.Predicate.Expected
	}
	d.Status = "failed"
	if passed {
		d.Status = "verified"
	}
	return d
}
