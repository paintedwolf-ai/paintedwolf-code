package watch

import (
	"context"
	"errors"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/session/spendguard"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type watchTestPricer struct{}

func (watchTestPricer) EstimateCost(_, model string, _ cost.TokenUsage) (cost.CostEstimate, error) {
	return cost.CostEstimate{EstimatedUSD: 1, Currency: "USD", Unpriced: model == "unpriced"}, nil
}
func (watchTestPricer) NoCharge(string, string) bool { return false }

type watchSessionLimits struct{ limit float64 }

func (l *watchSessionLimits) Effective(context.Context, *api.Session) (settings.SessionLimits, error) {
	return settings.SessionLimits{SpendCeilingEnabled: true, SessionSpendCeilingUSD: l.limit}, nil
}

func TestWH07IndependentRunSpendAndDurableWorkerReceipts(t *testing.T) {
	ctx := t.Context()
	h := newWW07StandingHarness(t, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	sw := claimWatch(t, h, "guarded")
	tracker := cost.NewSQLTracker(h.db, watchTestPricer{})
	limits := &watchSessionLimits{10}
	guard := spendguard.New(nil, limits, tracker)
	guard.SetRunSpendLookup(h.engine.ActiveRunSpend)
	root := &api.Session{ID: "chat-1"}
	call := func(id string, usd int64) cost.UsageEvent {
		nanos := usd * 1_000_000_000
		return cost.UsageEvent{ID: id, SessionID: root.ID, ProjectID: h.projectID, Model: "priced", ProviderID: "mock", Caller: cost.CallerCoordinator, PromptTokens: 100, EstimatedNanoUSD: &nanos}
	}
	charge := func(evt cost.UsageEvent) {
		testutil.FailErr(t, "begin provider call", tracker.BeginCall(ctx, evt))
		testutil.FailErr(t, "report", tracker.RecordUsage(ctx, evt))
		testutil.FailErr(t, "repeated receipt", tracker.RecordUsage(ctx, evt))
	}
	charge(call("history", 5))
	run := manualClaim(t, h, sw)
	testutil.FailErr(t, "initial guard", guard.Check(ctx, root.ID, root))
	charge(call("parent", 1))
	testdbseed.InsertChildSession(t, h.db, "child", root.ID)
	testdbseed.InsertWorkerJob(t, h.db, "job", "child")
	_, err := h.db.ExecContext(ctx, "UPDATE worker_jobs SET status='running',parent_session_id=? WHERE id='job'", root.ID)
	testutil.FailErr(t, "active worker", err)
	_, err = h.db.ExecContext(ctx, "INSERT INTO watch_run_workers(job_id,run_id) VALUES('job',?)", run.RunID)
	testutil.FailErr(t, "bind worker", err)
	worker := call("worker", 1)
	worker.Caller = cost.CallerWorker
	worker.SessionID, worker.ParentSessionID = "child", root.ID
	testutil.FailErr(t, "start worker", tracker.BeginCall(ctx, worker))
	testutil.FailErr(t, "checkpoint", h.engine.MarkWaitingForOwnerByID(ctx, run.RunID, root.ID, ""))
	testutil.FailErr(t, "in-flight usage", guard.Check(ctx, root.ID, root))
	testutil.FailErr(t, "report worker", tracker.RecordUsage(ctx, worker))
	testutil.FailErr(t, "duplicate worker", tracker.RecordUsage(ctx, worker))
	for _, id := range []string{root.ID, "child"} {
		got, err := h.engine.ActiveRunSpend(ctx, id)
		if err != nil || got.NanoUSD != 2_000_000_000 || got.LimitUSD != 2 {
			t.Fatalf("ledger for %s: %+v, %v", id, got, err)
		}
	}
	if err := guard.Check(ctx, root.ID, root); !errors.Is(err, spendguard.ErrCeiling) {
		t.Fatalf("run not stopped: %v", err)
	}
	testutil.FailErr(t, "settle", h.engine.SettleRunByID(ctx, run.RunID, root.ID, RunFenced))
	second := manualClaim(t, h, sw)
	testutil.FailErr(t, "late worker receipt", tracker.RecordUsage(ctx, worker))
	st, err := guard.State(ctx, root.ID, root)
	if err != nil || st.SpentUSD != 0 || st.CeilingUSD != 2 || st.Reached {
		t.Fatalf("second run %+v: %+v, %v", second, st, err)
	}
	if err := tracker.BeginCall(cost.WithRequiredLedger(ctx, second.RunID), call("parent", 1)); !errors.Is(err, cost.ErrWatchAccounting) {
		t.Fatalf("previous run receipt reused: %v", err)
	}
	if err := tracker.BeginCall(cost.WithRequiredLedger(ctx, run.RunID), call("late", 1)); !errors.Is(err, cost.ErrWatchAccounting) {
		t.Fatalf("late call rebound to the current run: %v", err)
	}
	limits.limit = 7
	if err := guard.Check(ctx, root.ID, root); !errors.Is(err, spendguard.ErrCeiling) {
		t.Fatalf("stricter cumulative session limit not enforced: %v", err)
	}
	limits.limit = 10
	testutil.FailErr(t, "delete watch", h.engine.Delete(ctx, h.ownerID, h.projectID, sw.WatchID, sw.Revision))
	unknown := call("unknown", 0)
	unknown.Model = "unpriced"
	if err := tracker.BeginCall(ctx, unknown); !errors.Is(err, cost.ErrWatchAccounting) {
		t.Fatalf("unpriced call: %v", err)
	}
	unknown.Model = "priced"
	testutil.FailErr(t, "unknown call", tracker.BeginCall(ctx, unknown))
	testutil.FailErr(t, "interrupted", tracker.MarkCallUnknown(ctx, unknown.ID))
	if err := guard.Check(ctx, root.ID, root); !errors.Is(err, cost.ErrWatchAccounting) {
		t.Fatalf("deleted watch lost its guard: %v", err)
	}
	testutil.FailErr(t, "settle surviving run", h.engine.SettleRunByID(ctx, second.RunID, root.ID, RunFailed))
	testutil.FailErr(t, "release watch guard", guard.Check(ctx, root.ID, root))
}

func TestWH07LocalBillingDaysAndExactInstantPaging(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		start time.Time
		hours int
	}{
		{time.Date(2026, 3, 8, 8, 0, 0, 0, time.UTC), 23},
		{time.Date(2026, 11, 1, 7, 0, 0, 0, time.UTC), 25},
	} {
		day, err := watchBillingDay("America/Los_Angeles", tc.start, 0, 0)
		if err != nil || !day.start.Equal(tc.start) || day.reset.Sub(day.start) != time.Duration(tc.hours)*time.Hour {
			t.Fatalf("day %+v, %v", day, err)
		}
	}
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	h := newWW07StandingHarness(t, start)
	sw, err := h.engine.Create(ctx, h.ownerID, StandingWatchInput{ProjectID: h.projectID, Name: "days", Prompt: "review", TimeZone: "UTC", DailyRunCap: new(2), Conditions: []awaitstore.Condition{{Kind: "timer", EveryMinutes: 60}}})
	testutil.FailErr(t, "create", err)
	a := manualClaim(t, h, sw)
	testutil.FailErr(t, "settle", h.engine.SettleRunByID(ctx, a.RunID, a.SessionID, RunCompleted))
	h.clock.Advance(time.Nanosecond)
	b := manualClaim(t, h, sw)
	testutil.FailErr(t, "settle", h.engine.SettleRunByID(ctx, b.RunID, b.SessionID, RunCompleted))
	first, next, err := h.engine.ListRuns(ctx, h.projectID, sw.WatchID, "", 1)
	if err != nil || len(first) != 1 || first[0].RunID != b.RunID || next != b.RunID {
		t.Fatalf("first page %+v, %v", first, err)
	}
	last, _, err := h.engine.ListRuns(ctx, h.projectID, sw.WatchID, next, 1)
	if err != nil || len(last) != 1 || last[0].RunID != a.RunID {
		t.Fatalf("second page %+v, %v", last, err)
	}
	zone := "America/Los_Angeles"
	sw, err = h.engine.Update(ctx, h.ownerID, h.projectID, sw.WatchID, sw.Revision, StandingWatchPatch{TimeZone: &zone})
	testutil.FailErr(t, "change zone", err)
	if !sw.DailyResetAt.Equal(start.Add(32 * time.Hour)) {
		t.Fatalf("extended reset %s", sw.DailyResetAt)
	}
	h.clock.Advance(32*time.Hour - 2*time.Nanosecond)
	var full *DailyCapReachedError
	if _, err := h.engine.RunNow(ctx, h.ownerID, h.projectID, sw.WatchID, sw.Revision); !errors.As(err, &full) {
		t.Fatalf("allowance reset early: %v", err)
	}
	h.clock.Advance(time.Nanosecond)
	if run := manualClaim(t, h, sw); run.Status != RunRunning {
		t.Fatalf("allowance did not reset: %+v", run)
	}
}

func TestWH07UnknownOutcomeThenSettlementWithoutDoubleCounting(t *testing.T) {
	ctx := t.Context()
	h := newWW07StandingHarness(t, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	sw := claimWatch(t, h, "unknown-settle")
	tracker := cost.NewSQLTracker(h.db, watchTestPricer{})
	guard := spendguard.New(nil, &watchSessionLimits{10}, tracker)
	guard.SetRunSpendLookup(h.engine.ActiveRunSpend)
	root := &api.Session{ID: "chat-1"}
	run := manualClaim(t, h, sw)
	nanos := int64(1_000_000_000)
	evt := cost.UsageEvent{
		ID:               "call-unknown-then-settled",
		SessionID:        root.ID,
		ProjectID:        h.projectID,
		Model:            "priced",
		ProviderID:       "mock",
		Caller:           cost.CallerCoordinator,
		PromptTokens:     100,
		EstimatedNanoUSD: &nanos,
	}

	testutil.FailErr(t, "begin call", tracker.BeginCall(ctx, evt))
	testutil.FailErr(t, "mark unknown", tracker.MarkCallUnknown(ctx, evt.ID))
	if got, err := h.engine.ActiveRunSpend(ctx, root.ID); !errors.Is(err, cost.ErrWatchAccounting) {
		t.Fatalf("after unknown outcome: spend=%+v err=%v want ErrWatchAccounting", got, err)
	}
	if err := guard.Check(ctx, root.ID, root); !errors.Is(err, cost.ErrWatchAccounting) {
		t.Fatalf("unknown outcome must block spend guard: %v", err)
	}

	// Late settlement of the same provider call clears missing and records the charge once.
	testutil.FailErr(t, "settle usage", tracker.RecordUsage(ctx, evt))
	testutil.FailErr(t, "duplicate settlement", tracker.RecordUsage(ctx, evt))
	got, err := h.engine.ActiveRunSpend(ctx, root.ID)
	if err != nil || got.NanoUSD != nanos {
		t.Fatalf("after settlement: spend=%+v err=%v want NanoUSD=%d", got, err, nanos)
	}
	testutil.FailErr(t, "guard allows under-cap settled run", guard.Check(ctx, root.ID, root))
	testutil.FailErr(t, "settle run", h.engine.SettleRunByID(ctx, run.RunID, root.ID, RunCompleted))
}
