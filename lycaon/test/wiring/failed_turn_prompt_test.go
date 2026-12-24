package wiring

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// failingStarter starts a worker, fails the turn that started it while the
// worker still runs, and answers every later request.
type failingStarter struct {
	release         chan struct{}
	started, failed atomic.Bool
	answered        atomic.Int32
}

func (m *failingStarter) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if workercontext.Job(ctx) != "" {
		select {
		case <-m.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &modelcall.Completion{Content: MockWorkerCompletionJSON("complete", "Read main.go.", []string{"main.go read"})}, nil
	}
	switch {
	case len(req.Tools) > 0 && m.started.CompareAndSwap(false, true):
		return &modelcall.Completion{ToolCalls: []wire.ToolCall{{ID: "start", Name: "task", Args: TaskToolArgs("path-explorer", "Read main.go.")}}}, nil
	case len(req.Tools) > 0 && m.failed.CompareAndSwap(false, true):
		return nil, errors.New("fixture provider unavailable")
	}
	m.answered.Add(1)
	return &modelcall.Completion{Content: "Noted."}, nil
}

func (m *failingStarter) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	out, err := m.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	chunks := make(chan modelcall.StreamChunk, 1)
	chunks <- modelcall.StreamChunk{Content: out.Content, ToolCalls: out.ToolCalls, Done: true}
	close(chunks)
	return chunks, nil
}

// A failed turn stops automatic turns, not the person: a worker that finishes
// afterwards waits with its notice, the session is at rest, and the next prompt
// is answered and lets the notice through.
func TestAPromptAfterAFailedTurnIsAnsweredWhileANoticeWaits(t *testing.T) {
	dir, project := t.TempDir(), t.TempDir()
	CleanupBundledRuntime(t, filepath.Join(dir, "config"))
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(project, "main.go"), []byte("package main\n"), 0o600))
	model := &failingStarter{release: make(chan struct{})}
	h := BuildForTestAt(t, dir, WithLLMClient(model))
	h.Start(t)
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, project)
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, t.Context(), sess.ID)
	testutil.FailErr(t, "orient", h.Workflows.Manager.Fanout.RecordBoardOrientReady(t.Context(), sess.ID, "orient"))
	h.SeedProgress(t, t.Context(), sess.ID)

	if _, err := h.Sessions.Manager.Submissions.Prompt(h.OwnerCtx(t, t.Context()), sess.ID, "Read main.go."); err == nil || !model.failed.Load() {
		t.Fatalf("the turn did not fail: %v", err)
	}
	close(model.release)
	nudges := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Nudges
	testutil.WaitFor(t, "the finished worker's notice waits", func() bool { return nudges.HasPendingLoopWakes(sess.ID) })
	WaitForSessionIdleGate(t, h, t.Context(), sess.ID)
	if model.answered.Load() != 0 {
		t.Fatal("a failed turn continued without the person")
	}

	_, err = h.Sessions.Manager.Submissions.Prompt(h.OwnerCtx(t, t.Context()), sess.ID, "Go on.")
	testutil.FailErr(t, "prompt after the failed turn", err)
	if model.answered.Load() == 0 {
		t.Fatal("the prompt reached no model")
	}
	testutil.WaitFor(t, "the notice is delivered", func() bool { return !nudges.HasPendingLoopWakes(sess.ID) })
	WaitForSessionIdleGate(t, h, t.Context(), sess.ID)
}
