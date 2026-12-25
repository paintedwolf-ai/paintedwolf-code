package wiring

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// spendingReads fails one chosen read of what a chat has spent.
type spendingReads struct {
	count, failing atomic.Int64
	known          atomic.Bool
}

func (r *spendingReads) lookup(context.Context, string) (cost.RunSpend, error) {
	fails := r.count.Add(1) == r.failing.Load()
	r.known.Store(!fails)
	if fails {
		return cost.RunSpend{}, cost.UnreadSpending(errUnreadable)
	}
	return cost.RunSpend{}, nil
}

// unlimitedCallLLM counts the calls that start while spending is not known.
type unlimitedCallLLM struct {
	*scriptedTurnLLM
	reads   *spendingReads
	unknown atomic.Int64
}

func (m *unlimitedCallLLM) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if m.reads.count.Load() > 0 && !m.reads.known.Load() {
		m.unknown.Add(1)
	}
	return m.scriptedTurnLLM.Complete(ctx, req)
}

func (m *unlimitedCallLLM) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	if m.reads.count.Load() > 0 && !m.reads.known.Load() {
		m.unknown.Add(1)
	}
	return m.scriptedTurnLLM.Stream(ctx, req)
}

// Whichever read of the spending fails, no model call follows until spending
// was read again, nothing the chat was given is lost, and the next wake goes on.
func TestNoModelCallFollowsAnUnreadSpendingLimit(t *testing.T) {
	for _, origin := range []string{"person", "host"} {
		t.Run(origin, func(t *testing.T) {
			held := 0
			for failing := int64(1); ; failing++ {
				reached, wasHeld := runWithUnreadSpending(t, origin, failing)
				if !reached {
					break
				}
				if wasHeld {
					held++
				}
			}
			if held < 2 {
				t.Fatalf("held turns = %d, want one before the turn's first call and one inside the turn", held)
			}
		})
	}
}

func runWithUnreadSpending(t *testing.T, origin string, failing int64) (reached, wasHeld bool) {
	t.Helper()
	reads := &spendingReads{}
	script := &unlimitedCallLLM{reads: reads, scriptedTurnLLM: &scriptedTurnLLM{steps: []scriptedTurnStep{{calls: func(modelcall.CompletionRequest) []api.ToolCall {
		return []api.ToolCall{{ID: "call-read", Name: "read", Args: map[string]any{"paths": []any{"README.md"}}}}
	}}}}}
	h := BuildForTest(t, WithLLMClient(script))
	ctx := h.OwnerCtx(t, t.Context())
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, h.ProjectDir(t, fmt.Sprintf("spending-%s-%d", origin, failing)))
	testutil.FailErr(t, "create session", err)
	host := h.Sessions.Manager
	host.Runner.Spend.SetRunSpendLookup(reads.lookup)
	reads.failing.Store(failing)

	const request = "Read the project notes."
	var result *promptresult.Result
	if origin == "person" {
		result, err = host.Submissions.Prompt(ctx, sess.ID, request)
	} else {
		result, err = host.Submissions.LoopWake(ctx, sess.ID)
	}
	testutil.FailErr(t, fmt.Sprintf("turn with failed read %d", failing), err)
	reached = reads.count.Load() >= failing
	if script.unknown.Load() != 0 {
		t.Fatalf("read %d failed and %d model calls followed", failing, script.unknown.Load())
	}
	if !result.IsCloseoutBlocked() {
		return reached, false
	}

	code := string(api.NoticeCodeSpendingUnreadable)
	if result.CloseoutBlocked.Code != code || result.CloseoutBlocked.Notice == "" || result.Unread == nil {
		t.Fatalf("held turn = %+v", result)
	}
	if status, err := h.Store.Turns.LatestTurnStatus(ctx, sess.ID); err != nil || status != store.TurnStatusComplete {
		t.Fatalf("held turn is recorded as %s, %v", status, err)
	}
	calls := len(script.snapshotRequests())
	_, err = host.Submissions.LoopWake(ctx, sess.ID)
	testutil.FailErr(t, "run next wake", err)
	if len(script.snapshotRequests()) == calls {
		t.Fatal("the next wake called no model")
	}
	msgs, err := h.Store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read transcript", err)
	notices, requests := 0, 0
	for _, msg := range msgs {
		if msg.HostSignalID == code {
			notices++
		}
		if msg.Role == api.MessageRoleUser && msg.Content == request {
			requests++
		}
	}
	if notices != 1 || (origin == "person") != (requests == 1) {
		t.Fatalf("notices = %d, copies of the request = %d", notices, requests)
	}
	return reached, true
}
