package shell

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/recordsql"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// StagedOp identifies the DML operation of a staged record request.
type StagedOp string

const (
	StagedInsert StagedOp = "insert"
	StagedUpdate StagedOp = "update"
	StagedDelete StagedOp = "delete"
)

// ReservationPhase distinguishes a prepared (uncommitted) reservation from one
// durably anchored to a committed SQLite transaction.
type ReservationPhase string

const (
	ReservationPrepared  ReservationPhase = "prepared"
	ReservationCommitted ReservationPhase = "committed"
)

// StagedMutation is one normalized, immutable request row staged by a SQL
// transaction against a writable record relation.
type StagedMutation struct {
	ID       string                           `json:"id"`
	Relation string                           `json:"relation"`
	Op       StagedOp                         `json:"op"`
	RowID    int64                            `json:"row_id"`
	MintedID any                              `json:"minted_id,omitempty"`
	Columns  []string                         `json:"columns,omitempty"`
	Values   map[string]any                   `json:"values,omitempty"`
	Before   map[string]any                   `json:"before,omitempty"`
	Settles  recordrelations.SettlementTiming `json:"settles"`
	Effect   recordrelations.EffectClass      `json:"effect,omitempty"`
}

// CommitReceipt identifies one durable commit unit for idempotent settlement
// and crash recovery. Replay is bound to SessionIncarnation, Principal,
// OperationID+Ordinal, Binding, and exact typed PayloadDigest.
type CommitReceipt struct {
	SessionID          string `json:"session_id"`
	SessionIncarnation string `json:"session_incarnation"`
	Principal          string `json:"principal"`
	OperationID        string `json:"operation_id"`
	Ordinal            int    `json:"ordinal"`
	Binding            string `json:"binding,omitempty"`
	PayloadDigest      string `json:"payload_digest"`
}

// ComponentOutcome records the per-relation apply result inside a commit or
// recovery report.
type ComponentOutcome struct {
	Relation string   `json:"relation"`
	Status   string   `json:"status"` // applied, unchanged, refused
	Added    []string `json:"added,omitempty"`
	Updated  []string `json:"updated,omitempty"`
	Retired  []string `json:"retired,omitempty"`
	Reason   string   `json:"reason,omitempty"`
}

// SettlementOutcome is the durable terminal (or partial-progress) decision
// recorded for one commit.
type SettlementOutcome struct {
	Receipt      CommitReceipt      `json:"receipt"`
	Status       string             `json:"status"` // applied, unchanged, refused, discarded, partial_recovery
	Reason       string             `json:"reason,omitempty"`
	RowID        string             `json:"row_id,omitempty"`
	CommitDone   bool               `json:"commit_done"`
	DeferredDone bool               `json:"deferred_done"`
	Components   []ComponentOutcome `json:"components,omitempty"`
}

// ErrReviewDenied marks an explicit human or policy denial returned by
// RequestSettler.Approve. Approval backend failures (such as I/O, network, or
// store errors) must not wrap ErrReviewDenied so they classify separately from
// an explicit denial.
var ErrReviewDenied = errors.New("request approval denied")

// Reservation is the durable record held across the commit and deferred
// invocation-end settlement lifecycle.
type Reservation struct {
	Receipt      CommitReceipt    `json:"receipt"`
	Phase        ReservationPhase `json:"phase"`
	ClaimOwner   string           `json:"claim_owner,omitempty"`
	ClaimFence   string           `json:"claim_fence,omitempty"`
	Mutations    []StagedMutation `json:"mutations,omitempty"`
	Deferred     []StagedMutation `json:"deferred,omitempty"`
	CommitDone   bool             `json:"commit_done"`
	DeferredDone bool             `json:"deferred_done"`
}

