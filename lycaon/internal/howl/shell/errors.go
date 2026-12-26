package shell

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"

	"github.com/lycaon/lycaon/internal/errornode"
	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/graphsql"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"
)

// Limit is the bound of the host that ended a statement.
type Limit = sqlconn.Limit

// ErrUnknownName reports an operand that names no database in the caller's
// view. Hidden, detached and nonexistent names are indistinguishable.
var ErrUnknownName = errors.New("no database with that name in this view")

// ErrUnmanagedOperand reports an operand outside the session's database
// namespace. It is one kind of unknown name; ATTACH refuses it as an address
// it can never accept.
var ErrUnmanagedOperand = fmt.Errorf("%w: not a session database address", ErrUnknownName)

// RecordsWrite returns the object a refused records write named.
func RecordsWrite(err error) (string, bool) {
	var denied *admit.Refusal
	if errors.As(err, &denied) && denied.Records {
		return denied.Target, true
	}
	return "", false
}

// RecordsFilter returns the relation and the value a record read lacked.
func RecordsFilter(err error) (*recordrelations.FilterRequiredError, bool) {
	var missing *recordrelations.FilterRequiredError
	ok := errors.As(err, &missing)
	return missing, ok
}

// RecordsDenied returns the relation, record kind and optional scope a refused
// records read named.
func RecordsDenied(err error) (*recordrelations.NotAvailableError, bool) {
	var denied *recordrelations.NotAvailableError
	if errors.As(err, &denied) {
		return denied, true
	}
	var refusal *admit.Refusal
	if errors.As(err, &refusal) && refusal.NotAvailable != nil {
		return refusal.NotAvailable, true
	}
	return nil, false
}

// RecordsCopy returns the non-persistable relations read and the save target
// named by a refused persistent copy.
func RecordsCopy(err error) (*CopyRefusedError, bool) {
	var refused *CopyRefusedError
	ok := errors.As(err, &refused)
	return refused, ok
}

// RecordsCodedReject returns a domain-typed coded error raised by a record
// reader (such as SCAN_COMPARE_*, SCAN_PASS_NOT_FOUND, SCAN_NOT_FOUND,
// SCAN_NOT_COMPLETE, SCAN_ACCOUNTING_NOT_IN_WORKFLOW).
func RecordsCodedReject(err error) (recordrelations.CodedError, bool) {
	var coded recordrelations.CodedError
	if errors.As(err, &coded) && coded != nil && !coded.RejectCode().IsZero() {
		return coded, true
	}
	return nil, false
}

// StatementError locates a failed statement in the submitted script. Resume is
// nil when nothing came before it.
type StatementError struct {
	Index  int
	At     Position
	Resume *Resume
	Err    error
}

func (e *StatementError) Error() string { return string(Kind(e.Err)) }
func (e *StatementError) Unwrap() error { return e.Err }

type failure struct {
	kind  ErrorKind
	cause error
}

func (e *failure) Error() string { return string(e.kind) }
func (e *failure) Unwrap() error { return e.cause }
func classify(kind ErrorKind, err error) error {
	if err == nil {
		return nil
	}
	return &failure{kind, err}
}

// IntentOutcomeError reports a non-applied edit plan outcome (refused, failed,
// or partial) so commit/statement callers fail like an ordinary refused write.
// Durable is true only when the terminal outcome has been durably persisted in
// the review ledger and may be acknowledged out of howl_outbox.
type IntentOutcomeError struct {
	// PlanID names the plan whose rows catalog.edit_plans holds.
	PlanID, State, Reason string
	MovedSources          []string
	SavedFiles            []string
	UnsavedFiles          []string
	UnmatchedTargets      []string
	Durable               bool
	Err                   error
}

func (e *IntentOutcomeError) durableOutcome() bool { return e != nil && e.Durable }

// IsDurableOutcome reports whether err consists solely of durably persisted
// IntentOutcomeError values with no transient or storage error anywhere in its
// wrapped or joined error tree.
func IsDurableOutcome(err error) bool {
	if err == nil {
		return false
	}
	if outcome, ok := err.(interface{ durableOutcome() bool }); ok {
		return outcome.durableOutcome()
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		found := false
		for _, sub := range multi.Unwrap() {
			if sub == nil {
				continue
			}
			found = true
			if !IsDurableOutcome(sub) {
				return false
			}
		}
		return found
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		return IsDurableOutcome(single.Unwrap())
	}
	return false
}

func (e *IntentOutcomeError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("edit request %s: %s", e.State, e.Reason)
	}
	return fmt.Sprintf("edit request %s", e.State)
}

func (e *IntentOutcomeError) Unwrap() error { return e.Err }

// EditCause groups the reasons for an edit request that changed nothing by
// what its author can do next.
type EditCause string

const (
	EditSourceMoved EditCause = "source_moved"
	EditUnmatched   EditCause = "unmatched"
	EditUnproven    EditCause = "unproven"
	EditPlanClosed  EditCause = "plan_closed"
	EditPartial     EditCause = "partial"
	EditUnfinished  EditCause = "unfinished"
)

