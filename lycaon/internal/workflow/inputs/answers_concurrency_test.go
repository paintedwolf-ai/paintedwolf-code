package inputs

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type blockingRunsForAnswers struct {
	runstate.RunsRepository
	blockSession string
	entered      chan struct{}
	release      chan struct{}
	runs         map[string][]api.WorkflowRun
	vars         map[string]map[string]any
}

func (b *blockingRunsForAnswers) ListPageBySession(ctx context.Context, sessionID string, _ int, _ []string, _ string) (api.WorkflowRunPage, error) {
	if sessionID == b.blockSession {
		close(b.entered)
		select {
		case <-b.release:
		case <-ctx.Done():
			return api.WorkflowRunPage{}, ctx.Err()
		}
	}
	return api.WorkflowRunPage{Runs: b.runs[sessionID]}, nil
}

func (b *blockingRunsForAnswers) GetScaffoldVars(_ context.Context, runID string) (map[string]any, error) {
	return b.vars[runID], nil
}

type stubTranscriptForAnswers struct {
	Transcript
	cards map[string]bool
}

func (s *stubTranscriptForAnswers) GetMessage(_ context.Context, sessionID, messageID string) (api.Message, error) {
	if s.cards[sessionID+":"+messageID] {
		return api.Message{ID: messageID}, nil
	}
	return api.Message{}, store.ErrMessageNotFound
}

func TestUndeliveredAnswersLocksPerChat(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	runs := &blockingRunsForAnswers{
		blockSession: "chat-a",
		entered:      make(chan struct{}),
		release:      make(chan struct{}),
		runs: map[string][]api.WorkflowRun{
			"chat-a": {},
			"chat-b": {{ID: "run-b", SessionID: "chat-b"}},
		},
		vars: map[string]map[string]any{
			"run-b": {
				runstate.CoordinatorAskVar: map[string]any{
					"id":              "ask-1",
					"run_id":          "run-b",
					"card_message_id": "card-b",
					"prompt":          "Proceed?",
					"response":        "yes",
					"state":           string(runstate.CoordinatorAskAnswered),
					"answer_type":     string(api.AllFeedbackResponseTypeValues()[0]),
					"created_at":      now,
					"answered_at":     now,
				},
			},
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
