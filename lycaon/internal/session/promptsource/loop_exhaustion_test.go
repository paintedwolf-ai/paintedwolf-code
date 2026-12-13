package promptsource

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/session/batchcontrol"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/turnclock"
	"github.com/lycaon/lycaon/internal/session/turnsettlement"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubSettlementGate struct{}

func (stubSettlementGate) InProgress(context.Context, string) bool { return false }

func TestLoopBuildWiresProductionReadAndContinuationExhaustionSettlement(t *testing.T) {
	cases := []struct {
		name            string
		invoke          func(deps loopwake.LoopDeps, ctx context.Context, sessionID string)
		wantDisposition api.SessionIdleDisposition
		wantNoticePart  string
	}{
		{
			name: "OnReadRecoveryExhausted settles session idle with turn_error and visible notice",
			invoke: func(deps loopwake.LoopDeps, ctx context.Context, sessionID string) {
				if deps.OnReadRecoveryExhausted == nil {
					t.Fatal("production Loop.Build did not wire OnReadRecoveryExhausted")
				}
				deps.OnReadRecoveryExhausted(ctx, sessionID, errors.New("sqlite unavailable"))
			},
			wantDisposition: api.SessionIdleDispositionTurnError,
			wantNoticePart:  "state recovery failed",
		},
		{
			name: "OnSettlementBlocked settles session idle with visible incomplete blockage notice",
			invoke: func(deps loopwake.LoopDeps, ctx context.Context, sessionID string) {
				if deps.OnSettlementBlocked == nil {
					t.Fatal("production Loop.Build did not wire OnSettlementBlocked")
				}
				deps.OnSettlementBlocked(ctx, sessionID, "bounded_continuation_exhausted")
			},
			wantDisposition: api.SessionIdleDispositionCompleted,
			wantNoticePart:  "required work remains open",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := storetest.New(t, testdbseed.DefaultProjectID)
			sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			testutil.FailErr(t, "mark session busy", st.Sessions.SetSessionStatus(t.Context(), sess.ID, api.SessionStatusBusy))

			hub := events.NewMemoryHub()
			sub, unsubscribe, err := hub.Subscribe(t.Context(), events.Subscription{
				Project: sess.ProjectID,
				Viewer:  testutil.HostOwner(),
			})
			testutil.FailErr(t, "subscribe session events", err)
			defer unsubscribe()

			status := execution.NewStatus(st.Sessions, st.Transcript)
			status.SetPublisher(&events.Publisher{Hub: hub})
			settlement := turnsettlement.New(st.Sessions, stubSettlementGate{}, &promptstate.MutexRegistry{}, status, nil, &batchcontrol.Service{})
			settlement.Clocks = turnclock.New(st.Sessions, st.Turns)
			settlement.SetRuntime(coordinator.NewRuntime(coordinator.RuntimeDeps{}))

			loop := &Loop{
				SessionStore:    st.Sessions,
				TranscriptStore: st.Transcript,
				Settlement:      settlement,
			}
			deps := loop.Build()
			tc.invoke(deps, t.Context(), sess.ID)

			updated, err := st.Sessions.Get(t.Context(), sess.ID)
			testutil.FailErr(t, "read settled session", err)
			if updated.Status != api.SessionStatusIdle {
				t.Fatalf("session status = %s, want idle", updated.Status)
			}

			var ev api.SessionEvent
			var found bool
			for !found {
				select {
				case env := <-sub:
					if env.Topic != api.EventTopicSession {
						continue
					}
					if err := json.Unmarshal(env.Data, &ev); err != nil {
						t.Fatalf("decode session event: %v", err)
					}
					if ev.ID == sess.ID && ev.Status == api.SessionStatusIdle {
						found = true
					}
				default:
					t.Fatal("expected visible session idle event published by production handler")
				}
			}
			if ev.IdleDisposition != tc.wantDisposition {
				t.Fatalf("disposition = %q, want %q", ev.IdleDisposition, tc.wantDisposition)
			}
			if !strings.Contains(strings.ToLower(ev.LastMessage), tc.wantNoticePart) {
				t.Fatalf("visible notice = %q, want substring %q", ev.LastMessage, tc.wantNoticePart)
			}
		})
	}
}
