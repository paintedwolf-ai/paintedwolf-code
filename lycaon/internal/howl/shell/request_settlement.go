package shell

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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

// Reservation is the durable record held across the commit and deferred
// invocation-end settlement lifecycle.
type Reservation struct {
	Receipt      CommitReceipt    `json:"receipt"`
	Phase        ReservationPhase `json:"phase"`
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

// RecoveryStore exposes held durable reservations for startup recovery.
type RecoveryStore interface {
	ListReservations(ctx context.Context) ([]Reservation, error)
	// RecordRecoveryFailureAndRelease atomically records the terminal refusal or
	// partial outcome AND releases the reservation in one durable transaction.
	// If this returns an error, the reservation MUST remain intact for retry.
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

// RecoverReservations replays every held durable reservation on startup.
//   - Uncommitted ReservationPrepared rows are released without applying.
//   - Committed reservations replay only unapplied commit and/or deferred parts.
//   - Transient persistence/release errors never destroy recoverable evidence.
//   - Unrelated reservations continue recovering; all failures are surfaced.
func RecoverReservations(ctx context.Context, store RecoveryStore, settler RequestSettler) ([]RecoveryReport, error) {
	if store == nil || settler == nil {
		return nil, fail(Admission, "missing recovery store or request settler")
	}
	held, err := store.ListReservations(ctx)
	if err != nil {
		return nil, err
	}
	reports := make([]RecoveryReport, 0, len(held))
	var errs []error
	for _, res := range held {
		if res.Phase == ReservationPrepared {
			relErr := settler.ReleaseReservation(ctx, res.Receipt)
			rep := RecoveryReport{Receipt: res.Receipt, Discarded: relErr == nil, Err: relErr}
			reports = append(reports, rep)
			if relErr != nil {
				errs = append(errs, relErr)
			}
			continue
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

type preparedRecordCommit struct {
	receipt   CommitReceipt
	res       Reservation
	replayed  bool
	prior     SettlementOutcome
	committed bool
}

// prepareStagedRecords executes Phase A before SQLite COMMIT: builds typed
// commit identity, checks durable decision idempotency, obtains PW03 approval
// without holding a reservation, and acquires a prepared reservation.
func (s *session) prepareStagedRecords(ctx context.Context) (*preparedRecordCommit, error) {
	if s.records == nil || !s.records.HasStagedMutations() {
		return nil, nil
	}
	raw := s.records.StagedMutations()
	if len(raw) == 0 {
		return nil, nil
	}
	if ref, refused := s.copyState.Refused(); refused {
		s.rollbackUncommitted(ctx)
		return nil, classify(RecordsCopyRefused, ref)
	}
	if s.store.in.RequestSettler == nil {
		return nil, fail(Admission, "host request settler unavailable")
	}
	if s.store.in.OperationID == "" {
		return nil, fail(Admission, "persistent host request requires operation identity")
	}
	receipt := CommitReceipt{
		SessionID:          s.store.in.SessionID,
		SessionIncarnation: s.store.in.SessionIncarnation,
		Principal:          s.store.in.Principal,
		OperationID:        s.store.in.OperationID,
		Ordinal:            s.reqState.nextOrdinal(),
		Binding:            s.store.in.Binding,
	}
	mutations, digest, err := convertStagedMutations(receipt, raw)
	if err != nil {
		return nil, err
	}
	receipt.PayloadDigest = digest
	settler := s.store.in.RequestSettler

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
		return nil, classify(ReviewDenied, err)
	}

	// Step 2 & 3: Reserve (Phase = ReservationPrepared) and validate whole commit.
	res, err := settler.ReserveAndValidate(ctx, receipt, cloneStagedMutations(mutations))
	if err != nil {
		var invalid *admit.RequestInvalidError
		if errors.As(err, &invalid) {
			return nil, classify(PlanInvalid, err)
		}
		var hostOwned *admit.HostOwnedError
		if errors.As(err, &hostOwned) {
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

// abortPreparedRecords releases an uncommitted prepared reservation if SQLite
// commit or a preceding check fails.
func (s *session) abortPreparedRecords(ctx context.Context, prep *preparedRecordCommit) {
	if prep == nil || prep.replayed || prep.committed || s.store.in.RequestSettler == nil {
		return
	}
	_ = s.store.in.RequestSettler.ReleaseReservation(context.WithoutCancel(ctx), prep.receipt)
}

// commitPreparedRecords anchors durable acceptance to the actual SQLite commit:
// transitions the reservation to ReservationCommitted, applies commit-settled
// mutations immediately, and records any deferred invocation_end mutations on
// RequestInvocationState for actual invocation end.
func (s *session) commitPreparedRecords(ctx context.Context, prep *preparedRecordCommit) error {
	if prep == nil {
		return nil
	}
	if prep.replayed {
		s.result.RequestCommits = append(s.result.RequestCommits, prep.prior)
		return nil
	}
	settler := s.store.in.RequestSettler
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

	if len(committed.Mutations) > 0 && !committed.CommitDone {
		outcome, err := settler.ApplyCommit(context.WithoutCancel(ctx), committed)
		if err != nil {
			return err
		}
		outcome.Receipt = prep.receipt
		s.result.RequestCommits = append(s.result.RequestCommits, outcome)
	}
	if len(committed.Deferred) > 0 && !committed.DeferredDone {
		s.reqState.recordDeferred(committed)
	}
	return nil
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

type typedMutationRecord struct {
	Relation string                           `json:"relation"`
	Op       StagedOp                         `json:"op"`
	RowID    int64                            `json:"row_id"`
	MintedID *outboxScalarValue               `json:"minted_id,omitempty"`
	Columns  []string                         `json:"columns,omitempty"`
	Values   map[string]outboxScalarValue     `json:"values,omitempty"`
	Before   map[string]outboxScalarValue     `json:"before,omitempty"`
	Settles  recordrelations.SettlementTiming `json:"settles"`
	Effect   recordrelations.EffectClass      `json:"effect,omitempty"`
}

func encodeScalarMap(in map[string]any) (map[string]outboxScalarValue, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make(map[string]outboxScalarValue, len(in))
	for k, v := range in {
		sv, err := encodeOutboxScalar(v)
		if err != nil {
			return nil, err
		}
		out[k] = sv
	}
	return out, nil
}

func convertStagedMutations(receipt CommitReceipt, raw []recordsql.StagedMutation) ([]StagedMutation, string, error) {
	out := make([]StagedMutation, len(raw))
	encoded := make([]typedMutationRecord, len(raw))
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
		encVals, err := encodeScalarMap(vals)
		if err != nil {
			return nil, "", err
		}
		encBefore, err := encodeScalarMap(before)
		if err != nil {
			return nil, "", err
		}
		settles := m.Settles
		if settles == "" {
			settles = recordrelations.SettleCommit
		}
		rec := typedMutationRecord{
			Relation: m.Relation,
			Op:       StagedOp(m.Op),
			RowID:    m.RowID,
			MintedID: encMinted,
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
			SessionID          string              `json:"s"`
			SessionIncarnation string              `json:"i"`
			Principal          string              `json:"p"`
			OperationID        string              `json:"o"`
			Ordinal            int                 `json:"n"`
			Index              int                 `json:"x"`
			Mutation           typedMutationRecord `json:"m"`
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
		Mutations:    cloneStagedMutations(in.Mutations),
		Deferred:     cloneStagedMutations(in.Deferred),
		CommitDone:   in.CommitDone,
		DeferredDone: in.DeferredDone,
	}
}

// checkRequestWriteCopyPreStep enforces the saved-copy rule BEFORE stepping a
// statement that writes to any protected column of a writable record relation.
func (s *session) checkRequestWriteCopyPreStep(p *admit.Plan, nonPersistable []string) error {
	if !s.copyState.HasNonPersistable() && len(nonPersistable) == 0 {
		return nil
	}
	if ref, ok := s.copyState.Refused(); ok {
		return classify(RecordsCopyRefused, ref)
	}
	for o, cols := range p.RequestWriteCols {
		for col := range cols {
			spec := LookupWritableColumn(o.Name, col)
			if spec.Domain == CopyDomainProtected {
				if err := s.copyState.CheckWrite(o.Name, nonPersistable); err != nil {
					return classify(RecordsCopyRefused, err)
				}
			}
		}
	}
	return nil
}