// RequestSettler implements the 2-phase durable settlement contract shared by
// all writable record relations (plan, plan_checks, result_acknowledgements,
// shared_findings, and worker-record relations).
type RequestSettler interface {
	// LookupDecision returns the previously recorded decision for receipt, if
	// any. Callers validate SessionIncarnation, Principal, Binding, and
	// PayloadDigest and reject mismatches with ErrOperationConflict.
	LookupDecision(ctx context.Context, receipt CommitReceipt) (SettlementOutcome, bool, error)

	// Approve obtains PW03 approval over the commit's normalized mutations when
	// required by mode/effect class. No reservation is held during approval.
	Approve(ctx context.Context, receipt CommitReceipt, mutations []StagedMutation) error

	// ReserveAndValidate atomically acquires a prepared reservation
	// (Phase == ReservationPrepared) and validates the entire staged set against
	// current host state. On failure it releases the reservation and returns a
	// typed *admit.RequestInvalidError.
	ReserveAndValidate(ctx context.Context, receipt CommitReceipt, mutations []StagedMutation) (Reservation, error)

	// CommitReservation durably anchors a prepared reservation to its actual
	// SQLite commit (Phase = ReservationCommitted), persisting any deferred
	// invocation_end mutations with their own progress under the common decision.
	CommitReservation(ctx context.Context, receipt CommitReceipt) (Reservation, error)

	// ApplyCommit applies res.Mutations (commit-settled) in one durable
	// transaction, marks CommitDone = true, records progress against the common
	// decision, and releases the reservation only when no pending deferred work
	// remains (DeferredDone == true).
	ApplyCommit(ctx context.Context, res Reservation) (SettlementOutcome, error)

	// ApplyDeferred applies res.Deferred (invocation_end-settled) once at actual
	// invocation end or startup recovery, marks DeferredDone = true, updates the
	// common decision, and releases the reservation.
	ApplyDeferred(ctx context.Context, res Reservation) (SettlementOutcome, error)

	// ReleaseReservation releases a prepared reservation on abort before commit,
	// or an already-completed reservation during recovery.
	ReleaseReservation(ctx context.Context, receipt CommitReceipt) error
}

// FailureRecorder optionally persists a terminal failure or partial outcome
// and releases the reservation atomically when live ApplyCommit fails.
// If this returns an error, the reservation MUST remain intact for retry.
type FailureRecorder interface {
	RecordFailureAndRelease(ctx context.Context, res Reservation, outcome SettlementOutcome, cause error) error
}

// RecoveryScope bounds startup recovery to abandoned reservations owned by one
// session under a fenced claim.
type RecoveryScope struct {
	SessionID string
	OwnerID   string
	Fence     string
}

// RecoveryConfig pairs a RecoveryStore with its fenced RecoveryScope for
// outbox-witness-driven recovery on writable database reopen.
type RecoveryConfig struct {
	Store RecoveryStore
	Scope RecoveryScope
}

// RecoveryStore exposes abandoned owned reservations for fenced startup
// recovery, independently of ordinary reads and live writers.
type RecoveryStore interface {
	// ListAbandonedReservations returns only abandoned reservations owned by
	// scope.SessionID (never another live writer's active reservation).
	ListAbandonedReservations(ctx context.Context, scope RecoveryScope) ([]Reservation, error)
	// ClaimReservation atomically acquires a fenced claim on an abandoned
	// reservation. Returns (claimed, false, nil) if a concurrent live writer or
	// another recovery pass already owns or completed the reservation.
	ClaimReservation(ctx context.Context, receipt CommitReceipt, scope RecoveryScope) (Reservation, bool, error)
	// HasCommitWitness reports whether a prepared reservation has a durable
	// commit witness proving its owning SQLite transaction committed.
	HasCommitWitness(ctx context.Context, receipt CommitReceipt) (bool, error)
	// RecordRecoveryFailureAndRelease atomically records the terminal refusal or
	// partial outcome AND releases the reservation in one durable transaction
	// under res.ClaimFence. If this returns an error, the reservation MUST
	// remain intact for retry.
	RecordRecoveryFailureAndRelease(ctx context.Context, res Reservation, outcome SettlementOutcome, cause error) error
}

// RecoveryReport summarizes the startup recovery action taken for one held
// reservation.
type RecoveryReport struct {
	Receipt   CommitReceipt
	Outcome   SettlementOutcome
	Skipped   bool  // already decided and complete
	Discarded bool  // uncommitted ReservationPrepared discarded without apply
	Err       error // non-nil on conflict, apply failure, or persistence/release error
}

// RequestInvocationState owns the invocation-wide monotonic commit ordinal
// allocator and durably committed deferred (invocation_end) reservations across
// all connections of one host invocation (including close-and-reopen).
type RequestInvocationState struct {
	mu       sync.Mutex
	ordinal  int
	deferred []Reservation
}

