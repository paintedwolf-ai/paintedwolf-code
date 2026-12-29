package watch

import (
	"context"
	"errors"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStandingKeepReviewAndReplay(t *testing.T) {
	ctx := t.Context()
	h := newWW07StandingHarness(t, time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC))
	basis, err := h.engine.Create(ctx, h.ownerID, StandingWatchInput{
		ProjectID: h.projectID, Name: "Basis", Prompt: "Review",
		Gate:          &awaitstore.Condition{Kind: "git_ref", Root: "repo", Ref: "refs/heads/main"},
		Conditions:    []awaitstore.Condition{{Kind: "timer", EveryMinutes: 45}},
		MinGapMinutes: new(90), DailyRunCap: new(3), RunSpendLimitUSD: new(3.5),
		AllowUnpriced: new(true), WorkflowID: "review", ModelID: new("mock:review"), TimeZone: "Asia/Tokyo",
	})
	testutil.FailErr(t, "basis", err)
	propose := func(name string) string {
		t.Helper()
		r, err := h.store.Register(ctx, RegisterRequest{Owner: Owner{Kind: OwnerSession, ProjectID: h.projectID, SessionID: "chat-1"},
			Standing: &StandingDraft{Name: name, Prompt: "Summarize", Replaces: basis.WatchID}, Repeat: true,
			Conditions: []awaitstore.Condition{{Kind: "timer", DelayMS: 1800000}},
		})
		testutil.FailErr(t, "register replacement", err)
		return r.Handle
	}
	handle := propose("Draft")
	keep := func(in StandingWatchInput) (StandingWatch, CancelReceipt, error) {
		return h.engine.KeepAgentWatch(ctx, h.ownerID, "chat-1", handle, in, basis.Revision)
	}
	for _, in := range []StandingWatchInput{{DailyRunCap: new(0)}, {RunSpendLimitUSD: new(0.0)}, {MinGapMinutes: new(0)}, {Gate: basis.Gate, ClearGate: true}, {Conditions: []awaitstore.Condition{{Kind: "timer", DelayMS: 1, EveryMinutes: 45}}}} {
		if _, _, err := keep(in); err == nil {
			t.Fatalf("invalid settings accepted: %+v", in)
		}
	}
	request := StandingWatchInput{AllowUnpriced: new(false)}
	got, receipt, err := keep(request)
	testutil.FailErr(t, "replace", err)
	if got.WatchID != basis.WatchID || got.Name != "Draft" || got.Prompt != "Summarize" || got.Conditions[0].EveryMinutes != 30 || got.AllowUnpriced || got.Gate == nil || got.Gate.Root != h.rootID || got.ModelID != basis.ModelID || got.WorkflowID != basis.WorkflowID || got.MinGapMinutes != 90 || got.DailyRunCap != 3 || got.RunSpendLimitUSD != 3.5 || got.TimeZone != "Asia/Tokyo" {
		t.Fatalf("replacement settings: %+v", got)
	}
	h.restartStore(ctx)
	replayed, again, err := keep(request)
	testutil.FailErr(t, "replay lost response", err)
	if replayed.Revision != got.Revision || receipt.ReceiptID == "" || again.ReceiptID != receipt.ReceiptID || again.StandingWatchID != got.WatchID {
		t.Fatalf("replayed: %+v %+v", replayed, again)
	}
	if _, _, err = keep(StandingWatchInput{}); err == nil {
		t.Fatal("different request consumed a receipt")
	}
	basis = got
	handle = propose("Clear")
	cleared, _, err := keep(StandingWatchInput{ClearGate: true, ModelID: new("")})
	testutil.FailErr(t, "clear gate and model", err)
	if cleared.Gate != nil || cleared.ModelID != "" {
		t.Fatalf("settings were not cleared: %+v", cleared)
	}
}

