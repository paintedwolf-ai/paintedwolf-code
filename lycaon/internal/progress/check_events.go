package progress

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/pkg/api"
)

// The events that hold a check. Together they are its only record.
const (
	checkDeclaredEvent = "objective_declared"
	runStartedEvent    = "verification_started"
	checkRecordedEvent = "verification_recorded"
	checkDecidedEvent  = "objective_decided"
)

var (
	// ErrCheckConflict reports a check that is not a continuation of the one
	// recorded under its number.
	ErrCheckConflict = errors.New("check differs from the one recorded")
	// ErrDecisionUnsupported reports a decision that no new attempt made.
	ErrDecisionUnsupported = errors.New("check decision has no new attempt")
)

var (
	undecidedCheck = VerificationDecision{Status: api.VerificationDecisionUnverified, Reason: "awaiting_receipt"}
	skippedCheck   = VerificationDecision{Status: api.VerificationDecisionSkipped, Reason: "item_skipped"}
)

type checkDeclared struct {
	Check uint64 `json:"check"`
	// NextCheck is the next number to give out when the check was applied. A
	// check numbered below it was written without knowing this one.
	NextCheck uint64                `json:"next_check"`
	Objective VerificationObjective `json:"objective"`
}

type runStarted struct {
	Check uint64   `json:"check"`
	Run   RunStart `json:"run"`
}

// checkRecorded is the end of one run. Observation is what can decide the check;
// its objective is left to the declaration. Start is given for a run that ended
// before it could be started.
type checkRecorded struct {
	Check       uint64                   `json:"check"`
	Observation *VerificationObservation `json:"observation,omitempty"`
	Decision    *VerificationDecision    `json:"decision,omitempty"`
	Run         *RunEnd                  `json:"run,omitempty"`
	Start       *RunStart                `json:"start,omitempty"`
}

type checkDecided struct {
	Check    uint64               `json:"check"`
	Decision VerificationDecision `json:"decision"`
}

// Check is one check declared for a plan item. SupersededBy is the check that
// replaced it, or zero for the item's current one.
type Check struct {
	ItemID       string
	SupersededBy uint64
	Record       *VerificationRecord
	decisions    int
}

// checkNumberPassedError is a first declaration under a number that the session's
// checks have already passed: another writer declared a later one meanwhile.
type checkNumberPassedError struct{ number uint64 }

func (e *checkNumberPassedError) Error() string {
	return fmt.Sprintf("check %d comes after a later check", e.number)
}

func (e *checkNumberPassedError) Unwrap() error { return ErrCheckConflict }

// WriteCheckTx records what check adds to the events of its number: its
// declaration, further attempts, and the decision in force. nextCheck is the
// next check number to give out. A check with nothing new records nothing.
// Checks are declared in the order of their numbers.
func WriteCheckTx(ctx context.Context, tx *sql.Tx, check *VerificationRecord, nextCheck uint64) error {
	session := check.Objective.SessionID
	if err := check.Objective.Validate(); err != nil {
		return err
	}
	if check.CheckID == 0 || nextCheck <= check.CheckID {
		return fmt.Errorf("%w: number %d is not given out", ErrCheckConflict, check.CheckID)
	}
	recorded, err := ChecksTx(ctx, tx, session)
	if err != nil {
		return err
	}
	w := checkWriter{tx: tx, session: session, number: check.CheckID}
	var was Check
	if at, found := slices.BinarySearchFunc(recorded, check.CheckID, compareCheck); found {
		was = recorded[at]
	} else {
		if len(recorded) > 0 && recorded[len(recorded)-1].Record.CheckID > check.CheckID {
			return &checkNumberPassedError{number: check.CheckID}
		}
		if err := w.declare(ctx, check, nextCheck); err != nil {
			return err
		}
		was = Check{Record: &VerificationRecord{Objective: check.Objective, Decision: undecidedCheck}}
	}
	if was.Record.Objective != check.Objective || !continues(was.Record.History, check.History) {
		return fmt.Errorf("%w: number %d", ErrCheckConflict, check.CheckID)
	}
	attempts := slices.Clone(check.History[len(was.Record.History):])
	if anotherCheckHas(recorded, check, attempts) {
		return fmt.Errorf("%w: number %d has a receipt of another check", ErrCheckConflict, check.CheckID)
	}
	for i := range attempts {
		if attempts[i].verificationID, err = w.record(ctx, check.Objective, attempts[i]); err != nil {
			return err
		}
	}
	if check.Decision == was.Record.Decision {
		return nil
	}
	return w.decide(ctx, was, check.Decision, attempts)
}

