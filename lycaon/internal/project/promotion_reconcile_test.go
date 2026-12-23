package project

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPromotionRemovalConflictSurvivesReconcileSweepAndRetriesSafely(t *testing.T) {
	f, reg := newPromotionCrashFixture(t, nil)
	engine := NewPromotionEngine(reg, nil)
	advanceToCommitted(t, reg, engine, f.projectID)

	dataDir := filepath.Dir(filepath.Dir(f.source))
	collision := promotedDraftRemovalPath(f.source)
	testutil.FailErr(t, "seed collision", os.WriteFile(collision, []byte("foreign content"), 0o600))
	orphanDraft := filepath.Join(enginepaths.DraftsRootUnder(dataDir), "orphan-sibling")
	testutil.FailErr(t, "seed orphan draft", os.MkdirAll(orphanDraft, 0o700))
	testutil.FailErr(t, "seed orphan file", os.WriteFile(filepath.Join(orphanDraft, "old.txt"), []byte("old"), 0o600))

	_, err := engine.Run(t.Context(), f.projectID)
	var stepErr *PromotionStepError
	if !errors.As(err, &stepErr) || stepErr.Code != PromotionRecoveryRemovalConflict {
		t.Fatalf("initial run error = %v want removal_conflict", err)
	}

	removed, err := ReconcileHostStorage(dataDir, map[string]struct{}{f.projectID: {}})
	testutil.FailErr(t, "reconcile host storage", err)
	if removed != 1 {
		t.Fatalf("removed = %d want 1 (orphan sibling only)", removed)
	}
	if _, statErr := os.Lstat(orphanDraft); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("orphan draft survived sweep: %v", statErr)
	}
	if data, readErr := os.ReadFile(collision); readErr != nil || string(data) != "foreign content" {
		t.Fatalf("collision after sweep = %q err=%v", data, readErr)
	}

	_, err = engine.Run(t.Context(), f.projectID)
	if !errors.As(err, &stepErr) || stepErr.Code != PromotionRecoveryRemovalConflict {
		t.Fatalf("retry while collision present error = %v want removal_conflict", err)
	}
	if data, readErr := os.ReadFile(collision); readErr != nil || string(data) != "foreign content" {
		t.Fatalf("collision after retry = %q err=%v", data, readErr)
	}

	testutil.FailErr(t, "user removes collision", os.Remove(collision))
	done, err := engine.Run(t.Context(), f.projectID)
	testutil.FailErr(t, "retry after collision removed", err)
	if done.Promotion != nil || done.PromotionResidual != nil {
		t.Fatalf("finished project = %#v want clean promotion state", done)
	}
	if _, statErr := os.Lstat(f.source); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("draft source still present: %v", statErr)
	}
}

func TestClearPromotionResidualOnlyOnVerifiedResolution(t *testing.T) {
	f, reg := newPromotionCrashFixture(t, nil)
	outbox := eventoutbox.New(f.store, events.NewMemoryHub())
	reg.SetEventOutbox(outbox)
	engine := NewPromotionEngine(reg, nil)
	advanceToCommitted(t, reg, engine, f.projectID)

	engine.beforeRemoveEntry = func(string) error { return errPromotionCrash }
	_, err := engine.Run(t.Context(), f.projectID)
	if !errors.Is(err, errPromotionCrash) {
		t.Fatalf("cleanup crash error = %v want injected crash", err)
	}
	testutil.FailErr(t, "recreate unowned draft", os.MkdirAll(f.source, 0o700))
	testutil.FailErr(t, "seed unowned file", os.WriteFile(filepath.Join(f.source, "new.txt"), []byte("unowned"), 0o600))

	engine.beforeRemoveEntry = nil
	done, err := engine.Run(t.Context(), f.projectID)
	testutil.FailErr(t, "finish committed promotion with residual", err)
	if done.PromotionResidual == nil || done.PromotionResidual.Code != PromotionResidualUnownedDraft {
		t.Fatalf("residual after finish = %#v want unowned_draft_content", done.PromotionResidual)
	}

	// While residual path exists, sweep preserves it and ClearPromotionResidual does not clear.
	dataDir := filepath.Dir(filepath.Dir(f.source))
	_, err = ReconcileHostStorage(dataDir, map[string]struct{}{f.projectID: {}})
	testutil.FailErr(t, "sweep with residual present", err)
	got, changed, err := reg.ClearPromotionResidual(t.Context(), f.projectID)
	testutil.FailErr(t, "clear while residual exists", err)
	if changed || got.PromotionResidual == nil {
		t.Fatalf("cleared residual while path still exists: changed=%v residual=%#v", changed, got.PromotionResidual)
	}

	// If parent dir is unreadable, verification fails and residual stays persisted.
	if os.Geteuid() != 0 {
		draftsDir := filepath.Dir(f.source)
		testutil.FailErr(t, "chmod drafts dir unreadable", os.Chmod(draftsDir, 0o000))
		t.Cleanup(func() { _ = os.Chmod(draftsDir, 0o700) })
		_, changed, err = reg.ClearPromotionResidual(t.Context(), f.projectID)
		if !errors.Is(err, ErrPromotionResidualUnverified) || changed {
			t.Fatalf("clear under stat error = changed:%v err:%v want ErrPromotionResidualUnverified", changed, err)
		}
		testutil.FailErr(t, "restore drafts dir perms", os.Chmod(draftsDir, 0o700))
		stillSet, getErr := reg.Get(t.Context(), f.projectID)
		testutil.FailErr(t, "get project after unverified check", getErr)
		if stillSet.PromotionResidual == nil {
			t.Fatal("residual cleared despite failed path verification")
		}
	}

	// Once user removes the residual path, ClearPromotionResidual clears it and announces via outbox.
	testutil.FailErr(t, "remove unowned draft", os.RemoveAll(f.source))
	cleared, changed, err := reg.ClearPromotionResidual(t.Context(), f.projectID)
	testutil.FailErr(t, "clear verified-gone residual", err)
	if !changed || cleared.PromotionResidual != nil {
		t.Fatalf("after verified removal: changed=%v residual=%#v", changed, cleared.PromotionResidual)
	}
	reloaded, err := reg.Get(t.Context(), f.projectID)
	testutil.FailErr(t, "reload project", err)
	if reloaded.PromotionResidual != nil {
		t.Fatalf("persisted residual survived clear: %#v", reloaded.PromotionResidual)
	}
	_, changed, err = reg.ClearPromotionResidual(t.Context(), f.projectID)
	testutil.FailErr(t, "idempotent second clear", err)
	if changed {
		t.Fatal("second clear reported changed=true")
	}
}

