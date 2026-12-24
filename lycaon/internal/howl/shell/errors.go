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
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"
)

// ErrorKind is host-facing. It is intentionally independent of SQLite's
// localized diagnostic strings and the shell's human-readable output.
type ErrorKind string

const (
	ReadOnly         ErrorKind = "read_only"
	Unsupported      ErrorKind = "unsupported"
	Syntax           ErrorKind = "syntax"
	UnknownObject    ErrorKind = "unknown_object"
	UnknownName      ErrorKind = "unknown_name"
	Missing          ErrorKind = "missing"
	Recovery         ErrorKind = "recovery"
	Stale            ErrorKind = "stale"
	ReviewDenied     ErrorKind = "review_denied"
	Admission        ErrorKind = "admission"
	EditRefused      ErrorKind = "edit_request_refused"
	Execution        ErrorKind = "execution"
	Uncertain        ErrorKind = "uncertain"
	Interrupted      ErrorKind = "interrupted"
	BudgetExceeded   ErrorKind = "budget_exceeded"
	AlreadyPublished ErrorKind = "already_published"
)

// ErrUnknownName reports an operand that names no database in the caller's
// view. Hidden, detached and nonexistent names are indistinguishable.
var ErrUnknownName = errors.New("no database with that name in this view")

type StatementError struct {
	Index int
	Err   error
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
	EditUnfinished  EditCause = "unfinished"
)

// Cause reports why the request changed nothing.
func (e *IntentOutcomeError) Cause() EditCause {
	if len(e.MovedSources) > 0 {
		return EditSourceMoved
	}
	switch e.Reason {
	case "source_changed", "missing_file":
		return EditSourceMoved
	case "no_target_matched":
		return EditUnmatched
	case "unsafe_rename", "unsafe_retarget", "incomplete_source", "incomplete_recheck", "binding_changed", "invalid_edits":
		return EditUnproven
	case "invalid_plan", "no_plan_matched", "plan_already_applying", "plan_already_applied", "plan_already_refused", "plan_already_failed", "plan_already_partial", "plan_already_canceled":
		return EditPlanClosed
	}
	return EditUnfinished
}

// unmatched reports a request whose rows named nothing that exists now.
func unmatched(reason string) error { return &IntentOutcomeError{State: "refused", Reason: reason} }

func fail(kind ErrorKind, msg string) error { return classify(kind, errors.New(msg)) }
func Kind(err error) ErrorKind {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrClosedPipe) {
		return Interrupted
	}
	if errors.Is(err, sqlconn.ErrBudget) || errors.Is(err, sqlite.ErrRowLimit) || errors.Is(err, ErrQuota) || errors.Is(err, ErrReviewLimit) || errors.Is(err, graph.ErrLimit) {
		return BudgetExceeded
	}
	if errors.Is(err, graphsql.ErrGeneration) || errors.Is(err, ErrContended) {
		return Stale
	}
	if errors.Is(err, ErrUnknownName) {
		return UnknownName
	}
	var duplicate *AlreadyCommittedError
	if errors.As(err, &duplicate) {
		return AlreadyPublished
	}
	var outcome *IntentOutcomeError
	if errors.As(err, &outcome) {
		if outcome.State == "partial" {
			return Uncertain
		}
		return EditRefused
	}
	var wrapped *failure
	if errors.As(err, &wrapped) {
		return wrapped.kind
	}
	if errors.Is(err, fs.ErrNotExist) {
		return Missing
	}
	if errors.Is(err, fs.ErrPermission) {
		return Admission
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
		case lib.SQLITE_BUSY, lib.SQLITE_LOCKED, lib.SQLITE_SCHEMA:
			return Stale
		case lib.SQLITE_INTERRUPT:
			return Interrupted
		case lib.SQLITE_FULL, lib.SQLITE_TOOBIG, lib.SQLITE_NOMEM:
			return BudgetExceeded
		case lib.SQLITE_IOERR:
			return Uncertain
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
	obj := s.store.policy.Objects[name]
	if obj.Kind != schema.Graph && obj.Kind != schema.View {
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
