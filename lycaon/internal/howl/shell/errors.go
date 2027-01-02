package shell

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"

	"modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"

	"github.com/lycaon/lycaon/internal/errornode"
	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/graphsql"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// ErrUnknownName reports an operand that names no database in the caller's
// view. Hidden, detached and nonexistent names are indistinguishable.
var ErrUnknownName = errors.New("no database with that name in this view")

// ErrUnmanagedOperand reports an operand outside the session's database
// namespace. It is one kind of unknown name; ATTACH refuses it as an address
// it can never accept.
var ErrUnmanagedOperand = fmt.Errorf("%w: not a session database address", ErrUnknownName)

// RecordsWrite returns the object a refused records write named, and whether a
// worker tried to change what only its coordinator may.
func RecordsWrite(err error) (target string, onlyCoordinator bool) {
	var denied *admit.Refusal
	if errors.As(err, &denied) && denied.Records {
		return denied.Target, denied.OnlyCoordinator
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

// FunctionRefused returns the SQL function that managed SQL does not run.
func FunctionRefused(err error) (string, bool) {
	var refusal *admit.Refusal
	if errors.As(err, &refusal) && refusal.Function != "" {
		return refusal.Function, true
	}
	return "", false
}

// RecordsCopy returns the non-persistable relations read and the save target
// named by a refused persistent copy.
func RecordsCopy(err error) (*CopyRefusedError, bool) {
	var refused *CopyRefusedError
	ok := errors.As(err, &refused)
	return refused, ok
}

// DatabaseHostOwnedRefusal returns the table and host-owned column named by a
// COMMAND_DATABASE_HOST_OWNED refusal.
func DatabaseHostOwnedRefusal(err error) (*recordrelations.HostOwnedError, bool) {
	var hostOwned *recordrelations.HostOwnedError
	if errors.As(err, &hostOwned) {
		return hostOwned, true
	}
	var refusal *admit.Refusal
	if errors.As(err, &refusal) && refusal.HostOwned != nil {
		return refusal.HostOwned, true
	}
	return nil, false
}

// PlanInvalidRefusal returns the structured reason, table, optional row ID,
// and optional trigger name from a COMMAND_PLAN_INVALID refusal.
func PlanInvalidRefusal(err error) (*recordrelations.RequestInvalidError, bool) {
	var invalid *recordrelations.RequestInvalidError
	if errors.As(err, &invalid) {
		return invalid, true
	}
	var refusal *admit.Refusal
	if errors.As(err, &refusal) && refusal.RequestInvalid != nil {
		return refusal.RequestInvalid, true
	}
	return nil, false
}

// CodeWriteRefusal returns the structured refusal for a disallowed write to
// a code or derived-fact relation.
func CodeWriteRefusal(err error) (*admit.CodeWriteRefusal, bool) {
	var codeErr *admit.CodeWriteRefusal
	if errors.As(err, &codeErr) {
		return codeErr, true
	}
	var refusal *admit.Refusal
	if errors.As(err, &refusal) && refusal.CodeWrite != nil {
		return refusal.CodeWrite, true
	}
	return nil, false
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
	// said is the host's own statement of the cause. A raw diagnostic has none.
	said string
}

func (e *failure) Error() string { return cmp.Or(e.said, string(e.kind)) }
func (e *failure) Unwrap() error { return e.cause }
func classify(kind ErrorKind, err error) error {
	if err == nil {
		return nil
	}
	return &failure{kind: kind, cause: err}
}

// Classify gives a broker or lease error its kind where it is decided.
func Classify(kind ErrorKind, err error) error { return classify(kind, err) }

// State is Classify for a cause that the host states in its own words.
func State(kind ErrorKind, said string) error {
	return &failure{kind: kind, cause: errors.New(said), said: said}
}

func fail(kind ErrorKind, msg string) error { return classify(kind, errors.New(msg)) }

// reached ends an operation at a limit of the host and names it.
func reached(bound hardening.Bound, most int64) error {
	return classify(BudgetExceeded, &hardening.Limit{Bound: bound, Max: most})
}

// nameLimit names the limit behind a raw SQLite diagnostic, which gives no
// size. A value of this connection holds at most valueBytes.
func nameLimit(err error, valueBytes int64) error {
	var named *hardening.Limit
	if err == nil || errors.As(err, &named) || Kind(err) != BudgetExceeded {
		return err
	}
	code := 0
	var raw *sqlite.Error
	if errors.As(err, &raw) {
		code = raw.Code() & 255
	}
	switch {
	case errors.Is(err, sqlite.ErrRowLimit), code == lib.SQLITE_TOOBIG:
		return errors.Join(&hardening.Limit{Bound: hardening.BoundValue, Max: valueBytes}, err)
	case code == lib.SQLITE_FULL:
		return errors.Join(&hardening.Limit{Bound: hardening.BoundDatabase, Max: RootBytes}, err)
	}
	return err
}

// Decided reports whether an error already carries a meaning, rather than a
// raw storage diagnostic that only the operation that met it can classify.
func Decided(err error) bool { return decidedKind(err) != "" }

// Limit names the budget a BudgetExceeded error ran out of.
func Limit(err error) string {
	var limit *hardening.Limit
	switch {
	case errors.As(err, &limit) && limit.Time > 0:
		return "time"
	case limit != nil:
		return "instructions"
	case errors.Is(err, sqlite.ErrRowLimit):
		return "rows"
	case errors.Is(err, graph.ErrLimit):
		return "graph"
	case errors.Is(err, ErrQuota):
		return "storage"
	}
	return "statement"
}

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
	if errors.Is(err, recordcommits.ErrUncertain) {
		return Uncertain
	}
	kind := causeKind(err)
	var limit *hardening.Limit
	switch {
	case kind == Uncertain, kind == Filling && (errors.As(err, &limit) || errors.Is(err, context.DeadlineExceeded)):
		return kind
	case errors.As(err, &limit):
		return BudgetExceeded
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, io.ErrClosedPipe):
		return Interrupted
	}
	return kind
}