type failAdvanceRegistry struct {
	Registry
	advanceErr error
}

func (r *failAdvanceRegistry) AdvancePromotion(context.Context, string, PromotionPhase, PromotionPhase, string, string, PromotionRecoveryCode, string) (*Promotion, error) {
	return nil, r.advanceErr
}

func TestPromotionEngineIsolatesInvalidPathsAndPropagatesStoreFailure(t *testing.T) {
	f, reg := newPromotionCrashFixture(t, nil)
	_, err := f.store.ExecContext(t.Context(), `UPDATE project_promotions SET stage_path = ? WHERE project_id = ?`, "/tmp/wrong-stage", f.projectID)
	testutil.FailErr(t, "corrupt stage path", err)

	engine := NewPromotionEngine(reg, nil)
	_, err = engine.Run(t.Context(), f.projectID)
	var stepErr *PromotionStepError
	if !errors.As(err, &stepErr) || stepErr.Code != PromotionRecoveryStepFailed || !errors.Is(err, ErrPromotionInvalidPath) {
		t.Fatalf("invalid path run error = %v want PromotionStepError(step_failed, ErrPromotionInvalidPath)", err)
	}
	held, err := reg.Get(t.Context(), f.projectID)
	testutil.FailErr(t, "get project after invalid path", err)
	if held.Promotion == nil || held.Promotion.RecoveryCode != PromotionRecoveryStepFailed || held.Promotion.LastError == "" {
		t.Fatalf("recorded invalid-path promotion = %#v", held.Promotion)
	}

	brokenEngine := NewPromotionEngine(&failAdvanceRegistry{Registry: reg, advanceErr: sql.ErrConnDone}, nil)
	_, err = brokenEngine.Run(t.Context(), f.projectID)
	if !errors.Is(err, sql.ErrConnDone) {
		t.Fatalf("structural store error = %v want sql.ErrConnDone", err)
	}
	if errors.As(err, &stepErr) {
		t.Fatalf("structural store failure was wrapped as PromotionStepError: %v", err)
	}

	mixedBookkeepingEngine := NewPromotionEngine(&failAdvanceRegistry{
		Registry:   reg,
		advanceErr: errors.Join(ErrPromotionPhase, sql.ErrConnDone),
	}, nil)
	_, err = mixedBookkeepingEngine.Run(t.Context(), f.projectID)
	if !errors.Is(err, sql.ErrConnDone) {
		t.Fatalf("mixed bookkeeping store error = %v want sql.ErrConnDone", err)
	}
	if errors.As(err, &stepErr) {
		t.Fatalf("mixed bookkeeping structural failure was wrapped as PromotionStepError: %v", err)
	}

	pureSentinelBookkeepingEngine := NewPromotionEngine(&failAdvanceRegistry{
		Registry:   reg,
		advanceErr: fmt.Errorf("stale phase: %w", ErrPromotionPhase),
	}, nil)
	_, err = pureSentinelBookkeepingEngine.Run(t.Context(), f.projectID)
	if !errors.As(err, &stepErr) || !errors.Is(err, ErrPromotionInvalidPath) {
		t.Fatalf("wholly recoverable bookkeeping sentinel error = %v want PromotionStepError(ErrPromotionInvalidPath)", err)
	}
}

