package progress

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/textfile"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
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
	Checker        string `json:"checker,omitempty"`
	ActionSelector string `json:"action_selector,omitempty"`
	Kind           string `json:"kind"`
	Selector       string `json:"selector,omitempty"`
	Expected       string `json:"expected,omitempty"`
	Minimum        int    `json:"minimum,omitempty"`
	Maximum        int    `json:"maximum,omitempty"`
}

// VerificationObservation is produced by a host-owned adapter. Caller prose
// and command stdout cannot supply a structural measure or browser assertion.
type VerificationObservation struct {
	InspectionNote string                `json:"inspection_note,omitempty"`
	Mismatch       bool                  `json:"mismatch,omitempty"`
	RefusalCode    string                `json:"refusal_code,omitempty"`
	ReceiptID      string                `json:"receipt_id"`
	Objective      VerificationObjective `json:"objective"`
	Method         string                `json:"method"`
	Selector       string                `json:"selector,omitempty"`
	Observed       string                `json:"observed,omitempty"`
	Count          int                   `json:"count,omitempty"`
	Executed       bool                  `json:"executed,omitempty"`
	Skipped        bool                  `json:"skipped,omitempty"`
}

// VerificationDecision records the outcome for the exact requested subject.
type VerificationDecision struct {
	ReceiptID string                   `json:"receipt_id,omitempty"`
	Status    api.VerificationDecision `json:"status"`
	Reason    string                   `json:"reason,omitempty"`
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
	if len(o.Artifact.Identity) > 2048 || len(o.Artifact.Version) > 512 || len(p.Expected) > 2048 || len(p.Selector) > 2048 || len(p.ActionSelector) > 2048 {
		return errors.New("verification subject or assertion exceeds its limit")
	}
	if p.Kind == "exit_status" {
		n, err := strconv.Atoi(p.Expected)
		if err != nil || n < 0 || n > 255 || strconv.Itoa(n) != p.Expected {
			return errors.New("exit_status expects an integer from 0 through 255")
		}
	}
	if p.Kind == "suite" && p.Expected != "pass" && p.Expected != "fail" {
		return errors.New("a suite expects pass or fail")
	}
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
	d := VerificationDecision{Status: api.VerificationDecisionUnverified}
	if o.Validate() != nil {
		d.Reason = "unavailable_or_stale_subject"
		return d
	}
	if observed.ReceiptID == "" || observed.Objective != o {
		d.Reason = "unrelated_receipt"
		return d
	}
	d.ReceiptID = observed.ReceiptID
	if !observed.Executed && observed.RefusalCode != "" {
		d.Reason = "blocked"
		return d
	}
	if current != o.Artifact {
		d.ReceiptID = ""
		d.Reason = "unavailable_or_stale_subject"
		return d
	}
	if observed.Method == "manual_inspection" {
		d.Reason = "manual_inspection"
		return d
	}
	if observed.Skipped {
		d.Status = api.VerificationDecisionSkipped
		return d
	}
	if !observed.Executed || observed.Selector != o.Predicate.Selector {
		d.Reason = "assertion_not_executed"
		return d
	}
	if observed.Method == "child_exit" && o.Predicate.Kind != "exit_status" && observed.Executed {
		if observed.Observed != "0" {
			d.Status = api.VerificationDecisionFailed
			d.Reason = "checker_failed"
		} else {
			d.Reason = "exit_without_assertion"
		}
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
		if observed.Method != "browser_transition" || (!observed.Mismatch && observed.Observed == "") {
			d.Reason = "no_transition_observed"
			return d
		}
		passed = !observed.Mismatch && observed.Observed == o.Predicate.Expected
	case "suite":
		if observed.Method != "test_suite" || observed.Count < 1 {
			d.Reason = "no_tests_executed"
			return d
		}
		passed = !observed.Mismatch && observed.Observed == o.Predicate.Expected
	case "exit_status":
		if observed.Method != "child_exit" || observed.Observed == "" {
			d.Reason = "no_child_exit_status"
			return d
		}
		passed = !observed.Mismatch && observed.Observed == o.Predicate.Expected
	}
	d.Status = api.VerificationDecisionFailed
	if passed {
		d.Status = api.VerificationDecisionVerified
	}
	return d
}

// ObjectiveSpec contains only caller-declared subject and expectation.
type ObjectiveSpec struct {
	Artifact  VerificationArtifact  `json:"artifact"`
	Predicate VerificationPredicate `json:"predicate"`
}

