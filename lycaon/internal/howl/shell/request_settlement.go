package shell

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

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
// and crash recovery. Replay is bound to both SessionIncarnation and
// OperationID+Ordinal so a reservation applies at most once.
type CommitReceipt struct {
	SessionID          string `json:"session_id"`
	SessionIncarnation string `json:"session_incarnation"`
	OperationID        string `json:"operation_id"`
	Ordinal            int    `json:"ordinal"`
	Binding            string `json:"binding,omitempty"`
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

// SettlementOutcome is the durable terminal decision recorded for one commit.
type SettlementOutcome struct {
	Receipt    CommitReceipt      `json:"receipt"`
	Status     string             `json:"status"` // applied, unchanged, refused, discarded, partial_recovery
	Reason     string             `json:"reason,omitempty"`
	RowID      string             `json:"row_id,omitempty"`
	Components []ComponentOutcome `json:"components,omitempty"`
}

// Reservation is the durable record held between ReserveAndValidate (step 2)
// and Apply (step 4).
type Reservation struct {
	Receipt   CommitReceipt    `json:"receipt"`
	Mutations []StagedMutation `json:"mutations"`
}

// RequestSettler implements the 4-step durable settlement contract shared by
// all writable record relations (plan, plan_checks, result_acknowledgements,
// shared_findings, and worker-record relations).
type RequestSettler interface {
	// LookupDecision returns the previously recorded terminal outcome for
	// receipt, if any, so retries after a post-commit crash apply nothing twice.
	LookupDecision(ctx context.Context, receipt CommitReceipt) (SettlementOutcome, bool, error)

	// Approve obtains PW03 approval over the commit's normalized mutations when
	// required by mode/effect class. No reservation is held during approval.
	Approve(ctx context.Context, receipt CommitReceipt, mutations []StagedMutation) error

	// ReserveAndValidate atomically acquires the durable reservation and
	// validates the entire staged set against current host state. On failure it
	// releases the reservation and returns a typed *admit.RequestInvalidError.
	ReserveAndValidate(ctx context.Context, receipt CommitReceipt, mutations []StagedMutation) (Reservation, error)

	// Apply executes step 4 in one durable transaction: applies all mutations,
	// writes any outbox entries, records the terminal SettlementOutcome against
	// the receipt, and releases the reservation.
	Apply(ctx context.Context, res Reservation) (SettlementOutcome, error)

	// ReleaseReservation releases a held reservation if settlement aborts before
	// Apply completes (e.g., cancellation or SQLite commit failure).
	ReleaseReservation(ctx context.Context, receipt CommitReceipt) error
}

// RecoveryStore exposes held durable reservations for startup recovery.
type RecoveryStore interface {
	ListReservations(ctx context.Context) ([]Reservation, error)
	RecordRecoveryFailure(ctx context.Context, res Reservation, outcome SettlementOutcome, cause error) error
}

// RecoveryReport summarizes the startup recovery action taken for one held
// reservation.
type RecoveryReport struct {
	Receipt CommitReceipt
	Outcome SettlementOutcome
	Skipped bool  // true when LookupDecision showed the receipt was already decided
	Err     error // non-nil only when Apply failed and RecordRecoveryFailure recorded partial/refused outcome
}

// RecoverReservations replays every held durable reservation on startup.
// Each reservation is checked against LookupDecision (bound to session
// incarnation + receipt) so it applies at most once. An Apply failure records
// the failure, releases the reservation, and continues so startup is never
// blocked.
func RecoverReservations(ctx context.Context, store RecoveryStore, settler RequestSettler) ([]RecoveryReport, error) {
	if store == nil || settler == nil {
		return nil, fail(Admission, "missing recovery store or request settler")
	}
	held, err := store.ListReservations(ctx)
	if err != nil {
		return nil, err
	}
	reports := make([]RecoveryReport, 0, len(held))
	for _, res := range held {
		if prior, ok, err := settler.LookupDecision(ctx, res.Receipt); err != nil {
			return reports, err
		} else if ok {
			_ = settler.ReleaseReservation(ctx, res.Receipt)
			reports = append(reports, RecoveryReport{
				Receipt: res.Receipt,
				Outcome: prior,
				Skipped: true,
			})
			continue
		}
		outcome, applyErr := settler.Apply(ctx, res)
		if applyErr != nil {
			if outcome.Status == "" {
				outcome.Status = "partial_recovery"
			}
			outcome.Receipt = res.Receipt
			_ = store.RecordRecoveryFailure(ctx, res, outcome, applyErr)
			_ = settler.ReleaseReservation(ctx, res.Receipt)
			reports = append(reports, RecoveryReport{
				Receipt: res.Receipt,
				Outcome: outcome,
				Err:     applyErr,
			})
			continue
		}
		outcome.Receipt = res.Receipt
		reports = append(reports, RecoveryReport{
			Receipt: res.Receipt,
			Outcome: outcome,
		})
	}
	return reports, nil
}

// settleStagedRecords runs the 4-step settlement pipeline for all record
// mutations staged in the current SQLite transaction.
func (s *session) settleStagedRecords(ctx context.Context) error {
	raw := s.records.StagedMutations()
	if len(raw) == 0 {
		return nil
	}
	if ref, refused := s.copyState.Refused(); refused {
		s.rollbackUncommitted(ctx)
		return classify(RecordsCopyRefused, ref)
	}
	if s.store.in.RequestSettler == nil {
		return fail(Admission, "host request settler unavailable")
	}
	if s.store.in.OperationID == "" {
		return fail(Admission, "persistent host request requires operation identity")
	}
	receipt := CommitReceipt{
		SessionID:          s.store.in.SessionID,
		SessionIncarnation: s.store.in.SessionIncarnation,
		OperationID:        s.store.in.OperationID,
		Ordinal:            len(s.result.RequestCommits) + 1,
		Binding:            s.store.in.Binding,
	}
	mutations, err := convertStagedMutations(receipt, raw)
	if err != nil {
		return err
	}
	settler := s.store.in.RequestSettler

	// Check durable decision first so retries apply nothing twice.
	if prior, ok, err := settler.LookupDecision(ctx, receipt); err != nil {
		return err
	} else if ok {
		s.result.RequestCommits = append(s.result.RequestCommits, prior)
		return nil
	}

	// Step 1: Approval (no reservation held while awaiting approval).
	if err := settler.Approve(ctx, receipt, cloneStagedMutations(mutations)); err != nil {
		return classify(ReviewDenied, err)
	}

	// Step 2 & 3: Reserve and validate whole commit; refuse whole on failure.
	res, err := settler.ReserveAndValidate(ctx, receipt, cloneStagedMutations(mutations))
	if err != nil {
		var invalid *admit.RequestInvalidError
		if errors.As(err, &invalid) {
			return classify(PlanInvalid, err)
		}
		var hostOwned *admit.HostOwnedError
		if errors.As(err, &hostOwned) {
			return classify(DatabaseHostOwned, err)
		}
		return err
	}

	// Partition commit-settled vs invocation_end-settled mutations.
	var commitMuts, endMuts []StagedMutation
	for _, m := range res.Mutations {
		if m.Settles == recordrelations.SettleInvocationEnd {
			endMuts = append(endMuts, m)
		} else {
			commitMuts = append(commitMuts, m)
		}
	}

	// Step 4: Apply commit-settled mutations immediately.
	if len(commitMuts) > 0 {
		commitRes := Reservation{Receipt: res.Receipt, Mutations: commitMuts}
		outcome, err := settler.Apply(ctx, commitRes)
		if err != nil {
			_ = settler.ReleaseReservation(ctx, receipt)
			return err
		}
		outcome.Receipt = receipt
		s.result.RequestCommits = append(s.result.RequestCommits, outcome)
	}
	if len(endMuts) > 0 {
		s.pendingEndReservations = append(s.pendingEndReservations, Reservation{
			Receipt:   res.Receipt,
			Mutations: endMuts,
		})
	}
	return nil
}

// settleInvocationEnd applies any validated invocation_end reservations when
// the invocation finishes cleanly.
func (s *session) settleInvocationEnd(ctx context.Context) error {
	if len(s.pendingEndReservations) == 0 || s.store.in.RequestSettler == nil {
		return nil
	}
	settler := s.store.in.RequestSettler
	pending := s.pendingEndReservations
	s.pendingEndReservations = nil
	for _, res := range pending {
		outcome, err := settler.Apply(ctx, res)
		if err != nil {
			_ = settler.ReleaseReservation(ctx, res.Receipt)
			return err
		}
		outcome.Receipt = res.Receipt
		s.result.RequestCommits = append(s.result.RequestCommits, outcome)
	}
	return nil
}

func convertStagedMutations(receipt CommitReceipt, raw []recordsql.StagedMutation) ([]StagedMutation, error) {
	out := make([]StagedMutation, len(raw))
	for i, m := range raw {
		vals, err := cloneScalarMap(m.Values)
		if err != nil {
			return nil, err
		}
		before, err := cloneScalarMap(m.Before)
		if err != nil {
			return nil, err
		}
		var minted any
		if m.MintedID != nil {
			v, ok := cloneScalarValue(m.MintedID)
			if !ok {
				return nil, fail(Admission, "invalid minted ID scalar")
			}
			minted = v
		}
		settles := m.Settles
		if settles == "" {
			settles = recordrelations.SettleCommit
		}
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
		item.ID = mutationIdentity(receipt, i, item)
		out[i] = item
	}
	return out, nil
}

func mutationIdentity(receipt CommitReceipt, idx int, m StagedMutation) string {
	b, _ := json.Marshal(struct {
		Receipt  CommitReceipt  `json:"r"`
		Index    int            `json:"i"`
		Relation string         `json:"t"`
		Op       StagedOp       `json:"o"`
		RowID    int64          `json:"w"`
		MintedID any            `json:"m,omitempty"`
		Values   map[string]any `json:"v,omitempty"`
	}{receipt, idx, m.Relation, m.Op, m.RowID, m.MintedID, m.Values})
	sum := sha256.Sum256(b)
	return fmt.Sprintf("rec:%s#%d", hex.EncodeToString(sum[:16]), idx)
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
