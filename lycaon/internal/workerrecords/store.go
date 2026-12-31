// Package workerrecords stores workers, their rounds, messages, delivery
// state, result dispositions, workspace preparations and prerequisites.
//
// Every mutation runs under an operation identity in one writer transaction:
// replay returns the original receipt, other content under the same identity
// is refused, and the caller's hook (an outbox event) commits with the state.
package workerrecords

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// Role names a party to a worker. The set is open: consumers handle the roles
// they know and refuse the rest, and a new role needs no schema change.
type Role string

const (
	RoleCoordinator Role = "coordinator"
	RoleWorker      Role = "worker"
	RoleHost        Role = "host"
)

func (r Role) valid() bool {
	if r == "" || len(r) > 32 {
		return false
	}
	for _, c := range r {
		if (c < 'a' || c > 'z') && c != '_' {
			return false
		}
	}
	return true
}

// Actor is the authenticated caller, taken from the execution context and
// never from message content. SessionID is the session the call runs in: the
// coordinator's session, or a worker's child session.
type Actor struct {
	SessionID   string
	Role        Role
	PrincipalID string
}

// InstructionRequest identifies a send across retries. The observed round,
// assigned job and delivery route can change after the first send.
type InstructionRequest struct {
	WorkerID, Body, Goal, AgentType string
	AskMode                         bool
}

// Op identifies one mutation. Hook runs inside the transaction after the
// state change, so its writes commit or roll back with it.
type Op struct {
	ID          string
	Instruction *InstructionRequest
	Hook        func(ctx context.Context, tx *sql.Tx, receipt any) error
}

// RefusalError is an answer of the store about a request; any other error of
// the store leaves the answer open.
type RefusalError struct{ reason string }

func (e RefusalError) Error() string { return e.reason }

func refusal(reason string) error { return RefusalError{reason} }

var (
	// ErrWorkerNotFound covers a worker outside the caller's session, so a
	// refusal never reveals another session's workers.
	ErrWorkerNotFound      = refusal("worker not found")
	ErrOperationConflict   = refusal("operation identity reused with different content")
	ErrOperationRequired   = refusal("operation identity required")
	ErrInvalidActor        = refusal("caller identity incomplete")
	ErrCoordinatorOnly     = refusal("only the worker's coordinator may do this")
	ErrNameTaken           = refusal("worker name already used in this session")
	ErrInvalidName         = refusal("worker name must be 1 to 64 characters without surrounding space")
	ErrInvalidAgent        = refusal("worker agent required")
	ErrInvalidScope        = refusal("worker scope mode must be read or write")
	ErrInvalidResultsAhead = refusal("results_ahead must be zero or greater")
	ErrBindingTaken        = refusal("workflow work already bound to another worker")
	ErrBindingInvalid      = refusal("binding belongs to another session")
	ErrWorkerClosed        = refusal("worker is closed")
	ErrRoundUnsettled      = refusal("worker already has an unsettled round")
	ErrRoundNotFound       = refusal("round not found")
	ErrInvalidRound        = refusal("round needs a job, an execution target and a valid instruction range")
	ErrJobBinding          = refusal("job belongs to another worker")
	ErrJobHasRound         = refusal("job already has a round")
	ErrJobEnded            = refusal("the worker's job was stopped before its round began")
	ErrInvalidMessage      = refusal("message needs a body or an artifact and valid roles")
	ErrMessageTooLarge     = refusal("message exceeds size limit")
	ErrReplyUnknown        = refusal("reply names no earlier message of this worker")
	ErrMessageNotFound     = refusal("message not found")
	ErrNotRecipient        = refusal("reader session is not the message recipient")
	ErrInvalidRead         = refusal("read requires a valid message identity and source")
	ErrPageStale           = refusal("delivery page is not the outstanding page")
	ErrNoRunningRound      = refusal("worker has no running round to instruct")
	ErrInvalidProfile      = refusal("worker agent and scope mode must both be set")
	ErrResultNotFound      = refusal("result not found")
	ErrAlreadyAccounted    = refusal("result already accounted for")
	ErrDispositionFinal    = refusal("result changes already landed or rejected")
	ErrInvalidDisposition  = refusal("invalid result disposition")
	ErrInvalidPreparation  = refusal("preparation binding generation must not go backwards")
	ErrReasonRequired      = refusal("a reason is required")
	ErrPrerequisiteUnknown = refusal("prerequisite names no worker in this session")
	ErrPrerequisiteSelf    = refusal("a worker cannot wait on itself")
	ErrPrerequisiteCycle   = refusal("prerequisites would form a cycle")
	ErrPrerequisiteDepth   = refusal("prerequisite chain too long to check")
)