type failCommitOrDeleteRegistry struct {
	Registry
	commitErr error
	deleteErr error
}

func (r *failCommitOrDeleteRegistry) CommitPromotion(ctx context.Context, projectID string) (*Project, error) {
	if r.commitErr != nil {
		return nil, r.commitErr
	}
	return r.Registry.CommitPromotion(ctx, projectID)
}

func (r *failCommitOrDeleteRegistry) DeletePromotion(ctx context.Context, projectID string, residual *PromotionResidual) error {
	if r.deleteErr != nil {
		return r.deleteErr
	}
	return r.Registry.DeletePromotion(ctx, projectID, residual)
}

func TestPromotionEnginePropagatesCommitAndDeleteStoreFailuresWhenBookkeepingSucceeds(t *testing.T) {
	for _, tc := range []struct {
		name      string
		commitErr error
		deleteErr error
		wantPhase PromotionPhase
	}{
		{name: "CommitPromotion", commitErr: sql.ErrConnDone, wantPhase: PromotionInstalled},
		{name: "DeletePromotion", deleteErr: sql.ErrConnDone, wantPhase: PromotionCommitted},
		{name: "CommitPromotionMixedSentinel", commitErr: errors.Join(ErrPromotionPhase, sql.ErrConnDone), wantPhase: PromotionInstalled},
		{name: "DeletePromotionMixedSentinel", deleteErr: errors.Join(ErrPromotionNotFound, sql.ErrConnDone), wantPhase: PromotionCommitted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t, nil)
			wrapped := &failCommitOrDeleteRegistry{
				Registry:  reg,
				commitErr: tc.commitErr,
				deleteErr: tc.deleteErr,
			}
			engine := NewPromotionEngine(wrapped, nil)
			_, err := engine.Run(t.Context(), f.projectID)
			if !errors.Is(err, sql.ErrConnDone) {
				t.Fatalf("%s failure = %v, want sql.ErrConnDone", tc.name, err)
			}
			var stepErr *PromotionStepError
			if errors.As(err, &stepErr) {
				t.Fatalf("%s structural store failure was wrapped as PromotionStepError: %v", tc.name, err)
			}
			held, getErr := reg.Get(t.Context(), f.projectID)
			testutil.FailErr(t, "get project after registry failure", getErr)
			if held.Promotion == nil || held.Promotion.Phase != tc.wantPhase || held.Promotion.LastError == "" {
				t.Fatalf("promotion after %s failure = %#v, want phase=%q with recorded LastError", tc.name, held.Promotion, tc.wantPhase)
			}
		})
	}
}

func TestClassifyPromotionRecoveryErrorRejectsMixedStepAndStructuralCauses(t *testing.T) {
	stepErr := &PromotionStepError{
		Phase: PromotionCommitted,
		Code:  PromotionRecoveryCleanupFailed,
		Err:   ErrPromotionCleanupFailed,
	}
	for _, tc := range []struct {
		name            string
		err             error
		wantRecoverable bool
		wantStep        bool
	}{
		{name: "pure_step_error", err: stepErr, wantRecoverable: true, wantStep: true},
		{name: "wrapped_step_error", err: fmt.Errorf("resume: %w", stepErr), wantRecoverable: true, wantStep: true},
		{name: "pure_deferral", err: ErrProjectBusy, wantRecoverable: true, wantStep: false},
		{name: "step_joined_with_deferral", err: errors.Join(stepErr, ErrProjectBusy), wantRecoverable: true, wantStep: true},
		{name: "step_joined_with_structural", err: errors.Join(stepErr, sql.ErrConnDone), wantRecoverable: false, wantStep: false},
		{name: "wrapped_step_joined_with_structural", err: fmt.Errorf("resume: %w", errors.Join(stepErr, sql.ErrConnDone)), wantRecoverable: false, wantStep: false},
		{name: "deferral_joined_with_structural", err: errors.Join(ErrProjectBusy, sql.ErrConnDone), wantRecoverable: false, wantStep: false},
		{name: "step_wrapping_store_error", err: &PromotionStepError{Phase: PromotionCommitted, Code: PromotionRecoveryStepFailed, Err: wrapPromotionStoreError("CommitPromotion", sql.ErrConnDone)}, wantRecoverable: false, wantStep: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotStep, gotRecoverable := ClassifyPromotionRecoveryError(tc.err)
			if gotRecoverable != tc.wantRecoverable || (gotStep != nil) != tc.wantStep {
				t.Fatalf("ClassifyPromotionRecoveryError(%v) = (%v, %v), want (step=%v, recoverable=%v)", tc.err, gotStep, gotRecoverable, tc.wantStep, tc.wantRecoverable)
			}
		})
	}
}
