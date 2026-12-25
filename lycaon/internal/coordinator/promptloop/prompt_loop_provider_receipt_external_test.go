package promptloop_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/session/spendguard"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type fixedTurnPricer struct{}

func (fixedTurnPricer) EstimateCost(_, _ string, _ cost.TokenUsage) (cost.CostEstimate, error) {
	return cost.CostEstimate{EstimatedUSD: 1, Currency: "USD"}, nil
}
func (fixedTurnPricer) NoCharge(string, string) bool { return false }

type fixedTurnLimits struct{}

func (fixedTurnLimits) Effective(context.Context, *api.Session) (settings.SessionLimits, error) {
	return settings.SessionLimits{SpendCeilingEnabled: true, SessionSpendCeilingUSD: 10}, nil
}

type scriptedTurnStreamClient struct {
	fn func(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error)
}

func (c scriptedTurnStreamClient) Complete(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return nil, errors.New("unused")
}

func (c scriptedTurnStreamClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return c.fn(ctx, req)
}

func TestTurnReceiptOutcomesDriveWatchChargeLedger(t *testing.T) {
	const oneDollarNanos = int64(1_000_000_000)

	setup := func(t *testing.T, client modelcall.LLMClient) (*promptloop.PromptLoop, *api.Session, *store.Repositories, *spendguard.Service) {
		t.Helper()
		ctx := t.Context()
		repos := storetest.New(t, testdbseed.DefaultProjectID)
		sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		_, err = repos.DB().ExecContext(ctx, `
			INSERT INTO watch_runs (run_id, watch_id, project_id, run_key, status, scheduled_for, session_id, created_at)
			VALUES ('run-1', 'watch-1', ?, 'run-key-1', 'running', '2026-12-01T12:00:00Z', ?, '2026-12-01T12:00:00Z')
		`, testdbseed.DefaultProjectID, sess.ID)
		testutil.FailErr(t, "seed active watch run", err)

		tracker := cost.NewSQLTracker(repos.DB(), fixedTurnPricer{})
		guard := spendguard.New(nil, fixedTurnLimits{}, tracker)
		guard.SetRunSpendLookup(func(lookupCtx context.Context, sessionID string) (cost.RunSpend, error) {
			return cost.ActiveWatchSpend(lookupCtx, repos.DB(), sessionID)
		})

		deps := promptloop.StoreDeps(repos)
		deps.Model.LLM = client
		deps.Model.Cost = tracker
		loop := promptloop.NewPromptLoopForTest(deps)
		return loop, sess, repos, guard
	}

	t.Run("answered 503 rejection voids receipt and leaves no watch charge", func(t *testing.T) {
		streamCalls := 0
		client := scriptedTurnStreamClient{fn: func(ctx context.Context, _ modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
			streamCalls++
			providerretry.RequestDeliveryBudget(ctx, nil).ObserveAttemptOutcome(true, true)
			return nil, &failure.ProviderOverloadedError{ProviderID: "mock", Model: "priced", Status: 503}
		}}
		loop, sess, repos, guard := setup(t, client)
		_, err := loop.Run(t.Context(), promptloop.PromptRunInput{
			SessionID: sess.ID,
			Session:   sess,
			History:   userHistory("check status"),
		})
		var overloaded *failure.ProviderOverloadedError
		if !errors.As(err, &overloaded) || overloaded.Status != 503 {
			t.Fatalf("err = %v, want *failure.ProviderOverloadedError(503)", err)
		}
		if streamCalls != 1 {
			t.Fatalf("streamCalls = %d, want 1 (provider must be reached)", streamCalls)
		}
		var calls, charges int
		testutil.FailErr(t, "count llm_calls", repos.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM llm_calls`).Scan(&calls))
		testutil.FailErr(t, "count watch_run_charges", repos.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM watch_run_charges`).Scan(&charges))
		if calls != 0 || charges != 0 {
			t.Fatalf("answered rejection left ledger rows: llm_calls=%d watch_run_charges=%d", calls, charges)
		}
		spend, err := cost.ActiveWatchSpend(t.Context(), repos.DB(), sess.ID)
		if err != nil || spend.RunID != "run-1" || spend.NanoUSD != 0 {
			t.Fatalf("active watch spend = %+v, %v; want RunID=run-1 NanoUSD=0 nil", spend, err)
		}
		testutil.FailErr(t, "guard allows next call after answered rejection", guard.Check(t.Context(), sess.ID, sess))
	})

	t.Run("written unanswered request marks receipt unknown and blocks spend", func(t *testing.T) {
		streamCalls := 0
		client := scriptedTurnStreamClient{fn: func(ctx context.Context, _ modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
			streamCalls++
			providerretry.RequestDeliveryBudget(ctx, nil).ObserveAttemptOutcome(true, false)
			return nil, &failure.ProviderSilentError{ProviderID: "mock", Model: "priced", Attempts: 1, Writes: 1, UncertainDelivery: true}
		}}
		loop, sess, repos, guard := setup(t, client)
		_, err := loop.Run(t.Context(), promptloop.PromptRunInput{
			SessionID: sess.ID,
			Session:   sess,
			History:   userHistory("check status"),
		})
		var silent *failure.ProviderSilentError
		if !errors.As(err, &silent) || !silent.UncertainDelivery {
			t.Fatalf("err = %v, want *failure.ProviderSilentError(UncertainDelivery=true)", err)
		}
		if streamCalls != 1 {
			t.Fatalf("streamCalls = %d, want 1 (provider must be reached)", streamCalls)
		}
		var status string
		testutil.FailErr(t, "query llm_calls status", repos.DB().QueryRowContext(t.Context(), `SELECT status FROM llm_calls`).Scan(&status))
		if status != "unknown" {
			t.Fatalf("llm_calls.status = %q, want unknown", status)
		}
		if _, err := cost.ActiveWatchSpend(t.Context(), repos.DB(), sess.ID); !errors.Is(err, cost.ErrWatchAccounting) {
			t.Fatalf("ActiveWatchSpend err = %v, want ErrWatchAccounting", err)
		}
		if err := guard.Check(t.Context(), sess.ID, sess); !errors.Is(err, cost.ErrWatchAccounting) {
			t.Fatalf("guard.Check err = %v, want ErrWatchAccounting", err)
		}
	})

	t.Run("settled turn preserves reported receipt through deferred cleanup", func(t *testing.T) {
		streamCalls := 0
		client := scriptedTurnStreamClient{fn: func(ctx context.Context, _ modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
			streamCalls++
			ch := make(chan modelcall.StreamChunk, 2)
			ch <- modelcall.StreamChunk{Content: "Done."}
			ch <- modelcall.StreamChunk{
				Done: true,
				Usage: modelcall.TokenUsage{
					PromptTokens:     100,
					CompletionTokens: 20,
				},
			}
			close(ch)
			return ch, nil
		}}
		loop, sess, repos, guard := setup(t, client)
		_, err := loop.Run(t.Context(), promptloop.PromptRunInput{
			SessionID: sess.ID,
			Session:   sess,
			History:   userHistory("check status"),
		})
		testutil.FailErr(t, "settled turn", err)
		if streamCalls != 1 {
			t.Fatalf("streamCalls = %d, want 1 (provider must be reached)", streamCalls)
		}
		var status string
		testutil.FailErr(t, "query llm_calls status", repos.DB().QueryRowContext(t.Context(), `SELECT status FROM llm_calls`).Scan(&status))
		if status != "reported" {
			t.Fatalf("llm_calls.status = %q, want reported (deferred cleanup must preserve settled receipt)", status)
		}
		spend, err := cost.ActiveWatchSpend(t.Context(), repos.DB(), sess.ID)
		if err != nil || spend.RunID != "run-1" || spend.NanoUSD != oneDollarNanos {
			t.Fatalf("ActiveWatchSpend = %+v, %v; want RunID=run-1 NanoUSD=%d nil", spend, err, oneDollarNanos)
		}
		testutil.FailErr(t, "guard allows under-cap settled run", guard.Check(t.Context(), sess.ID, sess))
	})
}
