package progress

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/pkg/api"
)

// ErrVerificationItemUnavailable reports that an observation targeted a
// checklist item that no longer exists in the session's progress store.
var ErrVerificationItemUnavailable = errors.New("verification item unavailable")

// VerificationMethod names the host adapter that produced an observation.
type VerificationMethod string

const (
	VerificationMethodManualInspection  VerificationMethod = "manual_inspection"
	VerificationMethodStructuralPDF     VerificationMethod = "structural_pdf"
	VerificationMethodBrowserTransition VerificationMethod = "browser_transition"
	VerificationMethodTestSuite         VerificationMethod = "test_suite"
	VerificationMethodChildExit         VerificationMethod = "child_exit"
)

// verificationPredicate declares how one predicate kind is stated and decided.
type verificationPredicate struct {
	// method is the only observation method that can decide the predicate.
	method VerificationMethod
	// measured reports whether an observation from method carries a measurement;
	// unmeasured is the decision reason when it does not.
	measured   func(VerificationObservation) bool
	unmeasured string
	// pageRange predicates pass on Count within Minimum..Maximum of an artifact
	// of kind artifact; every other predicate passes on Observed == Expected
	// for a stated selector.
	pageRange bool
	artifact  VerificationArtifactKind
	// expected, when set, admits only these expected results.
	expected func(string) error
}

var verificationPredicates = map[VerificationPredicateKind]verificationPredicate{
	VerificationPredicatePageCount: {
		method: VerificationMethodStructuralPDF, unmeasured: "no_structural_measurement",
		measured:  func(o VerificationObservation) bool { return o.Count >= 1 },
		pageRange: true, artifact: VerificationArtifactFile,
	},
	VerificationPredicateTransition: {
		method: VerificationMethodBrowserTransition, unmeasured: "no_transition_observed",
		measured: func(o VerificationObservation) bool { return o.Mismatch || o.Observed != "" },
	},
	VerificationPredicateSuite: {
		method: VerificationMethodTestSuite, unmeasured: "no_tests_executed",
		measured: func(o VerificationObservation) bool { return o.Count >= 1 },
		expected: func(v string) error {
			if v != "pass" && v != "fail" {
				return errors.New("a suite expects pass or fail")
			}
			return nil
		},
	},
	VerificationPredicateExitStatus: {
		method: VerificationMethodChildExit, unmeasured: "no_child_exit_status",
		measured: func(o VerificationObservation) bool { return o.Observed != "" },
		expected: func(v string) error {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 || n > 255 || strconv.Itoa(n) != v {
				return errors.New("exit_status expects an integer from 0 through 255")
			}
			return nil
		},
	},
}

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
	// CheckID is the check the run was started for. The item may have another
	// one by the time the run is observed.
	CheckID        uint64                `json:"-"`
	InspectionNote string                `json:"inspection_note,omitempty"`
	Mismatch       bool                  `json:"mismatch,omitempty"`
	RefusalCode    string                `json:"refusal_code,omitempty"`
	ReceiptID      string                `json:"receipt_id"`
	Objective      VerificationObjective `json:"objective"`
	Method         VerificationMethod    `json:"method"`
	Selector       string                `json:"selector,omitempty"`
	Observed       string                `json:"observed,omitempty"`
	Count          int                   `json:"count,omitempty"`
	Executed       bool                  `json:"executed,omitempty"`
	Skipped        bool                  `json:"skipped,omitempty"`
}

// otherContent is the reason of an attempt that did not run on the content its
// check was declared for.
const otherContent = "unavailable_or_stale_subject"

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
	if !slices.Contains(AllVerificationArtifactKindValues(), o.Artifact.Kind) {
		return errors.New("unknown verification artifact kind")
	}
	p := o.Predicate
	predicate, ok := verificationPredicates[p.Kind]
	if !ok {
		return errors.New("unknown verification predicate")
	}
	if predicate.pageRange {
		if o.Artifact.Kind != predicate.artifact || p.Minimum < 1 || p.Maximum < p.Minimum || p.Selector != "" || p.Expected != "" {
			return errors.New("page count requires a positive inclusive range and a file")
		}
		return nil
	}
	if predicate.expected != nil {
		if err := predicate.expected(p.Expected); err != nil {
			return err
		}
	}
	if strings.TrimSpace(p.Selector) == "" || strings.TrimSpace(p.Expected) == "" || p.Minimum != 0 || p.Maximum != 0 {
		return errors.New("verification requires a specific selector and expected result")
	}
	return nil
}

