package store_test

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPromoteMessageIfCurrent_AtomicWorkerGenerationAndProgressChecks(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t, "proj-1")
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, "proj-1")
	testutil.FailErr(t, "create session", err)
	testdbseed.InsertWorkflowRun(t, st.DB(), "run-"+sess.ID, sess.ID, "proj-1")

	progressStore := progress.NewSQLStore(st.DB(), st)
	initialSeed := progresstest.SeedRows(t, progressStore, sess.ID, progress.RowSpec{Label: "Card 1"})
	seeded := progresstest.UpdateRows(t, progressStore, sess.ID, progress.UpdateRowSpec{ID: initialSeed.Rows[0].ID, State: progresstest.State("done")})
	initialProgressVer := int64(seeded.DocumentVersion())

	promoter, ok := st.Transcript.(store.GuardedMessagePromoter)
	if !ok {
		t.Fatal("sqlTranscript must implement GuardedMessagePromoter")
	}

	// Append a provisional internal assistant draft.
	draft := api.Message{
		ID:          "draft-report-1",
		Role:        api.MessageRoleAssistant,
		Content:     "All cards verified.",
		Visibility:  api.MessageVisibilityInternal,
		DraftStatus: api.DraftStatusLive,
	}
	testutil.FailErr(t, "append provisional draft", st.Transcript.AppendMessages(ctx, sess.ID, draft))

	promotePatch := draft
	promotePatch.Visibility = api.MessageVisibilityTranscript
	promotePatch.Kind = api.MessageKindCompletionReport
	promotePatch.DraftStatus = api.DraftStatusCommitted

	// Case 1: Second writer bumps sessions.worker_generation (e.g., new worker ordinal)
	// AFTER eligibility was read at gen=0 and BEFORE PromoteMessageIfCurrent commits.
	_, err = st.DB().ExecContext(ctx,
		`UPDATE sessions SET worker_generation = worker_generation + 1 WHERE id = ?`,
		sess.ID,
	)
	testutil.FailErr(t, "bump sessions.worker_generation", err)

	_, err = promoter.PromoteMessageIfCurrent(ctx, sess.ID, draft.ID, promotePatch, store.PromotionVersionGuard{
		WorkerGeneration: 0,
		ProgressVersion:  initialProgressVer,
		ProgressRootID:   sess.ID,
	})
	if !errors.Is(err, store.ErrStalePromotionVersion) {
		t.Fatalf("stale worker generation error = %v, want ErrStalePromotionVersion", err)
	}
	got, err := st.Transcript.GetMessage(ctx, sess.ID, draft.ID)
	testutil.FailErr(t, "read message after worker-gen abort", err)
	if got.Visibility != api.MessageVisibilityInternal || got.Kind == api.MessageKindCompletionReport {
		t.Fatalf("stale report leaked into transcript after worker gen bump: visibility=%q kind=%q", got.Visibility, got.Kind)
	}

	// Case 2: Second writer commits a new required progress row (bumping document_version)
	// AFTER eligibility was read at initialProgressVer and BEFORE PromoteMessageIfCurrent commits.
	updatedSnap := progresstest.SeedRows(t, progressStore, sess.ID,
		progress.RowSpec{Label: "Card 1", State: "done"},
		progress.RowSpec{Label: "Card 2", State: "pending"},
	)
	if int64(updatedSnap.DocumentVersion()) == initialProgressVer {
		t.Fatal("expected progress document version to advance")
	}

	_, err = promoter.PromoteMessageIfCurrent(ctx, sess.ID, draft.ID, promotePatch, store.PromotionVersionGuard{
		WorkerGeneration: 1,
		ProgressVersion:  initialProgressVer,
		ProgressRootID:   sess.ID,
	})
	if !errors.Is(err, store.ErrStalePromotionVersion) {
		t.Fatalf("stale progress version error = %v, want ErrStalePromotionVersion", err)
	}
	got, err = st.Transcript.GetMessage(ctx, sess.ID, draft.ID)
	testutil.FailErr(t, "read message after progress-version abort", err)
	if got.Visibility != api.MessageVisibilityInternal || got.Kind == api.MessageKindCompletionReport {
		t.Fatalf("stale report leaked into transcript after progress bump: visibility=%q kind=%q", got.Visibility, got.Kind)
	}

	// Case 3: Matching current (workerGen=1, progressVer=updatedSnap.DocumentVersion())
	// commits atomically and promotes the message to the transcript.
	committed, err := promoter.PromoteMessageIfCurrent(ctx, sess.ID, draft.ID, promotePatch, store.PromotionVersionGuard{
		WorkerGeneration: 1,
		ProgressVersion:  int64(updatedSnap.DocumentVersion()),
		ProgressRootID:   sess.ID,
	})
	testutil.FailErr(t, "promote with current versions", err)
	if committed.Visibility != api.MessageVisibilityTranscript || committed.Kind != api.MessageKindCompletionReport {
		t.Fatalf("committed = visibility=%q kind=%q, want transcript + completion_report", committed.Visibility, committed.Kind)
	}
	got, err = st.Transcript.GetMessage(ctx, sess.ID, draft.ID)
	testutil.FailErr(t, "read promoted message", err)
	if got.Visibility != api.MessageVisibilityTranscript || got.Kind != api.MessageKindCompletionReport {
		t.Fatalf("stored = visibility=%q kind=%q, want transcript + completion_report", got.Visibility, got.Kind)
	}

	// Case 4: Invalid negative guard versions fail closed without mutating the row.
	_, err = promoter.PromoteMessageIfCurrent(ctx, sess.ID, draft.ID, promotePatch, store.PromotionVersionGuard{
		WorkerGeneration: 1,
		ProgressVersion:  -1,
		ProgressRootID:   sess.ID,
	})
	if !errors.Is(err, store.ErrStalePromotionVersion) {
		t.Fatalf("negative progress guard error = %v, want ErrStalePromotionVersion", err)
	}
}
