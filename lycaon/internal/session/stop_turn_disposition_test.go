package session

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type stoppedStream struct {
	modelcall.LLMClient
	entered chan struct{}
}

func (s stoppedStream) Stream(ctx context.Context, _ modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	close(s.entered)
	<-ctx.Done()
	return nil, context.Cause(ctx)
}

func TestStopInterruptsStreamingTurnWithUserAttribution(t *testing.T) {
	ctx := t.Context()
	mgr, st := newTestManager(t)
	client := stoppedStream{LLMClient: mgr.Coordinator.Model.LLM, entered: make(chan struct{})}
	mgr.Coordinator.Model.LLM = client
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create stopped chat", err)
	var failures atomic.Int64
	mgr.Runner.Turns.SetFailureSink(func(context.Context, string, error) { failures.Add(1) })
	done := make(chan error, 1)
	go func() { _, err := mgr.Submissions.Prompt(ctx, sess.ID, "Review the project."); done <- err }()
	select {
	case <-client.entered:
	case err := <-done:
		t.Fatalf("prompt ended before stream: %v", err)
	}
	testutil.FailErr(t, "stop streaming turn", mgr.Stops.Abort(ctx, sess.ID, "user stopped"))
	if err := <-done; !errors.Is(err, lifecycle.ErrStopping) {
		t.Fatalf("stopped prompt returned %v", err)
	}
	status, err := st.Turns.LatestTurnStatus(ctx, sess.ID)
	testutil.FailErr(t, "read turn journal", err)
	var message string
	testutil.FailErr(t, "read persisted interruption attribution", st.DB().QueryRowContext(ctx, "SELECT error FROM turns WHERE session_id=?", sess.ID).Scan(&message))
	if failures.Load() != 0 || !strings.Contains(message, "user") {
		t.Fatalf("failure reports=%d journal reason=%s", failures.Load(), message)
	}
	turns := mgr.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Turns.Snapshot()
	if status != store.TurnStatusInterrupted || len(turns) != 1 || turns[0].Outcome != api.TurnOutcomeKindCanceled || turns[0].CanceledBy != api.TurnCancellationSourceUser {
		t.Fatalf("journal=%s outcomes=%+v", status, turns)
	}
}
