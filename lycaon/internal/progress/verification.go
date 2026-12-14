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

// VerificationArtifactKind names what an objective's artifact is. The
// update_progress tool schema offers these values.
type VerificationArtifactKind string

const (
	ArtifactFile       VerificationArtifactKind = "file"
	ArtifactSourceTree VerificationArtifactKind = "source_tree"
	ArtifactDeployment VerificationArtifactKind = "deployment"
)

// verificationArtifactKinds are every artifact kind an objective may name.
var verificationArtifactKinds = []VerificationArtifactKind{ArtifactFile, ArtifactSourceTree, ArtifactDeployment}

// VerificationPredicateKind names an objective's check. The update_progress
// tool schema offers these values.
type VerificationPredicateKind string

const (
	PredicatePageCount  VerificationPredicateKind = "page_count"
	PredicateTransition VerificationPredicateKind = "transition"
	PredicateSuite      VerificationPredicateKind = "suite"
	PredicateExitStatus VerificationPredicateKind = "exit_status"
)

// VerificationMethod names the host adapter that produced an observation.
type VerificationMethod string

const (
	MethodManualInspection  VerificationMethod = "manual_inspection"
	MethodStructuralPDF     VerificationMethod = "structural_pdf"
	MethodBrowserTransition VerificationMethod = "browser_transition"
	MethodTestSuite         VerificationMethod = "test_suite"
	MethodChildExit         VerificationMethod = "child_exit"
)

// verificationPredicates declares each check: the adapter whose observation
// can satisfy it and the reason recorded when none did.
var verificationPredicates = map[VerificationPredicateKind]struct {
	method     VerificationMethod
	unobserved string
}{
	PredicatePageCount:  {MethodStructuralPDF, "no_structural_measurement"},
	PredicateTransition: {MethodBrowserTransition, "no_transition_observed"},
	PredicateSuite:      {MethodTestSuite, "no_tests_executed"},
	PredicateExitStatus: {MethodChildExit, "no_child_exit_status"},
}

type VerificationArtifact struct {
	Kind     VerificationArtifactKind `json:"kind"`
	Identity string                   `json:"identity"`
	Version  string                   `json:"version"`
}

// Selector names the specific transition or suite. For page_count it is empty;
// page count requires structural measurement. An exit expectation is explicit.
type VerificationPredicate struct {
	Checker        string                    `json:"checker,omitempty"`
	ActionSelector string                    `json:"action_selector,omitempty"`
	Kind           VerificationPredicateKind `json:"kind"`
	Selector       string                    `json:"selector,omitempty"`
	Expected       string                    `json:"expected,omitempty"`
	Minimum        int                       `json:"minimum,omitempty"`
	Maximum        int                       `json:"maximum,omitempty"`
}

// VerificationObservation is produced by a host-owned adapter. Caller prose
// and command stdout cannot supply a structural measure or browser assertion.
type VerificationObservation struct {
	InspectionNote string                `json:"inspection_note,omitempty"`
	Mismatch       bool                  `json:"mismatch,omitempty"`
	ReceiptID      string                `json:"receipt_id"`
	Objective      VerificationObjective `json:"objective"`
	Method         VerificationMethod    `json:"method"`
	Selector       string                `json:"selector,omitempty"`
	Observed       string                `json:"observed,omitempty"`
	Count          int                   `json:"count,omitempty"`
	Executed       bool                  `json:"executed,omitempty"`
	Skipped        bool                  `json:"skipped,omitempty"`
}

// VerificationStatus is the outcome of one verification objective.
type VerificationStatus string

const (
	VerificationUnverified VerificationStatus = "unverified"
	VerificationSkipped    VerificationStatus = "skipped"
	VerificationFailed     VerificationStatus = "failed"
	VerificationVerified   VerificationStatus = "verified"
)

// VerificationDecision records the outcome for the exact requested subject.
type VerificationDecision struct {
	ReceiptID string             `json:"receipt_id,omitempty"`
	Status    VerificationStatus `json:"status"`
	Reason    string             `json:"reason,omitempty"`
}

