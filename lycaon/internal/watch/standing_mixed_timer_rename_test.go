package watch

import (
	"errors"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStandingWatchMetadataRenameWithElapsedInheritedAt(t *testing.T) {
	ctx := t.Context()
	start := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	h := newWW07StandingHarness(t, start)

	w, err := h.engine.Create(ctx, h.ownerID, StandingWatchInput{
		ProjectID: h.projectID,
		Name:      "Mixed timer",
		Prompt:    "Check status",
		TimeZone:  "UTC",
		Conditions: []awaitstore.Condition{
			{Kind: "timer", At: "2026-11-24T14:05", TimeZone: "UTC"},
			{Kind: "timer", EveryMinutes: 30},
		},
	})
	testutil.FailErr(t, "create mixed timer", err)

	// Fire and settle the 14:05 one-shot occurrence, then advance to 14:10.
	h.clock.Set(start.Add(5 * time.Minute))
	testutil.FailErr(t, "advance to 14:05", h.store.AdvanceDue(ctx))
	runsAt1405, _, err := h.engine.ListRuns(ctx, h.projectID, w.WatchID, "", 5)
	testutil.FailErr(t, "list 14:05 runs", err)
	if len(runsAt1405) != 1 || runsAt1405[0].Status != RunRunning {
		t.Fatalf("expected 1 running run at 14:05, got %+v", runsAt1405)
	}
	testutil.FailErr(t, "settle 14:05 run", h.engine.SettleRun(ctx, runsAt1405[0].SessionID, RunCompleted))

	h.clock.Set(start.Add(10 * time.Minute))
	before, err := h.engine.Get(ctx, h.projectID, w.WatchID)
	testutil.FailErr(t, "get before rename", err)
	regBefore, err := loadRegistrationByIDTx(ctx, h.db, w.WatchID)
	testutil.FailErr(t, "load reg before rename", err)
	nextBefore, err := PreviewStandingSchedule(before.Conditions, before.TimeZone, before.IntervalAnchor, h.clock.Now(), 1)
	testutil.FailErr(t, "preview before rename", err)
	if len(nextBefore) != 1 || !nextBefore[0].Equal(start.Add(30*time.Minute)) {
		t.Fatalf("expected next due at 14:30, got %+v", nextBefore)
	}

	// Metadata-only rename succeeds and preserves anchor, cursor, and schedule.
	renamed := "Mixed timer renamed"
	after, err := h.engine.Update(ctx, h.ownerID, h.projectID, w.WatchID, before.Revision, StandingWatchPatch{
		Name: &renamed,
	})
	testutil.FailErr(t, "metadata-only rename on live mixed timer", err)
	if after.Name != renamed {
		t.Fatalf("name = %q, want %q", after.Name, renamed)
	}
	if !after.IntervalAnchor.Equal(before.IntervalAnchor) {
		t.Fatalf("interval anchor changed: %v -> %v", before.IntervalAnchor, after.IntervalAnchor)
	}
	if !StandingConditionsEqual(before.Conditions, after.Conditions) {
		t.Fatalf("conditions changed: %+v -> %+v", before.Conditions, after.Conditions)
	}
	regAfter, err := loadRegistrationByIDTx(ctx, h.db, w.WatchID)
	testutil.FailErr(t, "load reg after rename", err)
	if regAfter.Cursors[standingLastEvalCursorKey] != regBefore.Cursors[standingLastEvalCursorKey] {
		t.Fatalf("cursor changed: %q -> %q", regBefore.Cursors[standingLastEvalCursorKey], regAfter.Cursors[standingLastEvalCursorKey])
	}

	// Reload from persisted DB and confirm no replay before 14:30, then due at 14:30.
	h.attachStore(NewStore(h.db, h.clock, ProjectRootAuthority(h.db)))
	testutil.FailErr(t, "recover restarted store", h.store.Recover(ctx))
	reloaded, err := h.engine.Get(ctx, h.projectID, w.WatchID)
	testutil.FailErr(t, "reload watch", err)
	if reloaded.Name != renamed || !reloaded.IntervalAnchor.Equal(before.IntervalAnchor) {
		t.Fatalf("reloaded watch mismatch: %+v", reloaded)
	}
	h.clock.Set(start.Add(29 * time.Minute))
	testutil.FailErr(t, "advance to 14:29", h.store.AdvanceDue(ctx))
	runsBeforeDue, _, err := h.engine.ListRuns(ctx, h.projectID, w.WatchID, "", 5)
	testutil.FailErr(t, "list runs at 14:29", err)
	if len(runsBeforeDue) != 1 {
		t.Fatalf("expected no replay before 14:30, got %d runs", len(runsBeforeDue))
	}
	h.clock.Set(start.Add(30 * time.Minute))
	testutil.FailErr(t, "advance to 14:30", h.store.AdvanceDue(ctx))
	runsAtDue, _, err := h.engine.ListRuns(ctx, h.projectID, w.WatchID, "", 5)
	testutil.FailErr(t, "list runs at 14:30", err)
	if len(runsAtDue) != 2 || runsAtDue[0].Status != RunRunning {
		t.Fatalf("expected 2nd run running at 14:30, got %+v", runsAtDue)
	}
	testutil.FailErr(t, "settle 14:30 run", h.engine.SettleRun(ctx, runsAtDue[0].SessionID, RunCompleted))

	// Control 1: newly supplied/modified past At is still strictly rejected.
	var valErr *ValidationError
	_, err = h.engine.Update(ctx, h.ownerID, h.projectID, w.WatchID, reloaded.Revision, StandingWatchPatch{
		Conditions: []awaitstore.Condition{
			{Kind: "timer", At: "2026-11-24T14:01", TimeZone: "UTC"},
			{Kind: "timer", EveryMinutes: 30},
		},
	})
	if !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for new past At, got %v", err)
	}

	// Control 2: changing TimeZone where At stays past (14:05 CET = 13:05 UTC) is rejected.
	newTZ := "Europe/Berlin"
	_, err = h.engine.Update(ctx, h.ownerID, h.projectID, w.WatchID, reloaded.Revision, StandingWatchPatch{
		TimeZone: &newTZ,
	})
	if !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for timezone change with elapsed At, got %v", err)
	}

	// Control 3: all-expired multi-At watch (nonempty but zero remaining eligible occurrences) is rejected.
	expiredPair, err := h.engine.Create(ctx, h.ownerID, StandingWatchInput{
		ProjectID: h.projectID,
		Name:      "Expired pair",
		Prompt:    "Two one-shots",
		TimeZone:  "UTC",
		Conditions: []awaitstore.Condition{
			{Kind: "timer", At: "2026-11-24T14:35", TimeZone: "UTC"},
			{Kind: "timer", At: "2026-11-24T14:38", TimeZone: "UTC"},
		},
	})
	testutil.FailErr(t, "create expired pair", err)
	h.clock.Set(start.Add(45 * time.Minute)) // 14:45, past both At times
	pairRenamed := "Expired pair renamed"
	_, err = h.engine.Update(ctx, h.ownerID, h.projectID, expiredPair.WatchID, expiredPair.Revision, StandingWatchPatch{
		Name: &pairRenamed,
	})
	if !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for all-expired multi-At rename, got %v", err)
	}
}
