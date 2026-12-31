package turnadmission

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/store"
)

// A pass that starts while wait is blocked holds wait until it finishes too.
func TestRoundEndDrainWaitCoversPassStartedDuringWait(t *testing.T) {
	var drains roundEndDrains
	_, first := drains.start(context.Background(), "s1")
	waited := make(chan struct{})
	go func() {
		drains.wait(context.Background())
		close(waited)
	}()
	_, second := drains.start(context.Background(), "s2")
	drains.finish("s1", first)
	select {
	case <-waited:
		t.Fatal("wait returned while the second pass was still running")
	default:
	}
	drains.finish("s2", second)
	<-waited
}

func TestRoundEndDrainWaitCancelsPassesWhenContextEnds(t *testing.T) {
	var drains roundEndDrains
	passCtx, work := drains.start(context.Background(), "s1")
	go func() {
		<-passCtx.Done()
		drains.finish("s1", work)
	}()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	drains.wait(ctx)
	if passCtx.Err() == nil {
		t.Fatal("wait returned without canceling the running pass")
	}
}

// A save that waits for the chat starts after the prompts that waited longer.
func TestEndOfARoundIsReportedAfterItsQueuedPrompts(t *testing.T) {
	var steps []string
	chat := chatWithQueuedPrompt{dispatch: func() { steps = append(steps, "dispatch") }}
	service := &Service{Gate: lifecycle.New(nil), Turns: &recordingTurns{}, Submissions: chat, sessionStore: chat, submissionStore: chat}
	service.SetPromotion(func(context.Context, string) { steps = append(steps, "report") })
	service.RoundEnd(t.Context(), "session")
	service.roundEndDrains.wait(t.Context())
	if want := []string{"dispatch", "report"}; !slices.Equal(steps, want) {
		t.Fatalf("steps = %v want %v", steps, want)
	}
}

func TestRoundEndReportsWithoutDispatchOnUnreadableQueue(t *testing.T) {
	var steps []string
	chat := chatWithQueuedPrompt{
		dispatch: func() { steps = append(steps, "dispatch") },
		readErr:  errors.New("incomplete prompt list"),
	}
	service := &Service{Gate: lifecycle.New(nil), Turns: &recordingTurns{}, Submissions: chat, sessionStore: chat, submissionStore: chat}
	service.SetPromotion(func(_ context.Context, projectID string) { steps = append(steps, projectID) })
	service.RoundEnd(t.Context(), "session")
	service.roundEndDrains.wait(t.Context())
	if !slices.Equal(steps, []string{"project"}) || service.roundEndDrains.epoch() != 0 {
		t.Fatalf("steps = %v, want only the project's round end", steps)
	}
}

type chatWithQueuedPrompt struct {
	oneSession
	dispatch func()
	readErr  error
}

func (c chatWithQueuedPrompt) ListQueuedUserPromptSubmissions(context.Context, string) ([]store.PromptSubmission, error) {
	return []store.PromptSubmission{{}}, c.readErr
}

func (c chatWithQueuedPrompt) DrainPromptSubmissions(context.Context, string) error {
	c.dispatch()
	return nil
}
