package watch

import (
	"context"
	"testing"

	sessionstore "github.com/lycaon/lycaon/internal/session/store"
)

// driveWake drains the next offered job under the test clock.
func driveWake(t *testing.T, s *Store) {
	t.Helper()
	select {
	case id := <-s.wakes.queue:
		s.wakes.runWake(t.Context(), id)
	default:
		t.Fatal("expected ambient wake offer")
	}
}

func admitTestWake(ctx context.Context, s *Store, a *sessionstore.SubmissionAdmission) error {
	if !a.Eligible(ctx) {
		return errWakeWithdrawn
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := a.BeforeCommit(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return a.AfterCommit()
}