// Store reads and writes worker records.
type Store struct {
	// Messages holds each side's delivery state and the stored history.
	Messages *Messages

	handle     db.Handle
	tx         *sql.Tx
	q          *db.Queries
	now        func() time.Time
	frameCache *roundFrameCache
}

// New returns a store over handle.
func New(handle db.Handle) *Store {
	q := db.New(handle)
	now := func() time.Time { return time.Now().UTC() }
	return &Store{
		Messages:   &Messages{handle: handle, q: q, now: now},
		handle:     handle,
		q:          q,
		now:        now,
		frameCache: newRoundFrameCache(MaxCachedRoundFrames),
	}
}

// Within returns the store bound to tx, so several operations and the caller's
// own writes take effect together. The caller commits. The bound store carries
// no Messages.
func (s *Store) Within(tx *sql.Tx) *Store {
	return &Store{handle: s.handle, tx: tx, q: s.q.WithTx(tx), now: s.now, frameCache: newRoundFrameCache(MaxCachedRoundFrames)}
}

// transact runs fn in the bound transaction, or in one of its own.
func (s *Store) transact(ctx context.Context, fn func(q *db.Queries, tx *sql.Tx) error) error {
	if s.tx != nil {
		return fn(s.q, s.tx)
	}
	return db.InTx(ctx, s.handle, s.q, nil, fn)
}

func (s *Store) stamp() string { return timelayout.Format(s.now()) }

func (a Actor) check() error {
	if strings.TrimSpace(a.SessionID) == "" || strings.TrimSpace(a.PrincipalID) == "" || !a.Role.valid() {
		return ErrInvalidActor
	}
	return nil
}

// run executes fn once per operation identity. A replay with the same kind
// and request returns the stored receipt without running fn or the hook.
func run[R any](ctx context.Context, s *Store, actor Actor, op Op, kind string, request any, fn func(q *db.Queries, tx *sql.Tx) (R, error)) (R, error) {
	if s.tx != nil {
		return runInTx(ctx, s.q, s.stamp(), actor, op, kind, request, s.tx, fn)
	}
	var zero R
	tx, err := s.handle.BeginTx(ctx, nil)
	if err != nil {
		return zero, err
	}
	defer func() { _ = tx.Rollback() }()
	receipt, err := runInTx(ctx, s.q.WithTx(tx), s.stamp(), actor, op, kind, request, tx, fn)
	if err != nil {
		return zero, err
	}
	if err := tx.Commit(); err != nil {
		return zero, err
	}
	return receipt, nil
}

func runInTx[R any](ctx context.Context, q *db.Queries, stamp string, actor Actor, op Op, kind string, request any, tx *sql.Tx, fn func(q *db.Queries, tx *sql.Tx) (R, error)) (R, error) {
	var zero R
	if err := actor.check(); err != nil {
		return zero, err
	}
	if strings.TrimSpace(op.ID) == "" {
		return zero, ErrOperationRequired
	}
	if op.Instruction != nil {
		request = op.Instruction
	}
	digest, err := requestDigest(kind, actor, request)
	if err != nil {
		return zero, err
	}
	prior, err := q.GetWorkerOperation(ctx, op.ID)
	switch {
	case err == nil:
		if prior.Kind != kind || prior.RequestDigest != digest || prior.SessionID != actor.SessionID {
			return zero, ErrOperationConflict
		}
		var receipt R
		if err := json.Unmarshal([]byte(prior.ReceiptJson), &receipt); err != nil {
			return zero, fmt.Errorf("decode receipt %s: %w", op.ID, err)
		}
		return receipt, nil
	case !db.IsNoRows(err):
		return zero, err
	}
	receipt, err := fn(q, tx)
	if err != nil {
		return zero, err
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return zero, err
	}
	if err := q.InsertWorkerOperation(ctx, db.InsertWorkerOperationParams{
		OperationID: op.ID, SessionID: actor.SessionID, Kind: kind, RequestDigest: digest,
		ReceiptJson: string(raw), CreatedAt: stamp,
	}); err != nil {
		return zero, err
	}
	if op.Hook != nil {
		if err := op.Hook(ctx, tx, receipt); err != nil {
			return zero, err
		}
	}
	return receipt, nil
}