// NewRequestInvocationState creates invocation-scoped request commit state.
func NewRequestInvocationState() *RequestInvocationState {
	return &RequestInvocationState{}
}

func (st *RequestInvocationState) nextOrdinal() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.ordinal++
	return st.ordinal
}

func (st *RequestInvocationState) recordDeferred(res Reservation) {
	if st == nil || len(res.Deferred) == 0 || res.DeferredDone {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.deferred = append(st.deferred, cloneReservation(res))
}

// PendingDeferred returns a defensive copy of committed invocation_end
// reservations awaiting invocation-end settlement.
func (st *RequestInvocationState) PendingDeferred() []Reservation {
	if st == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]Reservation, len(st.deferred))
	for i, r := range st.deferred {
		out[i] = cloneReservation(r)
	}
	return out
}

// SettleInvocationEnd applies every committed deferred (invocation_end)
// reservation once at actual invocation end (including after a later statement
// error). Returns all outcomes and any joined errors while preserving
// unsettled reservations on failure so startup recovery can still replay them.
func (st *RequestInvocationState) SettleInvocationEnd(ctx context.Context, settler RequestSettler) ([]SettlementOutcome, error) {
	if st == nil || settler == nil {
		return nil, nil
	}
	st.mu.Lock()
	pending := st.deferred
	st.deferred = nil
	st.mu.Unlock()
	if len(pending) == 0 {
		return nil, nil
	}
	var outcomes []SettlementOutcome
	var remaining []Reservation
	var errs []error
	for _, res := range pending {
		if prior, ok, err := settler.LookupDecision(ctx, res.Receipt); err != nil {
			remaining = append(remaining, res)
			errs = append(errs, err)
			continue
		} else if ok {
			if err := validateReceiptMatch(res.Receipt, prior.Receipt); err != nil {
				remaining = append(remaining, res)
				errs = append(errs, err)
				continue
			}
			if prior.DeferredDone {
				outcomes = append(outcomes, prior)
				continue
			}
		}
		out, err := settler.ApplyDeferred(ctx, res)
		if err != nil {
			remaining = append(remaining, res)
			errs = append(errs, err)
			continue
		}
		out.Receipt = res.Receipt
		outcomes = append(outcomes, out)
	}
	if len(remaining) > 0 {
		st.mu.Lock()
		st.deferred = append(remaining, st.deferred...)
		st.mu.Unlock()
	}
	return outcomes, errors.Join(errs...)
}

