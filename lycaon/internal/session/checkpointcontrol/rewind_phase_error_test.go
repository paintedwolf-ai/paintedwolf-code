package checkpointcontrol

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

type failingPhaseRewindStore struct {
	Rewind
	phaseErr error
}

func (f failingPhaseRewindStore) SetRewindPhase(context.Context, string, store.RewindStatus, string) error {
	return f.phaseErr
}

type stubSessionsForRewind struct {
	Sessions
	sess *api.Session
}

func (s stubSessionsForRewind) Get(context.Context, string) (*api.Session, error) {
	return s.sess, nil
}

type failingLastMessageTranscript struct {
	Transcript
	err error
}

func (f failingLastMessageTranscript) LastTurnMessageContent(context.Context, string) (string, error) {
	return "", f.err
}

type recordingSessionObserver struct {
	events []api.SessionEvent
}

func (r *recordingSessionObserver) ObserveSession(_ context.Context, ev api.SessionEvent) {
	r.events = append(r.events, ev)
}

func TestResolveOneRewindOperationJoinsSetRewindPhaseError(t *testing.T) {
	t.Parallel()
	phaseBoom := errors.New("set rewind phase failed")
	rewinds := &Rewinds{
		rewindStore: failingPhaseRewindStore{phaseErr: phaseBoom},
		captures:    &Capture{},
	}
	err := rewinds.resolveOneRewindOperation(t.Context(), store.RewindOperation{
		ID:         "op-missing-root",
		ProjectDir: "",
	})
	if !errors.Is(err, phaseBoom) {
		t.Fatalf("resolveOneRewindOperation error = %v, want joined %v", err, phaseBoom)
	}
}

func TestPublishRewoundPublishesWithoutLastMessageWhenReadFails(t *testing.T) {
	t.Parallel()
	obs := &recordingSessionObserver{}
	pub := &events.Publisher{
		Hub:             events.NewMemoryHub(),
		SessionObserver: obs,
	}
	rewinds := &Rewinds{
		sessionStore:    stubSessionsForRewind{sess: &api.Session{ID: "sess-1", ProjectID: "proj-1", Status: api.SessionStatusIdle}},
		transcriptStore: failingLastMessageTranscript{err: errors.New("transcript db closed")},
		rewindStore:     failingPhaseRewindStore{},
		events:          pub,
	}
	rewinds.publishRewound(t.Context(), "sess-1")
	if len(obs.events) != 1 {
		t.Fatalf("publishRewound published %d events after LastTurnMessageContent error; want 1", len(obs.events))
	}
	if obs.events[0].LastMessage != "" {
		t.Fatalf("publishRewound LastMessage = %q; want empty string when preview read fails", obs.events[0].LastMessage)
	}
}