// Cause reports why the request did not finish cleanly.
func (e *IntentOutcomeError) Cause() EditCause {
	if len(e.SavedFiles) > 0 || len(e.UnsavedFiles) > 0 {
		return EditPartial
	}
	if len(e.UnmatchedTargets) > 0 {
		return EditUnmatched
	}
	if len(e.MovedSources) > 0 {
		return EditSourceMoved
	}
	if e.State == "canceled" {
		return EditPlanClosed
	}
	switch e.Reason {
	case "source_changed", "destination_changed", "stale_snapshot":
		return EditSourceMoved
	case "no_target_matched", "unmatched_targets":
		return EditUnmatched
	case "unsafe_rename", "unsafe_retarget", "incomplete_source", "incomplete_inventory", "incomplete_recheck", "overlapping_or_stale", "binding_changed", "invalid_edits":
		return EditUnproven
	case "invalid_plan", "no_plan_matched", "plan_already_applying", "plan_already_applied", "plan_already_refused", "plan_already_failed", "plan_already_partial", "plan_already_canceled":
		return EditPlanClosed
	}
	return EditUnfinished
}

// unmatched reports a request whose rows named nothing that exists now.
func unmatched(reason string) error { return &IntentOutcomeError{State: "refused", Reason: reason} }

// Classify gives a broker or lease error its kind where it is decided.
func Classify(kind ErrorKind, err error) error { return classify(kind, err) }

func fail(kind ErrorKind, msg string) error { return classify(kind, errors.New(msg)) }

// Decided reports whether an error already carries a meaning, rather than a
// raw storage diagnostic that only the operation that met it can classify.
func Decided(err error) bool { return decidedKind(err) != "" }

// Kind says what ended an operation. A saved state that is not known outranks
// what stopped the work, and the host's own limit is not an interruption.
func Kind(err error) ErrorKind {
	if kind := decidedKind(err); kind != "" || err == nil {
		return kind
	}
	return storageKind(err)
}

func decidedKind(err error) ErrorKind {
	if err == nil {
		return ""
	}
	kind := causeKind(err)
	var limit *Limit
	switch {
	case kind == Uncertain:
		return kind
	case errors.As(err, &limit):
		return BudgetExceeded
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, io.ErrClosedPipe):
		return Interrupted
	}
	return kind
}

func causeKind(err error) ErrorKind {
	if errors.Is(err, sqlite.ErrRowLimit) || errors.Is(err, ErrQuota) || errors.Is(err, graph.ErrLimit) {
		return BudgetExceeded
	}
	if errors.Is(err, graphsql.ErrGeneration) || errors.Is(err, ErrContended) {
		return Stale
	}
	if errors.Is(err, graph.ErrRevoked) {
		return SourceChanged
	}
	if errors.Is(err, ErrUnknownName) {
		return UnknownName
	}
	if _, ok := RecordsFilter(err); ok {
		return RecordsFilterRequired
	}
	if _, ok := RecordsDenied(err); ok {
		return RecordsNotAvailable
	}
	if _, ok := RecordsCopy(err); ok {
		return RecordsCopyRefused
	}
	if _, ok := RecordsCodedReject(err); ok {
		return RecordsCoded
	}
	var duplicate *AlreadyCommittedError
	if errors.As(err, &duplicate) {
		return AlreadyPublished
	}
	var outcome *IntentOutcomeError
	if errors.As(err, &outcome) {
		if outcome.State == "unconfirmed" || (outcome.State == "partial" && len(outcome.SavedFiles) == 0 && len(outcome.UnsavedFiles) == 0) {
			return Uncertain
		}
		return EditRequestRefused
	}
	var wrapped *failure
	if errors.As(err, &wrapped) {
		return wrapped.kind
	}
	return ""
}

// storageKind reads a raw diagnostic from a database the lease admitted. One
// failed read is not evidence of damage or of an uncertain commit.
func storageKind(err error) ErrorKind {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
		return Unreadable
	}
	var e *sqlite.Error
	if errors.As(err, &e) {
		switch e.Code() & 255 {
		case lib.SQLITE_AUTH, lib.SQLITE_PERM:
			return Admission
		case lib.SQLITE_READONLY:
			return ReadOnly
		case lib.SQLITE_NOTADB, lib.SQLITE_CORRUPT:
			return Recovery
		case lib.SQLITE_BUSY, lib.SQLITE_LOCKED:
			return Busy
		case lib.SQLITE_SCHEMA:
			return Stale
		case lib.SQLITE_INTERRUPT:
			return Interrupted
		case lib.SQLITE_FULL, lib.SQLITE_TOOBIG, lib.SQLITE_NOMEM:
			return BudgetExceeded
		case lib.SQLITE_IOERR, lib.SQLITE_CANTOPEN:
			return Unreadable
		}
	}
	return Execution
}

// IsConstraint reports whether err is a SQLite constraint violation.
func IsConstraint(err error) bool {
	var e *sqlite.Error
	return errors.As(err, &e) && e.Code()&255 == lib.SQLITE_CONSTRAINT
}