type VerificationRecord struct {
	DeclaredAt time.Time             `json:"declared_at"`
	Objective  VerificationObjective `json:"objective"`
	Decision   VerificationDecision  `json:"decision"`
	History    []VerificationAttempt `json:"history,omitempty"`
}

type VerificationAttempt struct {
	Observation VerificationObservation `json:"observation"`
	Decision    VerificationDecision    `json:"decision"`
}

func decodeObjective(v any) (*ObjectiveSpec, error) {
	if v == nil {
		return nil, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var spec ObjectiveSpec
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&spec); err != nil {
		return nil, fmt.Errorf("objective: %w", err)
	}
	return &spec, nil
}

func equalRows(a, b []Row) bool {
	return slices.EqualFunc(a, b, func(x, y Row) bool {
		return x.ID == y.ID && x.State == y.State && x.Label == y.Label && reflect.DeepEqual(x.Verification, y.Verification)
	})
}

func applyVerificationEdits(session string, m Mutation, opts ApplyOptions, edit *rowEditOutcome) error {
	declarations := make(map[string]*ObjectiveSpec)
	for i, r := range m.Replace {
		declarations[edit.addedIDs[i]] = r.Objective
	}
	for i, r := range m.Add {
		declarations[edit.addedIDs[i]] = r.Objective
	}
	for _, r := range m.Update {
		declarations[r.ID] = r.Objective
	}
	skip := make(map[string]bool)
	for _, u := range m.Update {
		if u.State != nil && *u.State == ProgressStateNA {
			skip[u.ID] = true
		}
	}
	found := false
	for i := range edit.rows {
		row := &edit.rows[i]
		if spec := declarations[row.ID]; spec != nil {
			objective := VerificationObjective{SessionID: session, TurnID: opts.TurnID, ItemID: row.ID, Artifact: spec.Artifact, Predicate: spec.Predicate}
			if objective.Predicate.Checker != "" {
				objective.Predicate.Checker = textfile.StringSHA256(objective.Predicate.Checker)
			}
			if err := objective.Validate(); err != nil {
				return err
			}
			if row.Verification != nil && row.Verification.Objective != objective {
				return errors.New("verification objective already bound; create a new objective for a changed subject")
			}
			if row.Verification == nil {
				row.Verification = &VerificationRecord{DeclaredAt: time.Now().UTC(), Objective: objective, Decision: VerificationDecision{Status: api.VerificationDecisionUnverified, Reason: "awaiting_receipt"}}
			}
		}
		if skip[row.ID] && row.Verification != nil && row.Verification.Decision.Status == api.VerificationDecisionUnverified {
			next := *row.Verification
			next.Decision = VerificationDecision{Status: api.VerificationDecisionSkipped, Reason: "item_skipped"}
			row.Verification = &next
		}
		if observed := opts.Observation; observed != nil && observed.Objective.ItemID == row.ID {
			if row.Verification == nil || observed.Objective != row.Verification.Objective || observed.ReceiptID == "" {
				return errors.New("verification receipt does not match the scoped objective")
			}
			found = true
			prior := row.Verification
			decision := prior.Objective.Evaluate(opts.CurrentArtifact, *observed)
			duplicate := false
			for _, h := range prior.History {
				if h.Observation.ReceiptID == observed.ReceiptID {
					if h.Observation != *observed {
						return errors.New("conflicting verification receipt")
					}
					duplicate = true
					break
				}
			}
			if !duplicate {
				next := *prior
				next.History = append(slices.Clone(prior.History), VerificationAttempt{Observation: *observed, Decision: decision})
				if decision.Status != api.VerificationDecisionUnverified && decision.Status != api.VerificationDecisionSkipped || prior.Decision.Status != api.VerificationDecisionFailed {
					next.Decision = decision
				}
				row.Verification = &next
			}
		}
	}
	if opts.Observation != nil && !found {
		return errors.New("verification item unavailable")
	}
	return nil
}

func (v *VerificationRecord) summary() *api.ProgressVerification {
	if v == nil {
		return nil
	}
	return &api.ProgressVerification{Status: v.Decision.Status, Reason: v.Decision.Reason, ReceiptID: v.Decision.ReceiptID, Subject: v.Objective.Artifact.Identity, Version: v.Objective.Artifact.Version, Assertion: v.Objective.Predicate.Kind}
}