// continues reports whether now holds the attempts of was, in their order, and
// no receipt twice.
func continues(was, now []VerificationAttempt) bool {
	if len(now) < len(was) {
		return false
	}
	for i, attempt := range now {
		if i < len(was) && (attempt.Observation != was[i].Observation || attempt.Decision != was[i].Decision) {
			return false
		}
		if slices.ContainsFunc(now[:i], func(a VerificationAttempt) bool {
			return a.Observation.ReceiptID == attempt.Observation.ReceiptID
		}) {
			return false
		}
	}
	return true
}

// anotherCheckHas reports whether another check of the same item already holds
// one of the attempts, whichever of the two was declared first.
func anotherCheckHas(recorded []Check, check *VerificationRecord, attempts []VerificationAttempt) bool {
	return slices.ContainsFunc(recorded, func(other Check) bool {
		return other.ItemID == check.Objective.ItemID && other.Record.CheckID != check.CheckID &&
			slices.ContainsFunc(other.Record.History, func(held VerificationAttempt) bool {
				return slices.ContainsFunc(attempts, func(a VerificationAttempt) bool {
					return a.Observation.ReceiptID == held.Observation.ReceiptID
				})
			})
	})
}

// checkWriter appends the events of one check.
type checkWriter struct {
	tx      *sql.Tx
	session string
	number  uint64
}

func (w checkWriter) key() string { return strconv.FormatUint(w.number, 10) }

func (w checkWriter) append(ctx context.Context, event questionledgers.EventInput, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	event.SessionID, event.PayloadJSON = w.session, string(raw)
	if err := questionledgers.AppendEventTx(ctx, w.tx, event); err != nil {
		return fmt.Errorf("record check %d: %w", w.number, err)
	}
	return nil
}

// CheckRequirementID names a session's check among all requirements.
func CheckRequirementID(sessionID string, number uint64) string {
	return checkRequirements(sessionID) + strconv.FormatUint(number, 10)
}

// IsCheckRequirement reports whether id has the form of one of the session's
// checks.
func IsCheckRequirement(sessionID, id string) bool {
	return strings.HasPrefix(id, checkRequirements(sessionID))
}

func checkRequirements(sessionID string) string { return "check:" + sessionID + ":" }

func (w checkWriter) objectiveID() string { return CheckRequirementID(w.session, w.number) }

func (w checkWriter) declare(ctx context.Context, check *VerificationRecord, nextCheck uint64) error {
	return w.append(ctx, questionledgers.EventInput{
		Kind: checkDeclaredEvent, SourceRecordID: w.key(), RequirementID: w.objectiveID(),
		RequirementState: string(questionledgers.ReqOpen), CreatedAt: check.DeclaredAt,
	}, checkDeclared{Check: w.number, NextCheck: nextCheck, Objective: check.Objective})
}

func (w checkWriter) record(ctx context.Context, objective VerificationObjective, attempt VerificationAttempt) (verificationID string, err error) {
	observation := attempt.Observation
	if observation.ReceiptID == "" || observation.Objective != objective || observation.CheckID != w.number {
		return "", fmt.Errorf("%w: receipt of another check", ErrCheckConflict)
	}
	task, err := attempt.Task()
	if err != nil {
		return "", err
	}
	verificationID = uuid.NewString()
	if attempt.Run != nil {
		verificationID = attempt.Run.Start.verificationID()
	}
	observation.Objective = VerificationObjective{}
	return verificationID, w.end(ctx, verificationID, observation.ReceiptID, task,
		checkRecorded{Observation: &observation, Decision: &attempt.Decision, Run: attempt.Run})
}

// decide records a new decision in force. One of the attempts just recorded has
// to have made it. Only an open check is given up with its item.
func (w checkWriter) decide(ctx context.Context, was Check, decision VerificationDecision, attempts []VerificationAttempt) error {
	var verificationID string
	if decision != skippedCheck || was.Record.Decision.Status != api.VerificationDecisionUnverified {
		at := slices.IndexFunc(attempts, func(a VerificationAttempt) bool { return a.Decision == decision })
		if at < 0 {
			return fmt.Errorf("%w: number %d", ErrDecisionUnsupported, w.number)
		}
		verificationID = attempts[at].verificationID
	}
	state, err := questionledgers.MapCheckDecision(decision.Status)
	if err != nil {
		return err
	}
	return w.append(ctx, questionledgers.EventInput{
		Kind: checkDecidedEvent, SourceRecordID: w.key() + "/" + strconv.Itoa(was.decisions+1), TaskID: verificationID,
		RequirementID: w.objectiveID(), RequirementState: string(state),
	}, checkDecided{Check: w.number, Decision: decision})
}

