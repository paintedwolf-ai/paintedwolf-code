package llmtest

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestKickDrivenMockDispatchesByKickID(t *testing.T) {
	called := map[string]bool{}
	mock := NewKickDrivenMock(KickDrivenConfig{
		OnPhaseAdvanced: func(_ context.Context, _ Snapshot) modelcall.Completion {
			called[string(anchor.PhaseAdvanced)] = true
			return modelcall.Completion{Content: "ack-phase-advanced"}
		},
		OnLegFinished: func(_ context.Context, _ Snapshot) modelcall.Completion {
			called[string(anchor.LegFinished)] = true
			return modelcall.Completion{Content: "ack-leg"}
		},
		OnWorkerTaskFinished: func(_ context.Context, _ Snapshot) modelcall.Completion {
			called[string(anchor.WorkerTaskFinished)] = true
			return modelcall.Completion{Content: "ack-worker"}
		},
		OnGateBlocked: func(_ context.Context, _ Snapshot) modelcall.Completion {
			called[string(anchor.GateBlocked)] = true
			return modelcall.Completion{Content: "ack-gate"}
		},
		OnFeedbackPending: func(_ context.Context, _ Snapshot) modelcall.Completion {
			called[string(anchor.FeedbackPending)] = true
			return modelcall.Completion{Content: "ack-feedback"}
		},
		OnComposeDone: func(_ context.Context, _ Snapshot) modelcall.Completion {
			called[string(anchor.ComposeDone)] = true
			return modelcall.Completion{Content: "ack-compose"}
		},
		Fallback: func(_ context.Context, _ Snapshot) modelcall.Completion {
			called["fallback"] = true
			return modelcall.Completion{Content: "fallback"}
		},
	})

	cases := []struct {
		name string
		msg  api.Message
		want string
	}{
		{
			name: "phase-advanced",
			msg:  api.Message{Role: api.MessageRoleUser, Kind: api.MessageKindHostKick, HostSignalID: anchor.PhaseAdvanced.String(), Content: "arbitrary body"},
			want: string(anchor.PhaseAdvanced),
		},
		{
			name: "leg-finished",
			msg:  api.Message{Role: api.MessageRoleUser, Kind: api.MessageKindHostKick, HostSignalID: anchor.LegFinished.String(), Content: "arbitrary body"},
			want: string(anchor.LegFinished),
		},
		{
			name: "worker-task-finished",
			msg:  api.Message{Role: api.MessageRoleUser, Kind: api.MessageKindHostKick, HostSignalID: anchor.WorkerTaskFinished.String(), Content: "arbitrary body"},
			want: string(anchor.WorkerTaskFinished),
		},
		{
			name: "gate-blocked",
			msg:  api.Message{Role: api.MessageRoleUser, Kind: api.MessageKindHostKick, HostSignalID: anchor.GateBlocked.String(), Content: "arbitrary body"},
			want: string(anchor.GateBlocked),
		},
		{
			name: "feedback-pending",
			msg:  api.Message{Role: api.MessageRoleUser, Kind: api.MessageKindHostKick, HostSignalID: anchor.FeedbackPending.String(), Content: "arbitrary body"},
			want: string(anchor.FeedbackPending),
		},
		{
			name: "compose-done",
			msg:  api.Message{Role: api.MessageRoleUser, Kind: api.MessageKindHostKick, HostSignalID: anchor.ComposeDone.String(), Content: "arbitrary body"},
			want: string(anchor.ComposeDone),
		},
		{
			name: "unhandled-kick-uses-fallback",
			msg:  api.Message{Role: api.MessageRoleUser, Kind: api.MessageKindHostKick, HostSignalID: anchor.ScanFinished.String(), Content: "arbitrary body"},
			want: "fallback",
		},
		{
			name: "unknown-kick-uses-fallback",
			msg:  api.Message{Role: api.MessageRoleUser, Kind: api.MessageKindHostKick, HostSignalID: "unknown.kick", Content: "arbitrary body"},
			want: "fallback",
		},
		{
			name: "prose-without-kick-metadata-uses-fallback",
			msg:  api.Message{Role: api.MessageRoleUser, Content: "Phase advanced — plain user text without host kick metadata"},
			want: "fallback",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, err := mock.Complete(context.Background(), modelcall.CompletionRequest{
				Messages: []api.Message{c.msg},
			})
			testutil.FailErr(t, "Complete", err)
			if !called[c.want] {
				t.Fatalf("handler %q not called for %s (out=%+v)", c.want, c.name, out)
			}
			called[c.want] = false // reset for next iteration
		})
	}
}

func TestKickDrivenMockPicksUpWorkerSummary(t *testing.T) {
	// Worker content comes from the latest typed summary.
	var sawSummary string
	mock := NewKickDrivenMock(KickDrivenConfig{
		OnWorkerTaskFinished: func(_ context.Context, snap Snapshot) modelcall.Completion {
			sawSummary = snap.LastWorkerSummary
			return modelcall.Completion{Content: "ok"}
		},
	})

	req := modelcall.CompletionRequest{Messages: []api.Message{
		{Role: api.MessageRoleAssistant, Content: "<worker-summary>did the thing</worker-summary>",
			WorkerSummary: &api.WorkerSummaryMeta{WorkerID: "j1", Status: "complete"}},
		{Role: api.MessageRoleUser, Kind: api.MessageKindHostKick, HostSignalID: anchor.WorkerTaskFinished.String(), Content: "kick body"},
	}}
	_, err := mock.Complete(context.Background(), req)
	testutil.FailErr(t, "Complete", err)

	if !strings.Contains(sawSummary, "did the thing") {
		t.Fatalf("OnWorkerTaskFinished did not see the worker summary; got %q", sawSummary)
	}
}

func TestKickDrivenMockStreamingReturnsContentAndToolCalls(t *testing.T) {
	mock := NewKickDrivenMock(KickDrivenConfig{
		OnPhaseAdvanced: func(_ context.Context, _ Snapshot) modelcall.Completion {
			return modelcall.Completion{
				ToolCalls: []api.ToolCall{{ID: "t1", Name: "task", Args: map[string]any{"agent_type": "implementer"}}},
			}
		},
	})
	ch, err := mock.Stream(context.Background(), modelcall.CompletionRequest{
		Messages: []api.Message{{Role: api.MessageRoleUser, Kind: api.MessageKindHostKick, HostSignalID: anchor.PhaseAdvanced.String(), Content: "kick body"}},
	})
	testutil.FailErr(t, "Stream", err)
	var got modelcall.StreamChunk
	for chunk := range ch {
		got = chunk
	}
	if len(got.ToolCalls) != 1 || got.ToolCalls[0].Name != "task" {
		t.Fatalf("stream final chunk = %+v want task tool call", got)
	}
}

func TestKickDrivenSnapshotKeepsNewestTypedOutcomeIdentity(t *testing.T) {
	snapshot := buildSnapshot([]api.Message{
		{Content: "older", WorkerSummary: &api.WorkerSummaryMeta{WorkerID: "old"}},
		{WorkerSummary: &api.WorkerSummaryMeta{WorkerID: "new"}},
		{Role: api.MessageRoleUser, Content: "[host:loop-wake]"},
	})
	if snapshot.LastWorkerJobID != "new" || snapshot.LastWorkerSummary != "" {
		t.Fatalf("newest typed outcome lost its identity: %+v", snapshot)
	}
	plain := buildSnapshot([]api.Message{{Role: api.MessageRoleAssistant, Content: "Worker task finished: new"}})
	if plain.LastWorkerJobID != "" {
		t.Fatalf("prose invented worker identity: %+v", plain)
	}
}