func prepareError(tokens []string, err error) error {
	var denied *admit.Refusal
	if errors.As(err, &denied) {
		if denied.NotAvailable != nil {
			return classify(RecordsNotAvailable, err)
		}
		if denied.Records {
			return classify(RecordsReadOnly, err)
		}
		if denied.ReadOnly {
			return classify(ReadOnly, err)
		}
		return classify(Admission, err)
	}
	var e *sqlite.Error
	if !errors.As(err, &e) {
		return classify(Unsupported, err)
	}
	if e.Code() != lib.SQLITE_ERROR {
		return err
	}
	// SQLite returns SQLITE_ERROR for both invalid SQL and unresolved
	// names. Never probe the hidden schema to distinguish those cases.
	depth := 0
	for _, tok := range tokens {
		switch tok {
		case "(":
			depth++
		case ")":
			depth--
		}
		if depth < 0 {
			break
		}
	}
	if depth != 0 {
		return classify(Syntax, err)
	}
	return classify(UnknownObject, err)
}

// Public diagnostics must never include raw provider or SQLite messages.
// Keep the typed causes available to the host through errors.As and Is.
type diagnostic struct{ cause error }

func (e *diagnostic) Unwrap() error { return e.cause }

// stopped adds the caller's cancellation to an error. What fails because the
// caller left does not always say so. Every operation of the package returns
// its error through it.
func stopped(ctx context.Context, err error) error {
	if err == nil || ctx.Err() == nil {
		return err
	}
	return errors.Join(ctx.Err(), err)
}

// report makes an operation's error a public diagnostic.
func report(ctx context.Context, err *error) {
	if *err != nil {
		*err = &diagnostic{stopped(ctx, *err)}
	}
}

func (e *diagnostic) Error() string {
	var stmt *StatementError
	if errors.As(e.cause, &stmt) {
		return fmt.Sprintf("statement %d: %s", stmt.Index, Kind(e.cause))
	}
	return string(Kind(e.cause))
}

// A lookup failure carries only a canonical public relation or an empty
// catalog target. In particular, hidden and missing names are indistinguishable.
type lookupFailure struct {
	cause    error
	relation string
}

func (e *lookupFailure) Error() string { return string(UnknownObject) }
func (e *lookupFailure) Unwrap() error { return e.cause }

// Discovery identifies a failed, isolated name lookup. Deliberately require
// Run's exact error chain: a joined cleanup failure cannot inform recovery.
func Discovery(err error) (string, bool) {
	d := errornode.Direct[*diagnostic](err)
	if d == nil {
		return "", false
	}
	st := errornode.Direct[*StatementError](d.cause)
	if st == nil || st.Index != 1 {
		return "", false
	}
	e := errornode.Direct[*lookupFailure](st.Err)
	if e == nil {
		return "", false
	}
	return e.relation, true
}

// RecoveryTarget extracts the public relation name, if any, that recovery
// should target for this stop error, and reports whether recovery may be
// attached for this stop kind.
func RecoveryTarget(reason ErrorKind, err error) (string, bool) {
	if rel, ok := Discovery(err); ok {
		return rel, true
	}
	if missing, ok := RecordsFilter(err); ok {
		return string(missing.Relation), true
	}
	if denied, ok := RecordsDenied(err); ok {
		return string(denied.Relation), true
	}
	if coded, ok := RecordsCodedReject(err); ok {
		relation, _ := coded.RejectData()["database_relation"].(string)
		return relation, true
	}
	return "", reason == ReadOnly || reason.IsRecoverySafe()
}

// Use SQLite lexer tokens only to narrow a failed lookup, never to infer
// authority. Compound statements, expressions and quoted names stay ambiguous.
func (s *session) lookupFailure(tokens []string, err error) error {
	if len(tokens) == 5 && tokens[4] == ";" {
		tokens = tokens[:4]
	}
	if len(tokens) != 4 || schema.Fold(tokens[0]) != "select" || schema.Fold(tokens[2]) != "from" {
		return err
	}
	col, name := schema.Fold(tokens[1]), schema.Fold(tokens[3])
	if (col != "*" && !lookupName(col)) || !lookupName(name) {
		return err
	}
	obj := s.store.policy.Object("", name)
	if obj.Kind != schema.Graph && obj.Kind != schema.Record && obj.Kind != schema.View {
		return &lookupFailure{cause: err}
	}
	if col == "*" || obj.Position(col) >= 0 {
		return err
	}
	// The metadata reader uses LIKE patterns. Never broaden an exact match.
	for _, r := range obj.Name {
		if r == '_' || r == '%' {
			return &lookupFailure{cause: err}
		}
	}
	return &lookupFailure{cause: err, relation: obj.Name}
}

func lookupName(name string) bool {
	for i, r := range name {
		if (r < 'a' || r > 'z') && r != '_' && (i == 0 || r < '0' || r > '9') {
			return false
		}
	}
	return name != ""
}
