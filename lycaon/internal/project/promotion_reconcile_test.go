package project

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A store that fails says nothing about the project's files, so recovery must
// stop instead of holding one project back.
func TestStoreFailureIsNeverRecordedAsAStoppedStep(t *testing.T) {
	forEachPromotionWrite(t, func(t *testing.T, write string, done bool) {
		if done {
			return
		}
		for _, failure := range []error{sql.ErrConnDone, errors.Join(ErrPromotionPhase, sql.ErrConnDone)} {
			f, reg := newPromotionCrashFixture(t)
			_, err := NewPromotionEngine(&promotionWrites{Registry: reg, around: at(write, false, func() error { return failure })}, nil).Run(t.Context(), f.projectID)
			if !errors.Is(err, sql.ErrConnDone) {
				t.Fatalf("run error = %v want the store failure", err)
			}
			if stepErr, recoverable := ClassifyPromotionRecoveryError(err); stepErr != nil || recoverable {
				t.Fatalf("store failure %v classified as step=%v recoverable=%t", err, stepErr, recoverable)
			}
			if stored, err := f.reopen(t).GetPromotion(t.Context(), f.projectID); err != nil || stored.RecoveryCode != PromotionRecoveryNone {
				t.Fatalf("stored promotion = %#v err=%v want no stopped step", stored, err)
			}
			f.restart(t)
		}
	})
}

func TestStoppedStepThatCannotBeRecorded(t *testing.T) {
	f, reg := newPromotionCrashFixture(t)
	_, err := f.store.ExecContext(t.Context(), `UPDATE project_promotions SET stage_path = '/elsewhere' WHERE project_id = ?`, f.projectID)
	testutil.FailErr(t, "damage stage path", err)
	for _, tc := range []struct {
		name        string
		record      error
		recoverable bool
	}{
		{name: "recorded", recoverable: true},
		{name: "another run moved the promotion on", record: fmt.Errorf("stale: %w", ErrPromotionPhase), recoverable: true},
		{name: "store failed", record: sql.ErrConnDone},
		{name: "store failed beside a phase conflict", record: errors.Join(ErrPromotionPhase, sql.ErrConnDone)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewPromotionEngine(&promotionWrites{Registry: reg, around: at(writeStopped, false, func() error { return tc.record })}, nil).Run(t.Context(), f.projectID)
			if !errors.Is(err, ErrPromotionInvalidPath) {
				t.Fatalf("run error = %v want the invalid path", err)
			}
			if stepErr, recoverable := ClassifyPromotionRecoveryError(err); recoverable != tc.recoverable || (stepErr != nil) != tc.recoverable {
				t.Fatalf("%v classified as step=%v recoverable=%t want %t", err, stepErr, recoverable, tc.recoverable)
			}
		})
	}
}

func TestRecoveryErrorIsConfinedOnlyWhenEveryCauseIs(t *testing.T) {
	step := error(&PromotionStepError{Phase: PromotionCommitted, Code: PromotionRecoveryCleanupFailed, Err: ErrPromotionCleanupFailed})
	confined := []error{step, ErrProjectBusy, ErrMutationInProgress, ErrPromotionConflict, ErrNotFound, ErrPromotionNotFound, &UnreadableProjectError{Err: errors.New("no date")}}
	structural := []error{sql.ErrConnDone, wrapPromotionStoreError("commit", sql.ErrConnDone), &PromotionStepError{Err: wrapPromotionStoreError("commit", sql.ErrConnDone)}}
	check := func(err error, want, wantStep bool) {
		t.Helper()
		for _, shaped := range []error{err, fmt.Errorf("resume: %w", err)} {
			if stepErr, recoverable := ClassifyPromotionRecoveryError(shaped); recoverable != want || (stepErr != nil) != wantStep {
				t.Errorf("%v classified as step=%v recoverable=%t want step=%t recoverable=%t", shaped, stepErr, recoverable, wantStep, want)
			}
		}
	}
	for _, a := range confined {
		check(a, true, errors.Is(a, step))
		for _, b := range confined {
			check(errors.Join(a, b), true, errors.Is(a, step) || errors.Is(b, step))
		}
		for _, b := range structural {
			check(errors.Join(a, b), false, false)
			check(errors.Join(b, a), false, false)
		}
	}
}
