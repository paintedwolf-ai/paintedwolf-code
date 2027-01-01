package progress

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
	api "github.com/lycaon/lycaon/pkg/api"
)

// Observe records an observation in the check it names and returns that check.
func (s *SQLStore) Observe(ctx context.Context, sessionID string, observed Observed) (Check, error) {
	key := normalizeKey(sessionID)
	if key == "" {
		return Check{}, fmt.Errorf("session id required")
	}
	if s == nil || s.transcript == nil {
		return Check{}, fmt.Errorf("progress transactions not configured")
	}
	var (
		before, after Snapshot
		check         Check
	)
	err := s.exclusively(ctx, key, func(tx *sql.Tx) ([]api.Message, error) {
		var txErr error
		if before, txErr = querySnapshot(ctx, tx, key); txErr != nil {
			return nil, txErr
		}
		next := before.plan()
		if check, txErr = observeCheckTx(ctx, tx, key, observed, &next); txErr != nil {
			return nil, txErr
		}
		if after, txErr = writePlan(ctx, tx, key, before, next, ""); txErr != nil {
			return nil, txErr
		}
		return transitionMessages(before, after), nil
	})
	if err != nil {
		return Check{}, err
	}
	if before.DocumentVersion() != after.DocumentVersion() {
		NotifyWriteObservers(ctx, WriteEvent{SessionID: key, Before: before, After: after})
	}
	return check, nil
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
	if key == "" {
		return Snapshot{}, fmt.Errorf("session id required")
	}
	if s == nil || s.transcript == nil {
		return Snapshot{}, fmt.Errorf("progress transactions not configured")
	}
	var before, after Snapshot
	err := s.exclusively(ctx, key, func(tx *sql.Tx) ([]api.Message, error) {
		var txErr error
		before, after, txErr = seedTx(ctx, tx, key, runID, specs)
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

// SeedIfMissingTx is SeedIfMissing in the caller's transaction. It reads and
// writes the plan in that transaction alone, so it needs no Hold. The caller calls
// Announce once the transaction has committed.
func (s *SQLStore) SeedIfMissingTx(ctx context.Context, tx *sql.Tx, sessionID, runID string, specs []RowSpec) error {
	key := normalizeKey(sessionID)
	before, after, err := seedTx(ctx, tx, key, runID, specs)
	if err != nil {
		return err
	}
	messages := transitionMessages(before, after)
	if len(messages) == 0 {
		return nil
	}
	return s.transcript.AppendMessagesTx(ctx, tx, key, messages...)
}

func seedTx(ctx context.Context, tx *sql.Tx, key, runID string, specs []RowSpec) (before, after Snapshot, err error) {
	targetRun := strings.TrimSpace(runID)
	before, err = querySnapshot(ctx, tx, key)
	if err != nil || before.RunID != "" && targetRun != "" && before.RunID != targetRun {
		return before, before, err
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
	after, err = writePlan(ctx, tx, key, before, next, targetRun)
	return before, after, err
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