func TestStandingKeepSingleZoneAndCompetingEnd(t *testing.T) {
	h := newWW07StandingHarness(t, time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC))
	ctx := t.Context()
	source := func(name string) string {
		reg, err := h.store.Register(ctx, RegisterRequest{Owner: Owner{Kind: OwnerSession, ProjectID: h.projectID, SessionID: "chat-1"},
			Standing:   &StandingDraft{Name: name, Prompt: "Summarize"},
			Conditions: []awaitstore.Condition{{Kind: "timer", At: "2026-11-25T09:00", TimeZone: "Asia/Tokyo"}, {Kind: "timer", At: "2026-11-25T12:00", TimeZone: "Europe/Paris"}},
		})
		testutil.FailErr(t, "register mixed zones", err)
		return reg.Handle
	}
	keep := func(handle, zone string) (StandingWatch, error) {
		got, _, err := h.engine.KeepAgentWatch(ctx, h.ownerID, "chat-1", handle, StandingWatchInput{TimeZone: zone}, 0)
		return got, err
	}
	handle := source("Mixed")
	if _, err := keep(handle, ""); err == nil {
		t.Fatal("mixed zones silently converted")
	}
	got, err := keep(handle, "Asia/Tokyo")
	testutil.FailErr(t, "keep reviewed zone", err)
	if got.DailyRunCap != 8 || got.MinGapMinutes != 15 || got.RunSpendLimitUSD != 2 || got.Conditions[1].TimeZone != "Asia/Tokyo" {
		t.Fatalf("defaults: %+v", got)
	}
	for _, end := range []string{"cancel", "expire"} {
		handle = source(end)
		callbacks := h.engine.callbacks()
		callbacks.ModelPriceCheck = func(context.Context, string, string) (bool, error) {
			if end == "cancel" {
				_, err := h.engine.CancelByPerson(ctx, "chat-1", handle)
				testutil.FailErr(t, "concurrent dismissal", err)
			} else {
				h.clock.Advance(DefaultLifetime)
			}
			return true, nil
		}
		h.engine.SetCallbacks(callbacks)
		var unavailable *KeepUnavailableError
		if _, err = keep(handle, "Asia/Tokyo"); !errors.As(err, &unavailable) {
			t.Fatalf("%s lost: %v", end, err)
		}
	}
	list, err := h.engine.List(ctx, h.projectID, true)
	testutil.FailErr(t, "list surviving records", err)
	if len(list) != 1 || list[0].WatchID != got.WatchID {
		t.Fatalf("consumed stale proposals: %+v", list)
	}
}

func TestStandingExecutionChoiceAtAdmission(t *testing.T) {
	h := newWW07StandingHarness(t, time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC))
	ctx := t.Context()
	model := "mock:priced"
	callbacks := h.engine.callbacks()
	callbacks.ProjectDefaults = func(context.Context, []string) (string, string, string) { return "default", model, "UTC" }
	callbacks.ResolveExecution = func(_ context.Context, sw StandingWatch) (string, error) {
		if sw.WorkflowID != "default" && sw.WorkflowID != "review" {
			return "", invalidField("workflow_id", "unknown workflow")
		}
		if sw.ModelID == "mock:missing" {
			return "", invalidField("model_id", "unavailable model")
		}
		return sw.ModelID, nil
	}
	h.engine.SetCallbacks(callbacks)
	input := StandingWatchInput{ProjectID: h.projectID, Name: "Dynamic", Prompt: "Review", Conditions: []awaitstore.Condition{{Kind: "timer", EveryMinutes: 30}}}
	sw, err := h.engine.Create(ctx, h.ownerID, input)
	testutil.FailErr(t, "save dynamic model", err)
	if sw.ModelID != "" {
		t.Fatalf("project model persisted as override: %q", sw.ModelID)
	}
	for _, unavailable := range []string{"mock:missing", "custom:unpriced"} {
		model = unavailable
		if _, err = h.engine.RunNow(ctx, h.ownerID, h.projectID, sw.WatchID, sw.Revision); err == nil || len(h.dispatched) > 0 {
			t.Fatalf("invalid model %q dispatched, err=%v", model, err)
		}
	}
	model = "mock:priced"
	for _, patch := range []StandingWatchPatch{{WorkflowID: new("missing")}, {Target: &StandingTarget{Kind: "existing_chat", SessionID: "chat-1"}, ModelID: new("mock:other")}, {Target: &StandingTarget{Kind: "existing_chat", SessionID: "chat-1"}, WorkflowID: new("review")}} {
		if _, err = h.engine.Update(ctx, h.ownerID, h.projectID, sw.WatchID, sw.Revision, patch); err == nil {
			t.Fatalf("accepted conflicting patch: %+v", patch)
		}
	}
	changed, err := h.engine.Update(ctx, h.ownerID, h.projectID, sw.WatchID, sw.Revision, StandingWatchPatch{ModelID: new("mock:override"), WorkflowID: new("review")})
	testutil.FailErr(t, "select model and workflow", err)
	chat, err := h.engine.Update(ctx, h.ownerID, h.projectID, sw.WatchID, changed.Revision, StandingWatchPatch{Target: &StandingTarget{Kind: "existing_chat", SessionID: "chat-1"}})
	testutil.FailErr(t, "switch target", err)
	if chat.ModelID != "" || chat.WorkflowID != "default" || chat.Target.SessionID != "chat-1" {
		t.Fatalf("existing chat retained overrides: %+v", chat)
	}
}