// RecoverReservations replays only abandoned owned reservations under a fenced
// claim, independently of ordinary reads and live writers:
//   - Live or unowned reservations are never claimed or released.
//   - Prepared reservations with a durable commit witness are promoted to
//     ReservationCommitted and applied once; those without a witness are
//     discarded without applying.
//   - Committed reservations replay only unapplied commit and/or deferred parts.
//   - Transient persistence/release errors never destroy recoverable evidence.
//   - Unrelated reservations continue recovering; all failures are surfaced.
func RecoverReservations(ctx context.Context, store RecoveryStore, settler RequestSettler, scope RecoveryScope) ([]RecoveryReport, error) {
	if store == nil || settler == nil || scope.OwnerID == "" || scope.Fence == "" {
		return nil, fail(Admission, "missing recovery store, request settler, or claim fence")
	}
	held, err := store.ListAbandonedReservations(ctx, scope)
	if err != nil {
		return nil, err
	}
	reports := make([]RecoveryReport, 0, len(held))
	var errs []error
	for _, candidate := range held {
		if scope.SessionID != "" && candidate.Receipt.SessionID != scope.SessionID {
			continue
		}
		res, claimed, claimErr := store.ClaimReservation(ctx, candidate.Receipt, scope)
		if claimErr != nil {
			reports = append(reports, RecoveryReport{Receipt: candidate.Receipt, Err: claimErr})
			errs = append(errs, claimErr)
			continue
		}
		if !claimed {
			continue
		}
		if res.ClaimOwner == "" {
			res.ClaimOwner = scope.OwnerID
		}
		if res.ClaimFence == "" {
			res.ClaimFence = scope.Fence
		}
		if res.Phase == ReservationPrepared {
			witnessed, wErr := store.HasCommitWitness(ctx, res.Receipt)
			if wErr != nil {
				reports = append(reports, RecoveryReport{Receipt: res.Receipt, Err: wErr})
				errs = append(errs, wErr)
				continue
			}
			if !witnessed {
				relErr := settler.ReleaseReservation(ctx, res.Receipt)
				rep := RecoveryReport{Receipt: res.Receipt, Discarded: relErr == nil, Err: relErr}
				reports = append(reports, rep)
				if relErr != nil {
					errs = append(errs, relErr)
				}
				continue
			}
			promoted, cErr := settler.CommitReservation(ctx, res.Receipt)
			if cErr != nil {
				reports = append(reports, RecoveryReport{Receipt: res.Receipt, Err: cErr})
				errs = append(errs, cErr)
				continue
			}
			if len(promoted.Mutations) == 0 && len(promoted.Deferred) == 0 {
				promoted.Mutations = res.Mutations
				promoted.Deferred = res.Deferred
			}
			promoted.Receipt = res.Receipt
			promoted.Phase = ReservationCommitted
			promoted.ClaimOwner = res.ClaimOwner
			promoted.ClaimFence = res.ClaimFence
			res = promoted
		}
		prior, hasPrior, lookupErr := settler.LookupDecision(ctx, res.Receipt)
		if lookupErr != nil {
			reports = append(reports, RecoveryReport{Receipt: res.Receipt, Err: lookupErr})
			errs = append(errs, lookupErr)
			continue
		}
		if hasPrior {
			if matchErr := validateReceiptMatch(res.Receipt, prior.Receipt); matchErr != nil {
				reports = append(reports, RecoveryReport{Receipt: res.Receipt, Outcome: prior, Err: matchErr})
				errs = append(errs, matchErr)
				continue
			}
			if prior.CommitDone {
				res.CommitDone = true
			}
			if prior.DeferredDone {
				res.DeferredDone = true
			}
		}
		needCommit := len(res.Mutations) > 0 && !res.CommitDone
		needDeferred := len(res.Deferred) > 0 && !res.DeferredDone
		if !needCommit && !needDeferred {
			relErr := settler.ReleaseReservation(ctx, res.Receipt)
			reports = append(reports, RecoveryReport{Receipt: res.Receipt, Outcome: prior, Skipped: relErr == nil, Err: relErr})
			if relErr != nil {
				errs = append(errs, relErr)
			}
			continue
		}
		var lastOutcome SettlementOutcome
		var stageErr error
		if needCommit {
			out, applyErr := settler.ApplyCommit(ctx, res)
			out.Receipt = res.Receipt
			lastOutcome = out
			if applyErr != nil {
				stageErr = applyErr
			} else {
				res.CommitDone = true
			}
		}
		if stageErr == nil && needDeferred {
			out, applyErr := settler.ApplyDeferred(ctx, res)
			out.Receipt = res.Receipt
			lastOutcome = out
			if applyErr != nil {
				stageErr = applyErr
			} else {
				res.DeferredDone = true
			}
		}
		if stageErr != nil {
			if lastOutcome.Status == "" {
				lastOutcome.Status = "partial_recovery"
			}
			lastOutcome.Receipt = res.Receipt
			recErr := store.RecordRecoveryFailureAndRelease(ctx, res, lastOutcome, stageErr)
			combined := errors.Join(stageErr, recErr)
			reports = append(reports, RecoveryReport{Receipt: res.Receipt, Outcome: lastOutcome, Err: combined})
			errs = append(errs, combined)
			continue
		}
		reports = append(reports, RecoveryReport{Receipt: res.Receipt, Outcome: lastOutcome})
	}
	return reports, errors.Join(errs...)
}

// requestSettlement owns per-session record-request staging coordination,
// approval, durable commit witnessing, and post-commit effect application.
type requestSettlement struct {
	records   *recordsql.Module
	copyState *CopyState
	reqState  *RequestInvocationState
	in        *Invocation
	result    *Result
	rollback  func(context.Context)
}

type preparedRecordCommit struct {
	receipt   CommitReceipt
	res       Reservation
	replayed  bool
	prior     SettlementOutcome
	committed bool
}