func causeKind(err error) ErrorKind {
	var filling *relation.Filling
	if errors.As(err, &filling) {
		return Filling
	}
	var large *relation.TooLarge
	if errors.As(err, &large) {
		return BudgetExceeded
	}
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
	if _, ok := DatabaseHostOwnedRefusal(err); ok {
		return DatabaseHostOwned
	}
	if _, ok := PlanInvalidRefusal(err); ok {
		return PlanInvalid
	}
	if _, ok := CodeWriteRefusal(err); ok {
		return Admission
	}
	if _, ok := RecordsCodedReject(err); ok {
		return RecordsCoded
	}
	if _, ok := errors.AsType[*recordrelations.HostFaultError](err); ok {
		return RecordsFailed
	}
	var duplicate *AlreadyCommittedError
	if errors.As(err, &duplicate) {
		return AlreadyPublished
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
		if denied.HostOwned != nil {
			return classify(DatabaseHostOwned, err)
		}
		if denied.RequestInvalid != nil {
			return classify(PlanInvalid, err)
		}
		if denied.CodeWrite != nil {
			return classify(Admission, err)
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
	// names. compileError tells them apart without the schema that access hides.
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
	base := string(Kind(e.cause))
	var stmt *StatementError
	if errors.As(e.cause, &stmt) {
		base = fmt.Sprintf("statement %d: %s", stmt.Index, Kind(e.cause))
	}
	if detail := e.detail(); detail != "" {
		return base + ": " + detail
	}
	return base
}

func (e *diagnostic) detail() string {
	var failed *failedDatabaseError
	if !errors.As(e.cause, &failed) || failed.cause == nil {
		return ""
	}
	var raw *sqlite.Error
	if errors.As(failed.cause, &raw) {
		return ""
	}
	return failed.cause.Error()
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

// DatabaseTarget identifies the database whose record read failed.
type DatabaseTarget struct {
	Records bool
	RootID  string
}

type failedDatabaseError struct {
	cause  error
	target DatabaseTarget
}

func (e *failedDatabaseError) Error() string { return e.cause.Error() }
func (e *failedDatabaseError) Unwrap() error { return e.cause }

// RecoveryDatabase returns the database that failed a record read when known.
func RecoveryDatabase(err error) (DatabaseTarget, bool) {
	var failed *failedDatabaseError
	if errors.As(err, &failed) {
		return failed.target, true
	}
	return DatabaseTarget{}, false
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
	if owned, ok := DatabaseHostOwnedRefusal(err); ok {
		return owned.Table, true
	}
	if invalid, ok := PlanInvalidRefusal(err); ok {
		return invalid.Table, true
	}
	if coded, ok := RecordsCodedReject(err); ok {
		relation, _ := coded.RejectData()["database_relation"].(string)
		return relation, true
	}
	if fault, ok := SQLFault(err); ok && (fault.HeldBy == recordrelations.RootDatabase || fault.HeldBy == recordrelations.RecordsDatabase) {
		return "", true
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
