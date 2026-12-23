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

// ErrorKind is host-facing. It is intentionally independent of SQLite's
// localized diagnostic strings and the shell's human-readable output.
type ErrorKind string

const (
	ReadOnly         ErrorKind = "read_only"
	Unsupported      ErrorKind = "unsupported"
	Syntax           ErrorKind = "syntax"
	UnknownObject    ErrorKind = "unknown_object"
	UnknownName      ErrorKind = "unknown_name"
	AttachRefused    ErrorKind = "attach_refused"
	Missing          ErrorKind = "missing"
	Recovery         ErrorKind = "recovery"
	Stale            ErrorKind = "stale"
	ReviewDenied     ErrorKind = "review_denied"
	Admission        ErrorKind = "admission"
	Execution        ErrorKind = "execution"
	Uncertain        ErrorKind = "uncertain"
	Interrupted      ErrorKind = "interrupted"
	BudgetExceeded   ErrorKind = "budget_exceeded"
	AlreadyPublished ErrorKind = "already_published"
	// RecordsReadOnly is a write to a record relation or into the records
	// database. RecordsFilterRequired is a record read without a value its
	// relation requires. RecordsNotAvailable is a read of a withheld relation
	// or a refused scope widening.
	RecordsReadOnly       ErrorKind = "records_read_only"
	RecordsFilterRequired ErrorKind = "records_filter_required"
	RecordsNotAvailable   ErrorKind = "records_not_available"
	RecordsCopyRefused    ErrorKind = "records_copy_refused"
	DatabaseHostOwned     ErrorKind = "database_host_owned"
	PlanInvalid           ErrorKind = "plan_invalid"
)

// ErrUnknownName reports an operand that names no database in the caller's
// view. Hidden, detached and nonexistent names are indistinguishable.
var ErrUnknownName = errors.New("no database with that name in this view")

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

// HostOwnedRefusal carries the table and host-owned column of a
// COMMAND_DATABASE_HOST_OWNED refusal.
type HostOwnedRefusal struct {
	Table  string
	Column string
}

func (e *HostOwnedRefusal) Error() string {
	return fmt.Sprintf("host-owned column %s.%s cannot be written", e.Table, e.Column)
}

// RequestInvalidRefusal carries the structured reason, table, optional row ID,
// and optional trigger name of a COMMAND_PLAN_INVALID refusal.
type RequestInvalidRefusal struct {
	Table   string
	Reason  string
	RowID   string
	Trigger string
}

func (e *RequestInvalidRefusal) Error() string {
	if e.Trigger != "" {
		return fmt.Sprintf("request write to %s refused (%s, trigger %s)", e.Table, e.Reason, e.Trigger)
	}
	if e.RowID != "" {
		return fmt.Sprintf("request write to %s refused (%s, row %s)", e.Table, e.Reason, e.RowID)
	}
	if e.Table != "" {
		return fmt.Sprintf("request write to %s refused (%s)", e.Table, e.Reason)
	}
	return fmt.Sprintf("request write refused (%s)", e.Reason)
}

// DatabaseHostOwnedRefusal returns the table and host-owned column named by a
// COMMAND_DATABASE_HOST_OWNED refusal.
func DatabaseHostOwnedRefusal(err error) (*HostOwnedRefusal, bool) {
	var public *HostOwnedRefusal
	if errors.As(err, &public) {
		return public, true
	}
	var hostOwned *admit.HostOwnedError
	if errors.As(err, &hostOwned) {
		return &HostOwnedRefusal{Table: hostOwned.Table, Column: hostOwned.Column}, true
	}
	var refusal *admit.Refusal
	if errors.As(err, &refusal) && refusal.HostOwned != nil {
		return &HostOwnedRefusal{Table: refusal.HostOwned.Table, Column: refusal.HostOwned.Column}, true
	}
	return nil, false
}

// PlanInvalidRefusal returns the structured reason, table, optional row ID,
// and optional trigger name from a COMMAND_PLAN_INVALID refusal.
func PlanInvalidRefusal(err error) (*RequestInvalidRefusal, bool) {
	var public *RequestInvalidRefusal
	if errors.As(err, &public) {
		return public, true
	}
	var invalid *admit.RequestInvalidError
	if errors.As(err, &invalid) {
		return &RequestInvalidRefusal{Table: invalid.Table, Reason: invalid.Reason, RowID: invalid.RowID, Trigger: invalid.Trigger}, true
	}
	var refusal *admit.Refusal
	if errors.As(err, &refusal) && refusal.RequestInvalid != nil {
		inv := refusal.RequestInvalid
		return &RequestInvalidRefusal{Table: inv.Table, Reason: inv.Reason, RowID: inv.RowID, Trigger: inv.Trigger}, true
	}
	return nil, false
}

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
func fail(kind ErrorKind, msg string) error { return classify(kind, errors.New(msg)) }
func Kind(err error) ErrorKind {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrClosedPipe) {
		return Interrupted
	}
	if errors.Is(err, sqlconn.ErrBudget) || errors.Is(err, sqlite.ErrRowLimit) || errors.Is(err, ErrQuota) || errors.Is(err, graph.ErrLimit) {
		return BudgetExceeded
	}
	if errors.Is(err, graphsql.ErrGeneration) {
		return Stale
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
	if _, ok := DatabaseHostOwnedRefusal(err); ok {
		return DatabaseHostOwned
	}
	if _, ok := PlanInvalidRefusal(err); ok {
		return PlanInvalid
	}
	var duplicate *AlreadyCommittedError
	if errors.As(err, &duplicate) {
		return AlreadyPublished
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

func prepareError(tokens []string, err error) error {
	var denied *admit.Refusal
	if errors.As(err, &denied) {
		if denied.NotAvailable != nil {
			return classify(RecordsNotAvailable, err)
		}
		if denied.HostOwned != nil {
			return classify(DatabaseHostOwned, err)
		}
		if denied.RequestInvalid != nil {
			return classify(PlanInvalid, err)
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

// RecoverySafeAfterCommit reports whether recovery for this stop kind cannot
// replay or extend an earlier committed write in the same batch (for example,
// a prose-only refusal or a read-only example query).
func (k ErrorKind) RecoverySafeAfterCommit() bool {
	return k == RecordsReadOnly || k == RecordsFilterRequired || k == RecordsNotAvailable || k == RecordsCopyRefused || k == DatabaseHostOwned || k == PlanInvalid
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
	switch reason {
	case ReadOnly, AttachRefused, UnknownName, RecordsReadOnly, RecordsNotAvailable, RecordsCopyRefused, DatabaseHostOwned, PlanInvalid:
		return "", true
	default:
		return "", false
	}
}

// Use SQLite lexer tokens only to narrow a failed lookup, never to infer
// authority. Compound statements, expressions and quoted names stay ambiguous.
func (s *session) lookupFailure(tokens []string, err error) error {
	if len(tokens) == 5 && tokens[4] == ";" {
		tokens = tokens[:4]
	}
	if len(tokens) != 4 || admit.Fold(tokens[0]) != "select" || admit.Fold(tokens[2]) != "from" {
		return err
	}
	col, name := admit.Fold(tokens[1]), admit.Fold(tokens[3])
	if (col != "*" && !lookupName(col)) || !lookupName(name) {
		return err
	}
	obj := s.store.policy.Objects[name]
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
