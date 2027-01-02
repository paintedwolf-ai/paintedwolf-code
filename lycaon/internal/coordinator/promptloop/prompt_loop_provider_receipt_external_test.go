package promptloop_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/session/spendguard"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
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

func watchTurnSession(t *testing.T, limit int) (*store.Repositories, *api.Session) {
	t.Helper()
	ctx := t.Context()
	repos := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	_, err = repos.DB().ExecContext(ctx, `
		INSERT INTO watch_runs (run_id, watch_id, project_id, run_key, status, scheduled_for, session_id, created_at, spend_limit_usd)
		VALUES ('run-1', 'watch-1', ?, 'run-key-1', 'running', '2026-12-01T12:00:00Z', ?, '2026-12-01T12:00:00Z', ?)
	`, testdbseed.DefaultProjectID, sess.ID, limit)
	testutil.FailErr(t, "seed active watch run", err)
	return repos, sess
}

func TestTurnReceiptOutcomesDriveWatchChargeLedger(t *testing.T) {
	const oneDollarNanos = int64(1_000_000_000)

	setup := func(t *testing.T, client modelcall.LLMClient) (*promptloop.PromptLoop, *api.Session, *store.Repositories, *spendguard.Service) {
		t.Helper()
		repos, sess := watchTurnSession(t, 2)

		tracker := cost.NewSQLTracker(repos.DB(), fixedTurnPricer{})
		guard := spendguard.New(fixedTurnLimits{}, tracker)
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

type turnCallHub struct {
	events.EventHub
	calls []api.LLMCallEvent
}

func (h *turnCallHub) Publish(ctx context.Context, topic api.EventTopic, key events.PublishKey, data any) error {
	if call, ok := data.(api.LLMCallEvent); ok {
		h.calls = append(h.calls, call)
	}
	return h.EventHub.Publish(ctx, topic, key, data)
}

func TestProseRetryWatchReceipts(t *testing.T) {
	for _, tc := range []struct {
		name       string
		limit      int
		calls      int
		retryState string
	}{
		{"first_call_exhausts_limit", 1, 1, ""},
		{"never_sent", 2, 2, ""},
		{"written_without_answer", 2, 2, "unknown"},
		{"answered", 2, 2, "reported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := cost.WithRequiredLedger(t.Context(), "run-1")
			repos, sess := watchTurnSession(t, tc.limit)
			hub := &turnCallHub{EventHub: events.NewMemoryHub()}
			var ids []string
			transportErr := errors.New("transport stopped")
			deps := promptloop.StoreDeps(repos)
			deps.Projection.Events = &events.Publisher{Hub: hub}
			deps.Model.Cost = cost.NewSQLTracker(repos.DB(), fixedTurnPricer{})
			deps.Context.Tools = toolstest.NewRegistry()
			deps.Context.Policy = &recordingToolPolicy{}
			deps.Context.Limits = loopTestLimits(1)
			deps.Context.CoordinatorFrame = investigateCoordinatorContext()
			deps.Model.LLM = scriptedTurnStreamClient{fn: func(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
				id := req.Debug.CallID
				ids = append(ids, id)
				if id == "" || id != observability.CallIdentityFromContext(ctx).CallID || (len(ids) > 1 && id == ids[0]) {
					t.Errorf("request call IDs %v, context identity %+v", ids, observability.CallIdentityFromContext(ctx))
				}
				var status string
				err := repos.DB().QueryRowContext(ctx, "SELECT status FROM llm_calls WHERE id = ?", id).Scan(&status)
				if err != nil || status != "started" {
					t.Errorf("call %s reached transport with receipt %q, %v", id, status, err)
				}
				budget := providerretry.RequestDeliveryBudget(ctx, nil)
				chunk := modelcall.StreamChunk{ProviderID: "mock", Model: "priced", Done: true,
					Usage: modelcall.TokenUsage{PromptTokens: 10, CompletionTokens: len(ids)}}
				if len(ids) == 1 {
					chunk.ToolCalls = []api.ToolCall{{ID: "up-1", Name: "command", Args: map[string]any{"command": "true"}}}
				} else if tc.retryState == "reported" {
					chunk.Content = "summary"
				} else {
					budget.ObserveAttemptOutcome(tc.retryState == "unknown", false)
					return nil, transportErr
				}
				budget.ObserveAttemptOutcome(true, true)
				ch := make(chan modelcall.StreamChunk, 1)
				ch <- chunk
				close(ch)
				return ch, nil
			}}
			result, err := promptloop.NewPromptLoopForTest(deps).Run(ctx, promptloop.PromptRunInput{
				SessionID: sess.ID, Session: sess, History: userHistory("Summarize"),
				UserPrompt: "Summarize", ProfileID: "coordinator", ProseFinish: true,
			})
			if len(ids) != tc.calls {
				t.Fatalf("provider requests = %v, want %d, turn error = %v", ids, tc.calls, err)
			}
			switch {
			case tc.calls == 1:
				if !errors.Is(err, cost.ErrWatchAccounting) {
					t.Errorf("turn error = %v, want watch accounting refusal", err)
				}
			case tc.retryState == "reported":
				testutil.FailErr(t, "retry answer", err)
				if result == nil || result.LastAssistantContent != "summary" {
					t.Fatalf("retry result = %+v", result)
				}
			case !errors.Is(err, transportErr):
				t.Errorf("turn error = %v, want retry transport failure", err)
			}
			wantRows := 1
			if tc.retryState != "" {
				wantRows++
			}
			var calls, charges int
			testutil.FailErr(t, "count receipts", repos.DB().QueryRowContext(ctx, "SELECT count(*) FROM llm_calls").Scan(&calls))
			testutil.FailErr(t, "count charges", repos.DB().QueryRowContext(ctx, "SELECT count(*) FROM watch_run_charges").Scan(&charges))
			if calls != wantRows || charges != wantRows {
				t.Errorf("calls = %d, charges = %d, want %d of each", calls, charges, wantRows)
			}
			for i, id := range ids[:wantRows] {
				var state string
				testutil.FailErr(t, "read call receipt", repos.DB().QueryRowContext(ctx, "SELECT status FROM llm_calls WHERE id = ?", id).Scan(&state))
				if want := []string{"reported", tc.retryState}[i]; state != want {
					t.Errorf("receipt %s = %q, want %q", id, state, want)
				}
			}
			spend, spendErr := cost.ActiveWatchSpend(ctx, repos.DB(), sess.ID)
			if tc.retryState == "unknown" {
				if !errors.Is(spendErr, cost.ErrWatchAccounting) {
					t.Errorf("unknown delivery failed to block further spending: %+v, %v", spend, spendErr)
				}
			} else if spendErr != nil || spend.NanoUSD != int64(wantRows)*1_000_000_000 {
				t.Errorf("watch spend = %+v, %v, want %d USD", spend, spendErr, wantRows)
			}
			if len(hub.calls) != 2*len(ids) {
				t.Fatalf("call events = %+v, want one active and one terminal event per request", hub.calls)
			}
			for i, id := range ids {
				active, end := hub.calls[i*2], hub.calls[i*2+1]
				status, writes := api.LLMCallStatusOK, 1
				if i == 1 && tc.retryState != "reported" {
					status = api.LLMCallStatusError
					if tc.retryState == "" {
						writes = 0
					}
				}
				if active.CallID != id || active.Status != api.LLMCallStatusActive || active.Writes != 0 ||
					end.CallID != id || end.Status != status || end.Writes != writes || end.UncertainDelivery != (i == 1 && tc.retryState == "unknown") {
					t.Errorf("call %s: active = %+v, terminal = %+v", id, active, end)
				}
			}
		})
	}
}
