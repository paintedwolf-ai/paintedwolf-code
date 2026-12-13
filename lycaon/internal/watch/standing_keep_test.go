package watch

import (
	"context"
	"errors"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWW07KeepReviewAndReplay(t *testing.T) {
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
		r, err := h.store.Register(ctx, RegisterRequest{Owner: Owner{ProjectID: h.projectID, SessionID: "chat-1"},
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

func TestWW07KeepSingleZoneAndCompetingEnd(t *testing.T) {
	h := newWW07StandingHarness(t, time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC))
	ctx := t.Context()
	source := func(name string) string {
		reg, err := h.store.Register(ctx, RegisterRequest{Owner: Owner{ProjectID: h.projectID, SessionID: "chat-1"},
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