// ChecksTx reads every check that a session declared, in the order of their
// numbers. Replaced checks and those of removed items are among them.
func ChecksTx(ctx context.Context, q db.DBTX, sessionID string) ([]Check, error) {
	recorded, err := readCheckLedger(ctx, q, sessionID)
	if err != nil {
		return nil, err
	}
	out := make([]Check, 0, len(recorded.checks))
	for _, check := range recorded.checks {
		out = append(out, *check)
	}
	slices.SortFunc(out, func(a, b Check) int { return compareCheck(a, b.Record.CheckID) })
	latest := map[string]int{}
	for i, check := range out {
		if prior, ok := latest[check.ItemID]; ok {
			out[prior].SupersededBy = check.Record.CheckID
		}
		latest[check.ItemID] = i
	}
	return out, nil
}

func compareCheck(check Check, number uint64) int { return cmp.Compare(check.Record.CheckID, number) }

// checkLedger is what the events of one session's checks add up to.
type checkLedger struct {
	checks map[uint64]*Check
	runs   []*Run
	byID   map[string]*Run
}

func readCheckLedger(ctx context.Context, q db.DBTX, sessionID string) (*checkLedger, error) {
	events, err := questionledgers.SessionEvents(ctx, q, sessionID)
	if err != nil {
		return nil, err
	}
	ledger := &checkLedger{checks: map[uint64]*Check{}, byID: map[string]*Run{}}
	for _, event := range events {
		if err := ledger.read(event); err != nil {
			return nil, fmt.Errorf("read %s event: %w", event.Kind, err)
		}
	}
	return ledger, nil
}

func (l *checkLedger) declared(number uint64) (*Check, error) {
	check := l.checks[number]
	if check == nil {
		return nil, fmt.Errorf("check %d was not declared", number)
	}
	return check, nil
}

func (l *checkLedger) run(id string, check *Check) *Run {
	run := l.byID[id]
	if run == nil {
		run = &Run{
			VerificationID: id, CheckID: check.Record.CheckID,
			Objective: check.Record.Objective, DeclaredAt: check.Record.DeclaredAt,
		}
		l.byID[id], l.runs = run, append(l.runs, run)
	}
	return run
}

func (l *checkLedger) read(event questionledgers.SessionEvent) error {
	switch event.Kind {
	case checkDeclaredEvent:
		var body checkDeclared
		if err := json.Unmarshal([]byte(event.PayloadJSON), &body); err != nil {
			return err
		}
		l.checks[body.Check] = &Check{ItemID: body.Objective.ItemID, Record: &VerificationRecord{
			CheckID: body.Check, appliedSeq: body.NextCheck, DeclaredAt: event.CreatedAt,
			Objective: body.Objective, Decision: undecidedCheck,
		}}
	case runStartedEvent:
		var body runStarted
		if err := json.Unmarshal([]byte(event.PayloadJSON), &body); err != nil {
			return err
		}
		check, err := l.declared(body.Check)
		if err != nil {
			return err
		}
		run := l.run(event.TaskID, check)
		run.Start, run.StartedAt = &body.Run, event.CreatedAt
	case checkRecordedEvent:
		return l.readRecorded(event)
	case checkDecidedEvent:
		var body checkDecided
		if err := json.Unmarshal([]byte(event.PayloadJSON), &body); err != nil {
			return err
		}
		check, err := l.declared(body.Check)
		if err != nil {
			return err
		}
		check.Record.Decision = body.Decision
		check.decisions++
		if run := l.byID[event.TaskID]; run != nil {
			run.InForce = body.Decision
		}
	}
	return nil
}

func (l *checkLedger) readRecorded(event questionledgers.SessionEvent) error {
	var body checkRecorded
	if err := json.Unmarshal([]byte(event.PayloadJSON), &body); err != nil {
		return err
	}
	check, err := l.declared(body.Check)
	if err != nil {
		return err
	}
	run := l.run(event.TaskID, check)
	run.EndedAt, run.End, run.InForce = event.CreatedAt, body.Run, check.Record.Decision
	if body.Start != nil {
		run.Start = body.Start
	}
	if body.Observation == nil || body.Decision == nil {
		return nil
	}
	observation := *body.Observation
	observation.CheckID, observation.Objective = body.Check, check.Record.Objective
	run.Attempt = &VerificationAttempt{Observation: observation, Decision: *body.Decision, RecordedAt: event.CreatedAt, verificationID: event.TaskID}
	check.Record.History = append(check.Record.History, *run.Attempt)
	return nil
}