func (o VerificationObjective) Evaluate(current VerificationArtifact, observed VerificationObservation) VerificationDecision {
	d := VerificationDecision{Status: api.VerificationDecisionUnverified}
	if o.Validate() != nil {
		d.Reason = otherContent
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
		d.Reason = otherContent
		return d
	}
	if observed.Method == VerificationMethodManualInspection {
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
	predicate := verificationPredicates[o.Predicate.Kind]
	if observed.Method == VerificationMethodChildExit && predicate.method != VerificationMethodChildExit && observed.Executed {
		if observed.Observed != "0" {
			d.Status = api.VerificationDecisionFailed
			d.Reason = "checker_failed"
		} else {
			d.Reason = "exit_without_assertion"
		}
		return d
	}
	if observed.Method != predicate.method || !predicate.measured(observed) {
		d.Reason = predicate.unmeasured
		return d
	}
	passed := !observed.Mismatch && observed.Observed == o.Predicate.Expected
	if predicate.pageRange {
		passed = observed.Count >= o.Predicate.Minimum && observed.Count <= o.Predicate.Maximum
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

// LeavesTree reports a check of the source tree that names no state of it, and so
// is about the tree at its declaration.
func (s *ObjectiveSpec) LeavesTree() bool {
	return s != nil && s.Artifact == VerificationArtifact{Kind: VerificationArtifactSourceTree}
}

type VerificationRecord struct {
	// CheckID numbers the check within its session. It is never given out twice.
	CheckID    uint64 `json:"-"`
	appliedSeq uint64
	DeclaredAt time.Time             `json:"declared_at"`
	Objective  VerificationObjective `json:"objective"`
	Decision   VerificationDecision  `json:"decision"`
	History    []VerificationAttempt `json:"history,omitempty"`
}

type VerificationAttempt struct {
	Observation VerificationObservation `json:"observation"`
	Decision    VerificationDecision    `json:"decision"`
	// Run is given when a program made the observation, until it is recorded.
	Run *RunEnd `json:"-"`
	// RecordedAt is when the attempt was recorded, and zero until then.
	RecordedAt time.Time `json:"-"`
	// verificationID is the attempt's task, and empty until it is recorded.
	verificationID string
}

// checkLengths holds a check's texts to the limits that the update_progress schema
// states, in characters.
func (s ObjectiveSpec) checkLengths() error {
	for _, text := range []struct {
		name, value string
		limit       int
	}{
		{"artifact identity", s.Artifact.Identity, maxCheckArtifactIdentity},
		{"artifact version", s.Artifact.Version, maxCheckArtifactVersion},
		{"checker", s.Predicate.Checker, maxCheckPredicateChecker},
		{"action_selector", s.Predicate.ActionSelector, maxCheckPredicateActionSelector},
		{"selector", s.Predicate.Selector, maxCheckPredicateSelector},
		{"expected", s.Predicate.Expected, maxCheckPredicateExpected},
	} {
		if utf8.RuneCountInString(text.value) > text.limit {
			return fmt.Errorf("objective: %s exceeds %d characters", text.name, text.limit)
		}
	}
	return nil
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
	for i := range edit.plan.rows {
		row := &edit.plan.rows[i]
		if spec := declarations[row.ID]; spec != nil {
			objective, err := declareObjective(session, opts.TurnID, row.ID, *spec)
			if err != nil {
				return err
			}
			if row.Verification != nil && row.Verification.Objective != objective {
				return errors.New("verification objective already bound; create a new objective for a changed subject")
			}
			if row.Verification == nil {
				row.Verification = declareCheck(edit.plan.takeCheckID(), objective)
			}
		}
		if skip[row.ID] {
			row.skipCheck()
		}
	}
	return nil
}

// observeCheckTx records an observation in the check it names and returns that
// check. The first end recorded of a run stands. A check that its item no longer
// has keeps its own record; what is observed of it never reaches the check that
// came after.
func observeCheckTx(ctx context.Context, tx *sql.Tx, session string, opts ApplyOptions, plan *plan) (Check, error) {
	observed := *opts.Observation
	ended := false
	if opts.Run != nil {
		var err error
		if ended, err = runEndedTx(ctx, tx, opts.Run.Start.verificationID()); err != nil {
			return Check{}, err
		}
	}
	for i := range plan.rows {
		row := &plan.rows[i]
		if row.Verification != nil && row.Verification.CheckID == observed.CheckID {
			if ended {
				return Check{ItemID: row.ID, Record: row.Verification}, nil
			}
			next, err := row.Verification.observe(opts.CurrentArtifact, observed, opts.Run)
			if err != nil {
				return Check{}, err
			}
			row.Verification = next
			return Check{ItemID: row.ID, Record: next}, nil
		}
	}
	checks, err := ChecksTx(ctx, tx, session)
	if err != nil {
		return Check{}, err
	}
	at, found := slices.BinarySearchFunc(checks, observed.CheckID, compareCheck)
	if !found {
		return Check{}, undeclaredCheck(observed.CheckID)
	}
	check := checks[at]
	if ended {
		return check, nil
	}
	if check.Record, err = check.Record.observe(opts.CurrentArtifact, observed, opts.Run); err != nil {
		return Check{}, err
	}
	return check, WriteCheckTx(ctx, tx, check.Record, plan.nextCheck)
}

func undeclaredCheck(number uint64) error {
	return fmt.Errorf("%w: number %d was not declared", ErrCheckConflict, number)
}

// observe adds an attempt and the decision it makes. Observing the same receipt
// again changes nothing.
func (v *VerificationRecord) observe(current VerificationArtifact, observed VerificationObservation, run *RunEnd) (*VerificationRecord, error) {
	if observed.Objective != v.Objective || observed.ReceiptID == "" {
		return nil, errors.New("verification receipt does not match the scoped objective")
	}
	for _, h := range v.History {
		if h.Observation.ReceiptID == observed.ReceiptID {
			if h.Observation != observed {
				return nil, errors.New("conflicting verification receipt")
			}
			return v, nil
		}
	}
	decision := v.Objective.Evaluate(current, observed)
	next := *v
	next.History = append(slices.Clone(v.History), VerificationAttempt{Observation: observed, Decision: decision, Run: run})
	decides := decision.Status != api.VerificationDecisionUnverified && decision.Status != api.VerificationDecisionSkipped
	if decides || v.Decision.Status != api.VerificationDecisionFailed {
		next.Decision = decision
	}
	return &next, nil
}

// declareObjective binds a declared subject and expectation to its item.
func declareObjective(session, turn, item string, spec ObjectiveSpec) (VerificationObjective, error) {
	if err := spec.checkLengths(); err != nil {
		return VerificationObjective{}, err
	}
	objective := VerificationObjective{SessionID: session, TurnID: turn, ItemID: item, Artifact: spec.Artifact, Predicate: spec.Predicate}
	return objective, objective.Validate()
}

func declareCheck(id uint64, objective VerificationObjective) *VerificationRecord {
	return &VerificationRecord{CheckID: id, DeclaredAt: time.Now().UTC(), Objective: objective, Decision: undecidedCheck}
}

// skipCheck settles an open check of an item that will not be pursued.
func (r *Row) skipCheck() {
	if r.Verification == nil || r.Verification.Decision.Status != api.VerificationDecisionUnverified {
		return
	}
	next := *r.Verification
	next.Decision = skippedCheck
	r.Verification = &next
}

func (v *VerificationRecord) summary() *api.ProgressVerification {
	if v == nil {
		return nil
	}
	return &api.ProgressVerification{Status: api.VerificationDecision(v.Decision.Status), Reason: v.Decision.Reason, ReceiptID: v.Decision.ReceiptID, Subject: v.Objective.Artifact.Identity, Version: v.Objective.Artifact.Version, Assertion: string(v.Objective.Predicate.Kind)}
}
