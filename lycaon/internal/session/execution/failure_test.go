package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type sliceTurnError []string

func (sliceTurnError) Error() string { return "slice error" }

func TestTurnFailureReportingPreservesUnreportedCauses(t *testing.T) {
	provider := &failure.ProviderEmptyCompletionError{ProviderID: "fixture"}
	cleanup := errors.New("cleanup failed")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	var delivered []error
	mgr := &Journal{}
	mgr.SetFailureSink(func(ctx context.Context, id string, err error) {
		if ctx.Err() != nil || id != "session" {
			t.Errorf("delivery context/id = %v/%q", ctx.Err(), id)
		}
		delivered = append(delivered, err)
	})
	reported := mgr.ReportFailure(canceled, "session", provider)
	if len(delivered) != 1 || !errors.Is(delivered[0], provider) || !errors.Is(reported, provider) {
		t.Fatalf("reported failure lost its cause: delivered=%v returned=%v", delivered, reported)
	}
	cases := []struct {
		name string
		err  error
		want error
	}{
		{"nil", nil, nil},
		{"reported", reported, nil},
		{"wrapped report", fmt.Errorf("submission: %w", reported), nil},
		{"joined reports", errors.Join(reported, reported), nil},
		{"unreported", cleanup, cleanup},
		{"joined cleanup", errors.Join(reported, cleanup), cleanup},
		{"wrapped joined cleanup", fmt.Errorf("drain: %w", errors.Join(reported, cleanup)), cleanup},
		{"nested cleanup", errors.Join(reported, fmt.Errorf("persist: %w", cleanup)), cleanup},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := UnreportedTurnFailure(tc.err)
			if !errors.Is(got, tc.want) {
				t.Fatalf("remaining error = %v, want %v", got, tc.want)
			}
			if got != nil && errors.Is(got, provider) {
				t.Fatal("reported provider failure would be published again")
			}
		})
	}
	if got := UnreportedTurnFailure(fmt.Errorf("uncomparable: %w", sliceTurnError{"failure"})); got == nil {
		t.Fatal("uncomparable error was discarded")
	}
	if got := (&Journal{}).ReportFailure(t.Context(), "session", provider); UnreportedTurnFailure(got) == nil {
		t.Fatal("missing sink marked failure as delivered")
	}
}

func TestStatusPublishIdleWithMessageOverride(t *testing.T) {
	const projectID = "00000000-0000-4000-8000-000000000001"
	sessionStore := storetest.New(t, projectID)
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, projectID)
	testutil.FailErr(t, "create session", err)
	const persistedAnswer = "Persisted assistant closeout answer."
	testutil.FailErr(t, "append assistant message", sessionStore.Transcript.AppendMessages(t.Context(), sess.ID, api.Message{
		ID:      "assistant-1",
		Role:    api.MessageRoleAssistant,
		Content: persistedAnswer,
		Origin:  api.MessageOriginModel,
	}))

	hub := events.NewMemoryHub()
	stream, unsubscribe, err := hub.Subscribe(t.Context(), events.Subscription{Project: projectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe", err)
	defer unsubscribe()

	status := NewStatus(sessionStore.Sessions, sessionStore.Transcript)
	status.SetPublisher(&events.Publisher{Hub: hub})

	readSessionEvent := func(label string) api.SessionEvent {
		t.Helper()
		select {
		case env := <-stream:
			var ev api.SessionEvent
			testutil.FailErr(t, label+" unmarshal SessionEvent", json.Unmarshal(env.Data, &ev))
			return ev
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: timed out waiting for idle event", label)
			return api.SessionEvent{}
		}
	}

	testutil.FailErr(t, "end turn", sessionStore.Sessions.SetSessionIdle(t.Context(), sess.ID, api.SessionIdleDispositionCompleted))
	status.PublishIdle(t.Context(), sess.ID)
	fallbackEv := readSessionEvent("PublishIdle")
	if fallbackEv.ID != sess.ID || fallbackEv.Status != api.SessionStatusIdle || fallbackEv.IdleDisposition != api.SessionIdleDispositionCompleted {
		t.Fatalf("PublishIdle event = %+v, want idle/completed for %s", fallbackEv, sess.ID)
	}
	if fallbackEv.LastMessage != persistedAnswer {
		t.Fatalf("PublishIdle LastMessage = %q, want persisted answer %q", fallbackEv.LastMessage, persistedAnswer)
	}

	const override = "Workflow phase plan is waiting on open gate(s): test (WORKFLOW_GATES_OPEN_BEFORE_CLOSEOUT)."
	status.PublishIdleWithMessage(t.Context(), sess.ID, "  "+override+"  ")
	overrideEv := readSessionEvent("PublishIdleWithMessage")
	if overrideEv.ID != sess.ID || overrideEv.Status != api.SessionStatusIdle || overrideEv.IdleDisposition != api.SessionIdleDispositionCompleted {
		t.Fatalf("PublishIdleWithMessage event = %+v, want idle/completed for %s", overrideEv, sess.ID)
	}
	if overrideEv.LastMessage != override {
		t.Fatalf("PublishIdleWithMessage LastMessage = %q, want %q", overrideEv.LastMessage, override)
	}
}