// prepare executes Phase A before commit: builds stable intent commit identity,
// checks durable decision idempotency, obtains PW03 approval without holding a
// reservation, and acquires a prepared reservation.
func (r *requestSettlement) prepare(ctx context.Context) (*preparedRecordCommit, error) {
	if r == nil || r.records == nil || !r.records.HasStagedMutations() {
		return nil, nil
	}
	raw := r.records.StagedMutations()
	if len(raw) == 0 {
		return nil, nil
	}
	if ref, refused := r.copyState.Refused(); refused {
		r.rollback(ctx)
		return nil, classify(RecordsCopyRefused, ref)
	}
	if r.in.RequestSettler == nil {
		return nil, fail(Admission, "host request settler unavailable")
	}
	if r.in.OperationID == "" {
		return nil, fail(Admission, "persistent host request requires operation identity")
	}
	receipt := CommitReceipt{
		SessionID:          r.in.SessionID,
		SessionIncarnation: r.in.SessionIncarnation,
		Principal:          r.in.Principal,
		OperationID:        r.in.OperationID,
		Ordinal:            r.reqState.nextOrdinal(),
		Binding:            r.in.Binding,
	}
	mutations, digest, err := convertStagedMutations(receipt, raw)
	if err != nil {
		return nil, err
	}
	receipt.PayloadDigest = digest
	settler := r.in.RequestSettler

	if prior, ok, err := settler.LookupDecision(ctx, receipt); err != nil {
		return nil, err
	} else if ok {
		if err := validateReceiptMatch(receipt, prior.Receipt); err != nil {
			return nil, err
		}
		return &preparedRecordCommit{receipt: receipt, replayed: true, prior: prior}, nil
	}

	// Step 1: Approval (no reservation held while awaiting approval).
	if err := settler.Approve(ctx, receipt, cloneStagedMutations(mutations)); err != nil {
		if errors.Is(err, ErrReviewDenied) || Kind(err) == ReviewDenied {
			return nil, classify(ReviewDenied, err)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, classify(Admission, err)
	}

	// Step 2 & 3: Reserve (Phase = ReservationPrepared) and validate whole commit.
	res, err := settler.ReserveAndValidate(ctx, receipt, cloneStagedMutations(mutations))
	if err != nil {
		if _, ok := PlanInvalidRefusal(err); ok {
			return nil, classify(PlanInvalid, err)
		}
		if _, ok := DatabaseHostOwnedRefusal(err); ok {
			return nil, classify(DatabaseHostOwned, err)
		}
		return nil, err
	}
	res.Receipt = receipt
	if res.Phase == "" {
		res.Phase = ReservationPrepared
	}
	// Partition commit-settled vs invocation_end-settled mutations if settler left them unified.
	if len(res.Deferred) == 0 && len(res.Mutations) > 0 {
		var commitMuts, endMuts []StagedMutation
		for _, m := range res.Mutations {
			if m.Settles == recordrelations.SettleInvocationEnd {
				endMuts = append(endMuts, m)
			} else {
				commitMuts = append(commitMuts, m)
			}
		}
		res.Mutations = commitMuts
		res.Deferred = endMuts
	}
	return &preparedRecordCommit{receipt: receipt, res: res}, nil
}

// abort releases an uncommitted prepared reservation if commit or a preceding
// check fails before the durable commit witness is recorded.
func (r *requestSettlement) abort(ctx context.Context, prep *preparedRecordCommit) {
	if r == nil || prep == nil || prep.replayed || prep.committed || r.in.RequestSettler == nil {
		return
	}
	_ = r.in.RequestSettler.ReleaseReservation(context.WithoutCancel(ctx), prep.receipt)
}

// commitWitness durably transitions the prepared reservation to
// ReservationCommitted before any host effects execute.
func (r *requestSettlement) commitWitness(ctx context.Context, prep *preparedRecordCommit) error {
	if r == nil || prep == nil || prep.replayed || prep.committed {
		return nil
	}
	settler := r.in.RequestSettler
	committed, err := settler.CommitReservation(context.WithoutCancel(ctx), prep.receipt)
	if err != nil {
		return err
	}
	prep.committed = true
	if len(committed.Mutations) == 0 && len(committed.Deferred) == 0 {
		committed.Mutations = prep.res.Mutations
		committed.Deferred = prep.res.Deferred
	}
	committed.Receipt = prep.receipt
	committed.Phase = ReservationCommitted
	prep.res = committed
	return nil
}

// applyCommitted applies commit-settled mutations after the commit witness is
// durable, records truthful terminal outcomes on failure, and queues deferred
// invocation_end mutations on RequestInvocationState.
func (r *requestSettlement) applyCommitted(ctx context.Context, prep *preparedRecordCommit) error {
	if r == nil || prep == nil {
		return nil
	}
	if prep.replayed {
		r.result.RequestCommits = append(r.result.RequestCommits, prep.prior)
		return nil
	}
	settler := r.in.RequestSettler
	committed := prep.res
	if len(committed.Mutations) > 0 && !committed.CommitDone {
		outcome, applyErr := settler.ApplyCommit(context.WithoutCancel(ctx), committed)
		outcome.Receipt = prep.receipt
		if applyErr != nil {
			if outcome.Status == "" {
				if _, ok := PlanInvalidRefusal(applyErr); ok {
					outcome.Status = "refused"
				} else if _, ok := DatabaseHostOwnedRefusal(applyErr); ok {
					outcome.Status = "refused"
				} else {
					outcome.Status = "failed"
				}
			}
			r.result.RequestCommits = append(r.result.RequestCommits, outcome)
			if rec, ok := settler.(FailureRecorder); ok {
				recErr := rec.RecordFailureAndRelease(context.WithoutCancel(ctx), committed, outcome, applyErr)
				return errors.Join(applyErr, recErr)
			}
			return applyErr
		}
		r.result.RequestCommits = append(r.result.RequestCommits, outcome)
	}
	if len(committed.Deferred) > 0 && !committed.DeferredDone {
		r.reqState.recordDeferred(committed)
	}
	return nil
}

// beginStatement enforces pre-step copy protection, attaches the per-row copy
// check, and snapshots staged mutations so a mid-statement failure inside an
// explicit transaction rolls back only this statement.
func (r *requestSettlement) beginStatement(p *admit.Plan, nonPersistable []string) error {
	if r == nil || !p.HasRequestWrites() {
		return nil
	}
	extNonPersistable := nonPersistableExcludingTargets(nonPersistable, p.RequestWrites)
	if err := r.checkWriteCopyPreStep(p, extNonPersistable); err != nil {
		return err
	}
	r.records.SetCopyCheck(func(relation string, cols []string, vals map[string]any) error {
		return r.copyState.CheckHostRequest(HostRequest{Table: relation, Columns: cols, Payload: vals}, r.in.IsMintedID, extNonPersistable)
	})
	r.records.BeginStatementWrite()
	return nil
}

// endStatement finishes or rolls back statement-level record staging.
func (r *requestSettlement) endStatement(ctx context.Context, p *admit.Plan, auto bool, execErr error) {
	if r == nil || !p.HasRequestWrites() {
		return
	}
	r.records.SetCopyCheck(nil)
	if execErr != nil {
		if auto {
			r.rollback(ctx)
		} else {
			r.records.RollbackStatementWrite()
		}
		return
	}
	r.records.CommitStatementWrite()
}

// writeOutboxWitness records a durable commit witness inside an in-flight dirty
// SQLite transaction before publication so a crash after SQLite COMMIT and
// before CommitReservation still promotes and settles the request once.
func (r *requestSettlement) writeOutboxWitness(ctx context.Context, c *sql.Conn, prep *preparedRecordCommit) (string, error) {
	if r == nil || prep == nil || prep.replayed {
		return "", nil
	}
	wID, wPayload, err := encodeRecordCommitWitness(prep.receipt)
	if err != nil {
		return "", err
	}
	if _, err := c.ExecContext(ctx, "INSERT INTO main.howl_outbox VALUES(?,?)", wID, string(wPayload)); err != nil {
		return "", err
	}
	return wID, nil
}

// checkWriteCopyPreStep enforces the saved-copy rule BEFORE stepping a
// statement that writes to any protected column of a writable record relation.
func (r *requestSettlement) checkWriteCopyPreStep(p *admit.Plan, nonPersistable []string) error {
	if r == nil || (!r.copyState.HasNonPersistable() && len(nonPersistable) == 0) {
		return nil
	}
	if ref, ok := r.copyState.Refused(); ok {
		return classify(RecordsCopyRefused, ref)
	}
	for o, cols := range p.RequestWriteCols {
		for col := range cols {
			spec := LookupWritableColumn(o.Name, col)
			if spec.Domain == CopyDomainProtected {
				if err := r.copyState.CheckWrite(o.Name, nonPersistable); err != nil {
					return classify(RecordsCopyRefused, err)
				}
			}
		}
	}
	return nil
}

const recordCommitWitnessPrefix = "rcw:"

func encodeRecordCommitWitness(receipt CommitReceipt) (string, []byte, error) {
	payload, err := json.Marshal(receipt)
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(payload)
	return recordCommitWitnessPrefix + hex.EncodeToString(sum[:16]), payload, nil
}

func decodeRecordCommitWitness(id, payload string) (CommitReceipt, error) {
	var receipt CommitReceipt
	if err := json.Unmarshal([]byte(payload), &receipt); err != nil {
		return CommitReceipt{}, fail(Recovery, "invalid record commit witness")
	}
	expectedID, _, err := encodeRecordCommitWitness(receipt)
	if err != nil || expectedID != id {
		return CommitReceipt{}, fail(Recovery, "record commit witness mismatch")
	}
	return receipt, nil
}

func validateReceiptMatch(want, got CommitReceipt) error {
	if got.SessionIncarnation != want.SessionIncarnation ||
		got.Principal != want.Principal ||
		got.Binding != want.Binding ||
		got.PayloadDigest != want.PayloadDigest {
		return classify(Stale, ErrOperationConflict)
	}
	return nil
}

// typedIntentRecord captures the stable agent-authored intent of one staged
// mutation, excluding newly minted host IDs and synthetic rowids so exact
// retries match even under a strictly monotonic ID minter.
type typedIntentRecord struct {
	Relation string                           `json:"relation"`
	Op       StagedOp                         `json:"op"`
	Columns  []string                         `json:"columns,omitempty"`
	Values   map[string]outboxScalarValue     `json:"values,omitempty"`
	Before   map[string]outboxScalarValue     `json:"before,omitempty"`
	Settles  recordrelations.SettlementTiming `json:"settles"`
	Effect   recordrelations.EffectClass      `json:"effect,omitempty"`
}

func encodeIntentScalarMap(in map[string]any, excludeCol string, mintedPlaceholders map[string]string) (map[string]outboxScalarValue, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make(map[string]outboxScalarValue, len(in))
	for k, v := range in {
		if excludeCol != "" && admit.Fold(k) == admit.Fold(excludeCol) {
			continue
		}
		sv, err := encodeOutboxScalar(v)
		if err != nil {
			return nil, err
		}
		if len(mintedPlaceholders) > 0 && strings.HasSuffix(admit.Fold(k), "_id") {
			if ph, ok := mintedPlaceholders[scalarPlaceholderKey(sv)]; ok {
				sv = outboxScalarValue{Kind: "minted_ref", Text: ph}
			}
		}
		out[k] = sv
	}
	return out, nil
}

func scalarPlaceholderKey(sv outboxScalarValue) string {
	var b strings.Builder
	b.WriteString(sv.Kind)
	b.WriteByte(':')
	switch sv.Kind {
	case "text", "minted_ref":
		b.WriteString(strconv.Itoa(len(sv.Text)))
		b.WriteByte(':')
		b.WriteString(sv.Text)
	case "int":
		b.WriteString(strconv.FormatInt(sv.Int, 10))
	case "float":
		b.WriteString(strconv.FormatUint(math.Float64bits(sv.Float), 16))
	case "bool":
		b.WriteString(strconv.FormatBool(sv.Bool))
	case "bytes":
		if sv.Bytes != nil {
			b.WriteString(strconv.Itoa(len(*sv.Bytes)))
			b.WriteByte(':')
			b.Write(*sv.Bytes)
		}
	}
	return b.String()
}

func convertStagedMutations(receipt CommitReceipt, raw []recordsql.StagedMutation) ([]StagedMutation, string, error) {
	out := make([]StagedMutation, len(raw))
	encoded := make([]typedIntentRecord, len(raw))
	mintedPlaceholders := map[string]string{}
	mintedCount := 0
	for i, m := range raw {
		vals, err := cloneScalarMap(m.Values)
		if err != nil {
			return nil, "", err
		}
		before, err := cloneScalarMap(m.Before)
		if err != nil {
			return nil, "", err
		}
		var minted any
		var encMinted *outboxScalarValue
		if m.MintedID != nil {
			v, ok := cloneScalarValue(m.MintedID)
			if !ok {
				return nil, "", fail(Admission, "invalid minted ID scalar")
			}
			minted = v
			sv, err := encodeOutboxScalar(v)
			if err != nil {
				return nil, "", err
			}
			encMinted = &sv
		}
		excludeCol := ""
		if m.Op == recordsql.StagedInsert && m.MintedID != nil {
			excludeCol = m.IDColumn
		}
		encVals, err := encodeIntentScalarMap(vals, excludeCol, mintedPlaceholders)
		if err != nil {
			return nil, "", err
		}
		encBefore, err := encodeIntentScalarMap(before, "", mintedPlaceholders)
		if err != nil {
			return nil, "", err
		}
		if m.Op == recordsql.StagedInsert && encMinted != nil {
			mintedPlaceholders[scalarPlaceholderKey(*encMinted)] = fmt.Sprintf("$minted:%d", mintedCount)
			mintedCount++
		}
		settles := m.Settles
		if settles == "" {
			settles = recordrelations.SettleCommit
		}
		rec := typedIntentRecord{
			Relation: m.Relation,
			Op:       StagedOp(m.Op),
			Columns:  slices.Clone(m.Columns),
			Values:   encVals,
			Before:   encBefore,
			Settles:  settles,
			Effect:   m.Effect,
		}
		encoded[i] = rec
		item := StagedMutation{
			Relation: m.Relation,
			Op:       StagedOp(m.Op),
			RowID:    m.RowID,
			MintedID: minted,
			Columns:  slices.Clone(m.Columns),
			Values:   vals,
			Before:   before,
			Settles:  settles,
			Effect:   m.Effect,
		}
		idBytes, err := json.Marshal(struct {
			SessionID          string            `json:"s"`
			SessionIncarnation string            `json:"i"`
			Principal          string            `json:"p"`
			OperationID        string            `json:"o"`
			Ordinal            int               `json:"n"`
			Index              int               `json:"x"`
			Mutation           typedIntentRecord `json:"m"`
		}{receipt.SessionID, receipt.SessionIncarnation, receipt.Principal, receipt.OperationID, receipt.Ordinal, i, rec})
		if err != nil {
			return nil, "", err
		}
		sum := sha256.Sum256(idBytes)
		item.ID = fmt.Sprintf("rec:%s#%d", hex.EncodeToString(sum[:16]), i)
		out[i] = item
	}
	payloadBytes, err := json.Marshal(encoded)
	if err != nil {
		return nil, "", err
	}
	payloadSum := sha256.Sum256(payloadBytes)
	return out, hex.EncodeToString(payloadSum[:]), nil
}

func cloneScalarMap(in map[string]any) (map[string]any, error) {
	if in == nil {
		return nil, nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		cloned, ok := cloneScalarValue(v)
		if !ok {
			return nil, fail(Admission, "invalid staged scalar value")
		}
		out[k] = cloned
	}
	return out, nil
}

func cloneStagedMutations(in []StagedMutation) []StagedMutation {
	if len(in) == 0 {
		return nil
	}
	out := make([]StagedMutation, len(in))
	for i, m := range in {
		vals, _ := cloneScalarMap(m.Values)
		before, _ := cloneScalarMap(m.Before)
		minted, _ := cloneScalarValue(m.MintedID)
		out[i] = StagedMutation{
			ID:       m.ID,
			Relation: m.Relation,
			Op:       m.Op,
			RowID:    m.RowID,
			MintedID: minted,
			Columns:  slices.Clone(m.Columns),
			Values:   vals,
			Before:   before,
			Settles:  m.Settles,
			Effect:   m.Effect,
		}
	}
	return out
}

func cloneReservation(in Reservation) Reservation {
	return Reservation{
		Receipt:      in.Receipt,
		Phase:        in.Phase,
		ClaimOwner:   in.ClaimOwner,
		ClaimFence:   in.ClaimFence,
		Mutations:    cloneStagedMutations(in.Mutations),
		Deferred:     cloneStagedMutations(in.Deferred),
		CommitDone:   in.CommitDone,
		DeferredDone: in.DeferredDone,
	}
}