func TestStandingKeptDelayPreservesLaterFoldInstant(t *testing.T) {
	ctx := t.Context()
	// 01:00:15 PDT plus 89 minutes reaches 01:29:15 PST on the repeated hour.
	now := time.Date(2026, 11, 1, 8, 0, 15, 0, time.UTC)
	h := newWW07StandingHarness(t, now)
	source, err := h.store.Register(ctx, RegisterRequest{
		Owner:      Owner{Kind: OwnerSession, SessionID: "chat-1", ProjectID: h.projectID},
		Standing:   &StandingDraft{Name: "Fold", Prompt: "Check"},
		Conditions: []awaitstore.Condition{{Kind: "timer", DelayMS: (89 * time.Minute).Milliseconds()}},
	})
	testutil.FailErr(t, "register relative timer", err)
	sw, _, err := h.engine.KeepAgentWatch(ctx, h.ownerID, "chat-1", source.Handle, StandingWatchInput{TimeZone: "America/Los_Angeles"}, 0)
	testutil.FailErr(t, "keep later instant", err)
	next, err := PreviewStandingSchedule(sw.Conditions, sw.TimeZone, sw.IntervalAnchor, now, 1)
	testutil.FailErr(t, "preview fold", err)
	if len(next) != 1 || !next[0].Equal(time.Date(2026, 11, 1, 9, 30, 0, 0, time.UTC)) {
		t.Fatalf("wrong fold: %+v, %+v", next, sw.Conditions)
	}
	if _, err = h.engine.Update(ctx, h.ownerID, h.projectID, sw.WatchID, sw.Revision, StandingWatchPatch{
		Conditions: []awaitstore.Condition{{Kind: "timer", At: "2026-11-02T09:00", TimeZone: "Europe/Paris"}},
	}); err == nil {
		t.Fatal("per-condition zone overrode watch zone")
	}
	edited, err := h.engine.Update(ctx, h.ownerID, h.projectID, sw.WatchID, sw.Revision, StandingWatchPatch{TimeZone: new("Asia/Tokyo")})
	testutil.FailErr(t, "change time zone", err)
	if edited.Conditions[0].TimeZone != "Asia/Tokyo" || edited.TimeZone != "Asia/Tokyo" || edited.Conditions[0].At != sw.Conditions[0].At {
		t.Fatalf("zone change: %+v", edited)
	}
}

func TestWH05StandingWatchTimerAfterLastFolderDetach(t *testing.T) {
	ctx := t.Context()
	h := newWW07StandingHarness(t, time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC))
	input := StandingWatchInput{ProjectID: h.projectID, Name: "Checks", Prompt: "Summarize", Conditions: []awaitstore.Condition{{Kind: "timer", EveryMinutes: 60}}}
	sw, err := h.engine.Create(ctx, h.ownerID, input)
	testutil.FailErr(t, "new chat with primary root", err)
	_, err = h.db.ExecContext(ctx, "DELETE FROM project_roots WHERE project_id=?", h.projectID)
	testutil.FailErr(t, "detach last folder", err)
	unavailable := func(err error) {
		t.Helper()
		var invalid *ValidationError
		if !errors.As(err, &invalid) || invalid.Field != "target.kind" {
			t.Fatalf("missing new chat workspace: %v", err)
		}
	}
	_, err = h.engine.Create(ctx, h.ownerID, input)
	unavailable(err)
	_, err = h.engine.RunNow(ctx, h.ownerID, h.projectID, sw.WatchID, sw.Revision)
	unavailable(err)
	paused, err := h.engine.Get(ctx, h.projectID, sw.WatchID)
	if err != nil || paused.State != StatePaused || paused.StateReason != "target_unavailable" || len(h.dispatched) != 0 {
		t.Fatalf("new chat dispatch after root removal: %+v %v", paused, err)
	}
	_, err = h.engine.Resume(ctx, h.ownerID, h.projectID, sw.WatchID, paused.Revision)
	unavailable(err)
	existing := &StandingTarget{Kind: "existing_chat", SessionID: "chat-1"}
	repaired, err := h.engine.Update(ctx, h.ownerID, h.projectID, sw.WatchID, paused.Revision, StandingWatchPatch{Target: existing})
	testutil.FailErr(t, "switch to existing target", err)
	_, err = h.engine.Resume(ctx, h.ownerID, h.projectID, sw.WatchID, repaired.Revision)
	testutil.FailErr(t, "resume without folders", err)
	source, err := h.store.Register(ctx, RegisterRequest{Owner: Owner{Kind: OwnerSession, ProjectID: h.projectID, SessionID: "chat-1"}, Standing: &StandingDraft{Name: "Earlier", Prompt: "Check"}, Repeat: true, Conditions: []awaitstore.Condition{{Kind: "timer", DelayMS: 1800000}}})
	testutil.FailErr(t, "timer proposal", err)
	_, _, err = h.engine.KeepAgentWatch(ctx, h.ownerID, "chat-1", source.Handle, StandingWatchInput{}, 0)
	unavailable(err)
	kept, receipt, err := h.engine.KeepAgentWatch(ctx, h.ownerID, "chat-1", source.Handle, StandingWatchInput{Target: existing}, 0)
	if err != nil || receipt.Outcome != OutcomeKept || kept.Target != *existing {
		t.Fatalf("keep without a new workspace %+v %+v %v", kept, receipt, err)
	}
}