func requestDigest(kind string, actor Actor, request any) (string, error) {
	raw, err := json.Marshal(struct {
		Kind    string `json:"kind"`
		Role    Role   `json:"role"`
		Sender  string `json:"sender"`
		Request any    `json:"request"`
	}{kind, actor.Role, actor.PrincipalID, request})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// side reports how the actor relates to the worker.
type side int

const (
	sideNone side = iota
	sideCoordinator
	sideWorker
)

// recipient is the role that messages to this side are addressed to.
func (s side) recipient() Role {
	if s == sideCoordinator {
		return RoleCoordinator
	}
	return RoleWorker
}

// actorSide requires the role to match the session it acts in; a mismatch has
// no side. The host settles rounds in the coordinator's session.
func actorSide(w db.Workers, actor Actor) side {
	switch actor.Role {
	case RoleCoordinator, RoleHost:
		if actor.SessionID == w.SessionID {
			return sideCoordinator
		}
	case RoleWorker:
		if w.ChildSessionID.Valid && actor.SessionID == w.ChildSessionID.String {
			return sideWorker
		}
	}
	return sideNone
}

// loadWorker returns the worker when the actor may see it.
func loadWorker(ctx context.Context, q *db.Queries, actor Actor, workerID string) (db.Workers, side, error) {
	w, err := q.GetWorker(ctx, strings.TrimSpace(workerID))
	if db.IsNoRows(err) {
		return db.Workers{}, sideNone, ErrWorkerNotFound
	}
	if err != nil {
		return db.Workers{}, sideNone, err
	}
	sd := actorSide(w, actor)
	if sd == sideNone {
		return db.Workers{}, sideNone, ErrWorkerNotFound
	}
	return w, sd, nil
}

// coordinatorWorkerAnyState returns a worker, open or closed, for its
// coordinator; reads of a closed worker's history stay allowed.
func coordinatorWorkerAnyState(ctx context.Context, q *db.Queries, actor Actor, workerID string) (db.Workers, error) {
	w, sd, err := loadWorker(ctx, q, actor, workerID)
	if err != nil {
		return w, err
	}
	if sd != sideCoordinator {
		return w, ErrCoordinatorOnly
	}
	return w, nil
}

// coordinatorWorker returns an open worker for its coordinator, or for the host
// that settles its rounds.
func coordinatorWorker(ctx context.Context, q *db.Queries, actor Actor, workerID string) (db.Workers, error) {
	w, sd, err := loadWorker(ctx, q, actor, workerID)
	if err != nil {
		return w, err
	}
	if sd != sideCoordinator {
		return w, ErrCoordinatorOnly
	}
	if w.ClosedAt.Valid {
		return w, ErrWorkerClosed
	}
	return w, nil
}

func nullString(s string) sql.NullString {
	s = strings.TrimSpace(s)
	return sql.NullString{String: s, Valid: s != ""}
}

func nullInt(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: v > 0} }

// Operation returns the receipt an operation identity already recorded for
// this session, so a caller composing several operations can replay its
// first outcome. ok is false for an identity not used yet.
func (s *Store) Operation(ctx context.Context, actor Actor, op Op) (kind string, receipt json.RawMessage, ok bool, err error) {
	if err := actor.check(); err != nil {
		return "", nil, false, err
	}
	prior, err := s.q.GetWorkerOperation(ctx, strings.TrimSpace(op.ID))
	if db.IsNoRows(err) {
		return "", nil, false, nil
	}
	if err != nil {
		return "", nil, false, err
	}
	if prior.SessionID != actor.SessionID {
		return "", nil, false, ErrOperationConflict
	}
	if op.Instruction != nil {
		digest, err := requestDigest(prior.Kind, actor, op.Instruction)
		if err != nil {
			return "", nil, false, err
		}
		if digest != prior.RequestDigest {
			return "", nil, false, ErrOperationConflict
		}
	}
	return prior.Kind, json.RawMessage(prior.ReceiptJson), true, nil
}
