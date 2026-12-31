package inputs

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type blockingRunsForAnswers struct {
	persistence.Store
	blockSession string
	entered      chan struct{}
	release      chan struct{}
	runs         map[string][]api.WorkflowRun
	vars         map[string]map[string]any
}

func (b *blockingRunsForAnswers) ListPageBySession(ctx context.Context, sessionID string, _ int, _ []api.WorkflowRunStatus, _ string) (persistence.RunPage, error) {
	if sessionID == b.blockSession {
		close(b.entered)
		select {
		case <-b.release:
		case <-ctx.Done():
			return persistence.RunPage{}, ctx.Err()
		}
	}
	return persistence.RunPage{Runs: b.runs[sessionID]}, nil
}

func (b *blockingRunsForAnswers) GetScaffoldVars(_ context.Context, runID string) (map[string]any, error) {
	return b.vars[runID], nil
}

type stubTranscriptForAnswers struct {
	TranscriptStore
	cards map[string]bool
}

func (s *stubTranscriptForAnswers) GetMessage(_ context.Context, sessionID, messageID string) (*api.Message, error) {
	if s.cards[sessionID+":"+messageID] {
		return &api.Message{ID: messageID}, nil
	}
	return nil, store.ErrMessageNotFound
}

func TestUndeliveredAnswersLocksPerChat(t *testing.T) {
	now := time.Now().UTC()
	ask := runstate.CoordinatorAsk{
		ID:            "ask-1",
		RunID:         "run-b",
		CardMessageID: "card-b",
		Prompt:        "Proceed?",
		Response:      "yes",
		Status:        runstate.CoordinatorAskAnswered,
		CreatedAt:     now,
		AnsweredAt:    &now,
	}
	raw, err := json.Marshal([]runstate.CoordinatorAsk{ask})
	if err != nil {
		t.Fatalf("marshal ask: %v", err)
	}
	var asksAny []any
	if err := json.Unmarshal(raw, &asksAny); err != nil {
		t.Fatalf("unmarshal asks: %v", err)
	}

	runs := &blockingRunsForAnswers{
		blockSession: "chat-a",
		entered:      make(chan struct{}),
		release:      make(chan struct{}),
		runs: map[string][]api.WorkflowRun{
			"chat-a": {},
			"chat-b": {{ID: "run-b", SessionID: "chat-b"}},
		},
		vars: map[string]map[string]any{
			"run-b": {runstate.CoordinatorAsksVarKey: asksAny},
		},
	}
	asks := &Asks{
		Runs:            runs,
		Cards:           &Cards{},
		TranscriptStore: &stubTranscriptForAnswers{cards: map[string]bool{"chat-b:card-b": true}},
	}

	doneA := make(chan error, 1)
	go func() {
		_, err := asks.UndeliveredAnswers(t.Context(), "chat-a")
		doneA <- err
	}()
	<-runs.entered

	msgsB, err := asks.UndeliveredAnswers(t.Context(), "chat-b")
	if err != nil {
		t.Fatalf("chat-b UndeliveredAnswers: %v", err)
	}
	if len(msgsB) != 1 {
		t.Fatalf("chat-b messages = %d, want 1", len(msgsB))
	}

	close(runs.release)
	if err := <-doneA; err != nil {
		t.Fatalf("chat-a UndeliveredAnswers: %v", err)
	}
}
