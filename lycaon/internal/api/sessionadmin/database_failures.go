package sessionadmin

import (
	"errors"
	"net/http"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// refusedDatabase reports an answer about the request itself: no such
// database, a changed assignment or a change this caller may not make. The
// route names the field or proposal it concerns.
func refusedDatabase(err error) bool {
	return shell.Kind(err).IsRequest() && !errors.Is(err, workspace.ErrConflict)
}

// databaseFailure answers every cause that means the same on each database
// route. It writes nothing for a refusedDatabase error and reports false.
func (s *Lifecycle) databaseFailure(w http.ResponseWriter, r *http.Request, err error) bool {
	var source *workspace.SourceError
	changing := errors.As(err, &source)
	if !changing && refusedDatabase(err) {
		return false
	}
	kind := shell.Kind(err)
	switch {
	case changing:
		s.responses.FailDetails(w, wire.ApiErrorCodeDatabaseSourceRefused, map[string]any{"reason": string(source.Reason)}, "the proposal cannot change its files yet")
	case errors.Is(err, workspace.ErrConflict):
		s.responses.Fail(w, wire.ApiErrorCodeIdempotencyConflict, "operation_id was already used for a different database operation")
	case kind == shell.Uncertain || kind == shell.AlreadyPublished:
		s.responses.Logger.ErrorContext(r.Context(), "database change unconfirmed", "error", err, "path", r.URL.Path, "method", r.Method)
		s.responses.Fail(w, wire.ApiErrorCodeDatabaseCommitUnconfirmed, "the change may already be saved; check it before starting another one")
	case kind == shell.Busy:
		s.responses.Fail(w, wire.ApiErrorCodeDatabaseBusy, "another operation is using the database")
	case kind == shell.BudgetExceeded:
		s.responses.Fail(w, wire.ApiErrorCodeDatabaseLimitReached, "the database operation reached a resource limit")
	case kind == shell.Recovery:
		s.responses.Fail(w, wire.ApiErrorCodeDatabaseDamaged, "the saved database is damaged or incomplete; a new chat starts with a new database")
	case kind == shell.Unreadable:
		s.responses.Logger.ErrorContext(r.Context(), "database could not be read", "error", err, "path", r.URL.Path, "method", r.Method)
		s.responses.Unavailable(w, wire.ApiErrorCodeDatabaseUnreadable, "the database could not be read")
	default:
		s.responses.InternalError(w, r, err)
	}
	return true
}

// accessChanged answers a request whose caller lost the view it needs. It says
// nothing about a commit the caller asked about.
func (s *Lifecycle) accessChanged(w http.ResponseWriter) {
	s.responses.Fail(w, wire.ApiErrorCodeDatabaseAccessChanged, "this chat's database access changed")
}

// databaseOperation names one change that a person approved.
type databaseOperation struct{ session, id string }

// databaseOperationState is what this process knows of an operation.
type databaseOperationState int

const (
	operationRunning databaseOperationState = iota
	operationChecked
)

// beginDatabaseChange admits an operation's change once. Until end, a missing
// receipt does not mean that nothing was saved.
func (s *Lifecycle) beginDatabaseChange(w http.ResponseWriter, session, id string) (end func(), ok bool) {
	key := databaseOperation{session: session, id: id}
	if _, known := s.databaseOperations.LoadOrStore(key, operationRunning); known {
		s.commitUnconfirmed(w)
		return nil, false
	}
	return func() { s.databaseOperations.Delete(key) }, true
}

// beginDatabaseCheck closes the operation to a change that has not arrived
// yet, so that a missing receipt stays the last word on it.
func (s *Lifecycle) beginDatabaseCheck(w http.ResponseWriter, session, id string) (ok bool) {
	state, _ := s.databaseOperations.LoadOrStore(databaseOperation{session: session, id: id}, operationChecked)
	if state == operationRunning {
		s.commitUnconfirmed(w)
		return false
	}
	return true
}

// clearDatabaseChecked removes a checked marker once a stored receipt speaks
// for the operation, while leaving running operations untouched.
func (s *Lifecycle) clearDatabaseChecked(session, id string) {
	s.databaseOperations.CompareAndDelete(databaseOperation{session: session, id: id}, operationChecked)
}

// clearSessionDatabaseOperations removes checked operation markers for a chat
// when it closes.
func (s *Lifecycle) clearSessionDatabaseOperations(session string) {
	s.databaseOperations.Range(func(k, v any) bool {
		op, ok := k.(databaseOperation)
		if ok && op.session == session && v == operationChecked {
			s.databaseOperations.CompareAndDelete(op, operationChecked)
		}
		return true
	})
}

func (s *Lifecycle) commitUnconfirmed(w http.ResponseWriter) {
	s.responses.Fail(w, wire.ApiErrorCodeDatabaseCommitUnconfirmed, "the change may still be saved; check it before starting another one")
}

// withoutDatabase reports an answer about the caller's authority: it has no
// such database, or its assignment or permission changed.
func withoutDatabase(err error) bool {
	return errors.Is(err, workspace.ErrUnavailable) || errors.Is(err, workspace.ErrStale)
}

// gapReason names a failed read of a database the caller may see.
func gapReason(cause error) wire.DatabaseGapReason {
	kind := shell.Kind(cause)
	switch {
	case errors.Is(cause, workspace.ErrMoving):
		return wire.DatabaseGapBusy
	case kind == shell.Busy:
		return wire.DatabaseGapWriting
	case kind == shell.Stale:
		return wire.DatabaseGapChanged
	case kind == shell.Recovery:
		return wire.DatabaseGapRecovery
	case kind == shell.BudgetExceeded:
		return wire.DatabaseGapLimit
	default:
		return wire.DatabaseGapUnavailable
	}
}