func (o VerificationObjective) Validate() error {
	if o.SessionID == "" || o.TurnID == "" || !IsValidRowID(o.ItemID) || o.Artifact.Identity == "" || o.Artifact.Version == "" {
		return errors.New("verification requires scoped item and versioned artifact")
	}
	if !slices.Contains(verificationArtifactKinds, o.Artifact.Kind) {
		return errors.New("unknown verification artifact kind")
	}
	p := o.Predicate
	if len(o.Artifact.Identity) > 2048 || len(o.Artifact.Version) > 512 || len(p.Expected) > 2048 || len(p.Selector) > 2048 || len(p.ActionSelector) > 2048 {
		return errors.New("verification subject or assertion exceeds its limit")
	}
	if p.Kind == PredicateExitStatus {
		n, err := strconv.Atoi(p.Expected)
		if err != nil || n < 0 || n > 255 || strconv.Itoa(n) != p.Expected {
			return errors.New("exit_status expects an integer from 0 through 255")
		}
	}
	if p.Kind == PredicateSuite && p.Expected != "pass" && p.Expected != "fail" {
		return errors.New("a suite expects pass or fail")
	}
	switch p.Kind {
	case PredicatePageCount:
		if o.Artifact.Kind != ArtifactFile || p.Minimum < 1 || p.Maximum < p.Minimum || p.Selector != "" || p.Expected != "" {
			return errors.New("page count requires a positive inclusive range and a file")
		}
	case PredicateTransition, PredicateSuite, PredicateExitStatus:
		if strings.TrimSpace(p.Selector) == "" || strings.TrimSpace(p.Expected) == "" || p.Minimum != 0 || p.Maximum != 0 {
			return errors.New("verification requires a specific selector and expected result")
		}
	default:
		return errors.New("unknown verification predicate")
	}
	return nil
}

func (o VerificationObjective) Evaluate(current VerificationArtifact, observed VerificationObservation) VerificationDecision {
	d := VerificationDecision{Status: VerificationUnverified}
	if o.Validate() != nil || current != o.Artifact {
		d.Reason = "unavailable_or_stale_subject"
		return d
	}
	if observed.ReceiptID == "" || observed.Objective != o {
		d.Reason = "unrelated_receipt"
		return d
	}
	d.ReceiptID = observed.ReceiptID
	if observed.Method == MethodManualInspection {
		d.Reason = "manual_inspection"
		return d
	}
	if observed.Skipped {
		d.Status = VerificationSkipped
		return d
	}
	if !observed.Executed || observed.Selector != o.Predicate.Selector {
		d.Reason = "assertion_not_executed"
		return d
	}
	if observed.Method == MethodChildExit && o.Predicate.Kind != PredicateExitStatus && observed.Executed {
		if observed.Observed != "0" {
			d.Status = VerificationFailed
			d.Reason = "checker_failed"
		} else {
			d.Reason = "exit_without_assertion"
		}
		return d
	}
	declared := verificationPredicates[o.Predicate.Kind]
	if observed.Method != declared.method || !verificationObserved(o.Predicate.Kind, observed) {
		d.Reason = declared.unobserved
		return d
	}
	passed := !observed.Mismatch && observed.Observed == o.Predicate.Expected
	if o.Predicate.Kind == PredicatePageCount {
		passed = observed.Count >= o.Predicate.Minimum && observed.Count <= o.Predicate.Maximum
	}
	d.Status = VerificationFailed
	if passed {
		d.Status = VerificationVerified
	}
	return d
}

// verificationObserved reports whether the observation measured the check:
// a page or test count, a transition result or mismatch, or an exit status.
func verificationObserved(kind VerificationPredicateKind, observed VerificationObservation) bool {
	switch kind {
	case PredicatePageCount, PredicateSuite:
		return observed.Count >= 1
	case PredicateTransition:
		return observed.Mismatch || observed.Observed != ""
	default:
		return observed.Observed != ""
	}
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
				row.Verification = &VerificationRecord{DeclaredAt: time.Now().UTC(), Objective: objective, Decision: VerificationDecision{Status: VerificationUnverified, Reason: "awaiting_receipt"}}
			}
		}
		if skip[row.ID] && row.Verification != nil && row.Verification.Decision.Status == VerificationUnverified {
			next := *row.Verification
			next.Decision = VerificationDecision{Status: VerificationSkipped, Reason: "item_skipped"}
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
				if decision.Status != VerificationUnverified && decision.Status != VerificationSkipped || prior.Decision.Status != VerificationFailed {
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
	return &api.ProgressVerification{Status: string(v.Decision.Status), Reason: v.Decision.Reason, ReceiptID: v.Decision.ReceiptID, Subject: v.Objective.Artifact.Identity, Version: v.Objective.Artifact.Version, Assertion: string(v.Objective.Predicate.Kind)}
}
