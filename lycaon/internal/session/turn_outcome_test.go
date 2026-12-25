package session

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// readTurnOutcome reads the chat as a window opened after an engine restart receives it.
func readTurnOutcome(t *testing.T, st *store.Repositories, sessionID string) api.SessionIdleDisposition {
	t.Helper()
	sess, err := store.NewSQL(st.DB()).Sessions.Get(t.Context(), sessionID)
	testutil.FailErr(t, "read chat", err)
	raw, err := json.Marshal(sess)
	testutil.FailErr(t, "encode chat", err)
	var wire struct {
		IdleDisposition api.SessionIdleDisposition `json:"idle_disposition"`
	}
	testutil.FailErr(t, "decode chat", json.Unmarshal(raw, &wire))
	return wire.IdleDisposition
}

// However a turn ends, a chat read later states the outcome its idle event did.
func TestChatStatesHowItsLastTurnEnded(t *testing.T) {
	providerFailure := &failure.ProviderEmptyCompletionError{ProviderID: "fixture"}
	for name, tc := range map[string]struct {
		want api.SessionIdleDisposition
		end  func(*testing.T, *Host, *store.Repositories, string)
	}{
		"completed": {api.SessionIdleDispositionCompleted, func(t *testing.T, mgr *Host, _ *store.Repositories, id string) {
			_, err := mgr.Submissions.Prompt(t.Context(), id, "Review the project.")
			testutil.FailErr(t, "run turn", err)
		}},
		"model failure": {api.SessionIdleDispositionTurnError, func(t *testing.T, mgr *Host, _ *store.Repositories, id string) {
			mgr.Coordinator.Model.LLM = failingTurnClient{providerFailure}
			if _, err := mgr.Submissions.Prompt(t.Context(), id, "Review the project."); err == nil {
				t.Fatal("the turn succeeded without a model")
			}
		}},
		"unfinished workflow": {api.SessionIdleDispositionTurnError, func(t *testing.T, mgr *Host, st *store.Repositories, id string) {
			mgr.SetWorkflowDomains(workflowDomainFixture(gatedCloseoutView{state: gatedExecuteState()}))
			testutil.FailErr(t, "begin turn", st.Sessions.SetSessionStatus(t.Context(), id, api.SessionStatusBusy))
			testutil.FailErr(t, "settle turn", mgr.Runner.Settlement.Settle(t.Context(), id, api.SessionIdleDispositionCompleted))
		}},
		"stopped by the person": {api.SessionIdleDispositionUserStopped, func(t *testing.T, mgr *Host, _ *store.Repositories, id string) {
			client := stoppedStream{LLMClient: mgr.Coordinator.Model.LLM, entered: make(chan struct{})}
			mgr.Coordinator.Model.LLM = client
			done := make(chan error, 1)
			go func() { _, err := mgr.Submissions.Prompt(t.Context(), id, "Review the project."); done <- err }()
			select {
			case <-client.entered:
			case err := <-done:
				t.Fatalf("the turn ended before its stream: %v", err)
			}
			testutil.FailErr(t, "stop turn", mgr.Stops.Abort(t.Context(), id, "user stopped"))
			if err := <-done; !errors.Is(err, lifecycle.ErrStopping) {
				t.Fatalf("stopped turn returned %v", err)
			}
		}},
		"engine stopped": {api.SessionIdleDispositionInterrupted, func(t *testing.T, mgr *Host, st *store.Repositories, id string) {
			testutil.FailErr(t, "begin turn", st.Sessions.SetSessionStatus(t.Context(), id, api.SessionStatusBusy))
			testutil.FailErr(t, "recover turns", mgr.Stops.Recovery.RecoverOrphanedTurns(t.Context()))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			mgr, st := newTestManager(t)
			sess, sessionEvents := observePendingPrompts(t, mgr, st)
			if got := readTurnOutcome(t, st, sess.ID); got != "" {
				t.Fatalf("a chat without a turn states %q", got)
			}
			tc.end(t, mgr, st, sess.ID)
			var published api.SessionIdleDisposition
			for _, event := range sessionEvents() {
				if event.IdleDisposition != "" {
					published = event.IdleDisposition
				}
			}
			if published != tc.want {
				t.Fatalf("idle event states %q, want %q", published, tc.want)
			}
			if got := readTurnOutcome(t, st, sess.ID); got != tc.want {
				t.Errorf("the chat read later states %q, want %q", got, tc.want)
			}
			testutil.FailErr(t, "begin next turn", st.Sessions.SetSessionStatus(t.Context(), sess.ID, api.SessionStatusBusy))
			if got := readTurnOutcome(t, st, sess.ID); got != "" {
				t.Errorf("a running chat still states %q", got)
			}
		})
	}
}
