package progress

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/timelayout"
	api "github.com/lycaon/lycaon/pkg/api"
)

// Apply validates and commits a row mutation and result acknowledgements in one transaction.
func (s *SQLStore) Apply(ctx context.Context, sessionID string, mutation Mutation, opts ApplyOptions) (MutationResult, error) {
	result := MutationResult{
		ReconciliationStatus: ReconciliationNotRequested,
		AddedItemIDs:         []string{},
		ClosedItemIDs:        []string{},
		RemovedItemIDs:       []string{},
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	key := normalizeKey(sessionID)
	if key == "" {
		return result, fmt.Errorf("session id required")
	}
	if s == nil || s.transcript == nil {
		return result, fmt.Errorf("progress transactions not configured")
	}
	if err := ValidateMutation(mutation); err != nil && !(mutation.IsEmpty() && opts.Observation != nil) {
		return result, err
	}

	var (
		before, after       Snapshot
		edited              rowEditOutcome
		stoppedWithWorkLeft []string
	)
	err := s.exclusively(ctx, key, func(tx *sql.Tx) ([]api.Message, error) {
		var txErr error
		before, txErr = querySnapshot(ctx, tx, key)
		after = before
		if txErr != nil {
			return nil, txErr
		}
		if before.Reconciliation, txErr = reconciliationTx(ctx, tx, opts.Reconciler, key); txErr != nil {
			return nil, txErr
		}
		if len(mutation.AcknowledgeResults) > 0 {
			if opts.Reconciler == nil {
				return nil, &MutationRejection{
					Code: policycode.ProgressResultHandleUnknown,
					Data: map[string]any{"unknown_handles": slices.Clone(mutation.AcknowledgeResults)},
				}
			}
			principal := strings.TrimSpace(opts.PrincipalID)
			if principal == "" {
				principal = key
			}
			ack, ackErr := opts.Reconciler.AcknowledgeTx(ctx, tx, key, principal, mutation.AcknowledgeResults)
			if ackErr != nil {
				return nil, ackErr
			}
			if len(ack.UnknownHandles) > 0 {
				return nil, &MutationRejection{
					Code: policycode.ProgressResultHandleUnknown,
					Data: map[string]any{"unknown_handles": ack.UnknownHandles, "unaccounted_results": before.unaccounted()},
				}
			}
			stoppedWithWorkLeft = ack.StoppedWithWorkLeft
		}
		edited, txErr = applyRowMutation(before, mutation, opts.Basis)
		if txErr != nil {
			return nil, txErr
		}
		if txErr := applyVerificationEdits(key, mutation, opts, &edited); txErr != nil {
			return nil, txErr
		}
		if mutation.HasRowEdits() {
			if txErr := checkPlan(opts.ReportTurn, before.Rows, edited.plan.rows); txErr != nil {
				return nil, txErr
			}
		}
		if opts.Observation != nil {
			if result.ObservedCheck, txErr = observeCheckTx(ctx, tx, key, opts, &edited.plan); txErr != nil {
				return nil, txErr
			}
		}
		after, txErr = writePlan(ctx, tx, key, before, edited.plan, opts.RunID)
		if txErr != nil {
			return nil, txErr
		}
		if after.Reconciliation, txErr = reconciliationTx(ctx, tx, opts.Reconciler, key); txErr != nil {
			return nil, txErr
		}
		return transitionMessages(before, after), nil
	})
	if err != nil {
		var rejection *MutationRejection
		if errors.As(err, &rejection) {
			result.Snapshot = before
			if rejection.Data == nil {
				rejection.Data = map[string]any{}
			}
			if hintregistry.InFamily(rejection.Code.String(), hintregistry.FamilyProgressSnapshot) {
				rejection.Data["snapshot"] = before
			}
		}
		return result, err
	}

	if len(mutation.AcknowledgeResults) > 0 {
		result.ReconciliationStatus = ReconciliationAcknowledged
		result.AcknowledgedResults = slices.Clone(mutation.AcknowledgeResults)
		result.StoppedWithWorkLeft = stoppedWithWorkLeft
	}
	if before.DocumentVersion() != after.DocumentVersion() {
		NotifyWriteObservers(ctx, WriteEvent{SessionID: key, Before: before, After: after})
	}
	result.Snapshot = after
	result.Updated = !equalRows(before.Rows, after.Rows)
	transitions := ClassifyTransitions(before, after)
	result.CompletedItemIDs = transitions.CompletedItemIDs
	result.StateChanged = transitions.Changed
	if len(transitions.ClosedItemIDs) > 0 {
		result.ClosedItemIDs = transitions.ClosedItemIDs
	}
	result.ChangedRows = changedRows(before.Rows, after.Rows)
	result.AddedItemIDs = edited.addedIDs
	result.RemovedItemIDs = edited.removedIDs
	return result, nil
}

func reconciliationTx(ctx context.Context, tx *sql.Tx, reconciler TxReconciler, sessionID string) (*Reconciliation, error) {
	if reconciler == nil {
		return nil, nil
	}
	return reconciler.ReconciliationTx(ctx, tx, sessionID)
}

// BindRun binds unbound progress to runID and resets items on run changes or terminal bootstrap.
func (s *SQLStore) BindRun(ctx context.Context, sessionID, runID string, resetOnTerminal bool) (bool, error) {
	key := normalizeKey(sessionID)
	targetRun := strings.TrimSpace(runID)
	if s == nil || key == "" || targetRun == "" {
		return false, nil
	}
	if s.transcript == nil {
		return false, fmt.Errorf("progress transactions not configured")
	}
	var (
		before, after Snapshot
		refreshed     bool
	)
	err := s.exclusively(ctx, key, func(tx *sql.Tx) ([]api.Message, error) {
		var txErr error
		before, txErr = querySnapshot(ctx, tx, key)
		after = before
		if txErr != nil {
			return nil, txErr
		}
		refreshed = before.RunID != "" && (before.RunID != targetRun || (resetOnTerminal && before.AllTerminal()))
		next := before.plan()
		if refreshed {
			next.rows = nil
		}
		after, txErr = writePlan(ctx, tx, key, before, next, targetRun)
		if txErr != nil {
			return nil, txErr
		}
		// Clearing a finished plan starts a fresh checklist without retracting prior work.
		if refreshed && before.AllTerminal() {
			return nil, nil
		}
		return transitionMessages(before, after), nil
	})
	if err != nil {
		return false, err
	}
	if before.DocumentVersion() != after.DocumentVersion() {
		NotifyWriteObservers(ctx, WriteEvent{SessionID: key, Before: before, After: after})
	}
	return refreshed, nil
}

// SeedIfMissing populates initial rows for runID when no rows exist yet.
func (s *SQLStore) SeedIfMissing(ctx context.Context, sessionID, runID string, specs []RowSpec) (Snapshot, error) {
	key := normalizeKey(sessionID)
	targetRun := strings.TrimSpace(runID)
	if key == "" {
		return Snapshot{}, fmt.Errorf("session id required")
	}
	if s == nil || s.transcript == nil {
		return Snapshot{}, fmt.Errorf("progress transactions not configured")
	}
	var before, after Snapshot
	err := s.exclusively(ctx, key, func(tx *sql.Tx) ([]api.Message, error) {
		var txErr error
		before, txErr = querySnapshot(ctx, tx, key)
		after = before
		if txErr != nil {
			return nil, txErr
		}
		if before.RunID != "" && targetRun != "" && before.RunID != targetRun {
			return nil, nil
		}
		next := before.plan()
		if before.Missing() && len(specs) > 0 {
			next.rows = make([]Row, 0, len(specs))
			for _, spec := range specs {
				label := strings.TrimSpace(spec.Label)
				if label == "" {
					continue
				}
				state := strings.TrimSpace(spec.State)
				if !isValidState(state) {
					state = ProgressStatePending
				}
				next.rows = append(next.rows, Row{ID: next.takeItemID(), State: state, Label: label})
			}
		}
		after, txErr = writePlan(ctx, tx, key, before, next, targetRun)
		if txErr != nil {
			return nil, txErr
		}
		return transitionMessages(before, after), nil
	})
	if err != nil {
		return before, err
	}
	if before.DocumentVersion() != after.DocumentVersion() {
		NotifyWriteObservers(ctx, WriteEvent{SessionID: key, Before: before, After: after})
	}
	return after, nil
}

// Clear removes visible items while preserving next_item_seq and notifies observers.
func (s *SQLStore) Clear(ctx context.Context, sessionID string) error {
	key := normalizeKey(sessionID)
	if s == nil || s.database == nil || key == "" {
		return nil
	}
	release, err := s.Hold(ctx, key)
	if err != nil {
		return err
	}
	var before, after Snapshot
	err = db.InTx(ctx, s.database, nil, nil, func(q *db.Queries, tx *sql.Tx) error {
		var txErr error
		before, txErr = querySnapshot(ctx, tx, key)
		after = before
		if txErr != nil {
			return txErr
		}
		if len(before.Rows) == 0 {
			return nil
		}
		if err := q.DeleteSessionProgressItems(ctx, key); err != nil {
			return err
		}
		if err := q.BumpSessionProgressOnClear(ctx, db.BumpSessionProgressOnClearParams{
			UpdatedAt: timelayout.Format(nextSnapshotTime(before.version)),
			SessionID: key,
		}); err != nil {
			return err
		}
		after, txErr = querySnapshot(ctx, tx, key)
		return txErr
	})
	release()
	if err != nil {
		return err
	}
	if after.DocumentVersion() > 0 {
		NotifyWriteObservers(ctx, WriteEvent{SessionID: key, Before: before, After: after})
	}
	return nil
}

// exclusively runs mutate in one transaction with the messages it returns, while
// no other writer changes the session's plan.
func (s *SQLStore) exclusively(ctx context.Context, key string, mutate func(*sql.Tx) ([]api.Message, error)) error {
	release, err := s.Hold(ctx, key)
	if err != nil {
		return err
	}
	defer release()
	return s.transcript.AppendMessagesWith(ctx, key, mutate)
}