func TestStandingKeepMinuteBoundaryAndTerminalRevision(t *testing.T) {
	ctx := t.Context()
	// Register a live one-shot delay at 12:00:50Z with 60s delay; reviewed instant is 12:02:00Z.
	reviewTime := time.Date(2026, 12, 28, 12, 0, 50, 0, time.UTC)
	h := newWW07StandingHarness(t, reviewTime)
	source, err := h.store.Register(ctx, RegisterRequest{
		Owner:      Owner{Kind: OwnerSession, SessionID: "chat-1", ProjectID: h.projectID},
		Standing:   &StandingDraft{Name: "One-shot check", Prompt: "Check build status"},
		Conditions: []awaitstore.Condition{{Kind: "timer", DelayMS: time.Minute.Milliseconds()}},
		ExpiresAt:  reviewTime.Add(5 * time.Minute),
	})
	testutil.FailErr(t, "register one-shot delay", err)
	beforeKeep, err := loadAgentWatchForKeep(ctx, h.store, "chat-1", source.Handle)
	testutil.FailErr(t, "load initial agent watch", err)
	if beforeKeep.Lifecycle.Revision != 1 {
		t.Fatalf("expected initial revision 1, got %d", beforeKeep.Lifecycle.Revision)
	}

	// Advance across the minute boundary to 12:01:05Z (55s before 12:02:00Z — less than one minute away).
	h.clock.Advance(15 * time.Second)
	reviewedAt := "2026-12-28T12:02:00Z"
	kept, receipt, err := h.engine.KeepAgentWatch(ctx, h.ownerID, "chat-1", source.Handle, StandingWatchInput{
		Prompt:     "Check build status after release",
		Conditions: []awaitstore.Condition{{Kind: "timer", At: reviewedAt}},
		TimeZone:   "UTC",
	}, 0)
	testutil.FailErr(t, "keep with reviewed instant across minute boundary", err)
	if len(kept.Conditions) != 1 || kept.Conditions[0].At != reviewedAt {
		t.Fatalf("expected stored instant %q, got %+v", reviewedAt, kept.Conditions)
	}
	if receipt.State != StateTerminal || receipt.Outcome != OutcomeKept {
		t.Fatalf("expected kept terminal receipt, got %+v", receipt)
	}

	// Verify real terminal revision on the stored agent watch.
	storedAgent, err := loadAgentWatchForKeep(ctx, h.store, "chat-1", source.Handle)
	testutil.FailErr(t, "load kept agent watch", err)
	if storedAgent.Lifecycle.State != StateTerminal || storedAgent.Lifecycle.Revision != 2 {
		t.Fatalf("expected terminal agent watch at revision 2, got state=%s rev=%d", storedAgent.Lifecycle.State, storedAgent.Lifecycle.Revision)
	}

	// Unchanged absolute standing watch edit retains stored instant without drifting.
	edited, err := h.engine.Update(ctx, h.ownerID, h.projectID, kept.WatchID, kept.Revision, StandingWatchPatch{
		Prompt: new("Updated prompt only"),
	})
	testutil.FailErr(t, "edit absolute standing watch prompt only", err)
	if len(edited.Conditions) != 1 || edited.Conditions[0].At != reviewedAt {
		t.Fatalf("expected unchanged absolute instant %q, got %+v", reviewedAt, edited.Conditions)
	}

	// A reviewed absolute instant that has already passed is refused rather than silently shifted.
	source2, err := h.store.Register(ctx, RegisterRequest{
		Owner:      Owner{Kind: OwnerSession, SessionID: "chat-1", ProjectID: h.projectID},
		Standing:   &StandingDraft{Name: "Past check", Prompt: "Check build"},
		Conditions: []awaitstore.Condition{{Kind: "timer", DelayMS: time.Minute.Milliseconds()}},
		ExpiresAt:  reviewTime.Add(5 * time.Minute),
	})
	testutil.FailErr(t, "register second one-shot delay", err)
	h.clock.Advance(time.Minute) // now 12:02:05Z, past reviewedAt 12:02:00Z
	_, _, err = h.engine.KeepAgentWatch(ctx, h.ownerID, "chat-1", source2.Handle, StandingWatchInput{
		Conditions: []awaitstore.Condition{{Kind: "timer", At: reviewedAt}},
		TimeZone:   "UTC",
	}, 0)
	var valErr *ValidationError
	if !errors.As(err, &valErr) || valErr.Field != "conditions[0].at" {
		t.Fatalf("expected conditions[0].at validation refusal for passed instant, got %v", err)
	}
}
