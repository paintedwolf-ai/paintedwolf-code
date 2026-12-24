package wiring

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// startingModel tries to start a worker once in every turn and records whether
// the request it answered named the rule that would refuse it.
type startingModel struct {
	mu    sync.Mutex
	fail  bool
	calls map[string]bool
}

func (m *startingModel) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if workercontext.Job(ctx) != "" {
		return &modelcall.Completion{Content: MockWorkerCompletionJSON("complete", "Read main.go.", []string{"main.go read"})}, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	last := req.Messages[len(req.Messages)-1]
	for i := len(req.Messages) - 1; i >= 0 && last.Role == wire.MessageRoleSystem; i-- {
		last = req.Messages[i]
	}
	if len(req.Tools) == 0 || last.Role != wire.MessageRoleUser || last.Kind == wire.MessageKindHostKick {
		return &modelcall.Completion{Content: "Noted."}, nil
	}
	if m.fail {
		m.fail = false
		return nil, errors.New("fixture provider unavailable")
	}
	id := "start-" + uuid.NewString()
	m.calls[id] = slices.ContainsFunc(req.Messages, func(msg wire.Message) bool {
		return msg.Role == wire.MessageRoleSystem && strings.Contains(msg.Content, "records:coordination")
	})
	return &modelcall.Completion{ToolCalls: []wire.ToolCall{{ID: id, Name: "task", Args: TaskToolArgs("path-explorer", "Read main.go.")}}}, nil
}

func (m *startingModel) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	out, err := m.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	chunks := make(chan modelcall.StreamChunk, 1)
	chunks <- modelcall.StreamChunk{Content: out.Content, ToolCalls: out.ToolCalls, Done: true}
	close(chunks)
	return chunks, nil
}

// A coordinator's request names the rule that denies coordination records
// exactly when starting a worker is refused by it at that moment, whatever
// happened to the session or the rule before.
func TestARequestNamesTheCoordinationRuleExactlyWhileItRefuses(t *testing.T) {
	dir, project := t.TempDir(), t.TempDir()
	CleanupBundledRuntime(t, filepath.Join(dir, "config"))
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(project, "main.go"), []byte("package main\n"), 0o600))
	overlay := filepath.Join(project, settingsoverlay.DirName())
	testutil.FailErr(t, "create project overlay", os.MkdirAll(overlay, 0o700))
	setRule := func(t *testing.T, denied bool) {
		t.Helper()
		body := "rules: []\n"
		if denied {
			body = "rules:\n  - category: records\n    pattern: coordination\n    effect: deny\n"
		}
		testutil.FailErr(t, "write approval rules", os.WriteFile(filepath.Join(overlay, "approvals.yaml"), []byte(body), 0o600))
	}

	model := &startingModel{calls: map[string]bool{}}
	var sessionID string
	boot := func(t *testing.T) *Harness {
		h := BuildForTestAt(t, dir, WithLLMClient(model))
		h.Start(t)
		if sessionID == "" {
			sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, project)
			testutil.FailErr(t, "create session", err)
			sessionID = sess.ID
			AttachDefaultAmbient(t, h, t.Context(), sessionID)
			testutil.FailErr(t, "orient", h.Workflows.Manager.Fanout.RecordBoardOrientReady(t.Context(), sessionID, "orient"))
		}
		return h
	}
	// turn runs one turn and holds what its request said to what its call got.
	turn := func(t *testing.T, h *Harness, denied bool) {
		t.Helper()
		// A start needs a plan, and a rewind takes the plan back.
		h.SeedProgress(t, t.Context(), sessionID)
		// What a finished worker caused after the turn before is not of this turn.
		clear(model.calls)
		_, err := h.Sessions.Manager.Submissions.Prompt(h.OwnerCtx(t, t.Context()), sessionID, "Read main.go.")
		testutil.FailErr(t, "run a turn", err)
		testutil.WaitFor(t, "every started worker finishes", func() bool {
			jobs, err := h.Workers.Tasks.ListBySession(t.Context(), "", sessionID, wire.WorkerStatusPending, wire.WorkerStatusRunning, wire.WorkerStatusWaiting)
			testutil.FailErr(t, "list workers", err)
			return len(jobs) == 0
		})
		WaitForSessionIdleGate(t, h, t.Context(), sessionID)
		messages, err := h.Store.Transcript.GetMessages(t.Context(), sessionID)
		testutil.FailErr(t, "read transcript", err)
		if len(model.calls) == 0 {
			t.Fatal("the turn tried to start no worker")
		}
		for _, msg := range messages {
			if msg.ToolResult == nil {
				continue
			}
			named, ours := model.calls[msg.ToolResult.ToolCallID]
			if !ours {
				continue
			}
			refused := slices.Contains(msg.ToolResult.Codes, policycode.CoordinationRecordsDenied.String())
			if named != refused {
				t.Errorf("call %s: request names the rule = %v, call refused = %v", msg.ToolResult.ToolCallID, named, refused)
			}
			delete(model.calls, msg.ToolResult.ToolCallID)
			if refused != denied || !denied && len(msg.ToolResult.Codes) > 0 {
				t.Errorf("call %s: got %v with the rule set to %v", msg.ToolResult.ToolCallID, msg.ToolResult.Codes, denied)
			}
		}
		if len(model.calls) != 0 {
			t.Fatalf("%d calls have no result", len(model.calls))
		}
	}

	t.Run("one process", func(t *testing.T) {
		h := boot(t)
		setRule(t, false)
		turn(t, h, false)
		setRule(t, true)
		turn(t, h, true)
		turn(t, h, true)

		model.fail = true
		_, _ = h.Sessions.Manager.Submissions.Prompt(h.OwnerCtx(t, t.Context()), sessionID, "Read main.go.")
		WaitForSessionIdleGate(t, h, t.Context(), sessionID)
		turn(t, h, true)

		messages, err := h.Store.Transcript.GetMessages(t.Context(), sessionID)
		testutil.FailErr(t, "read transcript", err)
		anchors := visibleUserMessageIDs(t, messages)
		last := anchors[len(anchors)-1]
		_, err = h.Sessions.Manager.Chats.Rewinds.RewindToPrompt(h.OwnerCtx(t, t.Context()), uuid.NewString(), sessionID, last,
			rewindDigest(t, h.Sessions.Manager, t.Context(), sessionID, last))
		testutil.FailErr(t, "rewind the last turn", err)
		turn(t, h, true)

		setRule(t, false)
		turn(t, h, false)
		setRule(t, true)
	})
	t.Run("restarted", func(t *testing.T) {
		h := boot(t)
		turn(t, h, true)
		setRule(t, false)
		turn(t, h, false)
	})
}
