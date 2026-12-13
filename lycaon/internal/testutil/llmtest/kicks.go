package llmtest

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/pkg/api"
)

// KickDrivenMock selects responses from the latest host kick.
type KickDrivenMock struct {
	cfg KickDrivenConfig
}

// KickDrivenConfig maps detected kicks to handlers; unhandled kicks use Fallback.
type KickDrivenConfig struct {
	OnPhaseAdvanced      KickHandler
	OnLegFinished        KickHandler
	OnWorkerTaskFinished KickHandler
	OnGateBlocked        KickHandler
	OnFeedbackPending    KickHandler
	OnComposeDone        KickHandler
	// Nil returns an empty completion.
	Fallback KickHandler
}

// KickHandler is a per-kick response builder.
type KickHandler func(ctx context.Context, snap Snapshot) modelcall.Completion

// Snapshot is the kick-driven prompt context provided to a handler.
type Snapshot struct {
	// Host wakes can be the latest user-role message.
	LastUserMessage string
	// Empty when the prompt contains no worker summary.
	LastWorkerSummary string
	// Durable identity lets fixtures consume each worker outcome once across wake types.
	LastWorkerJobID string
	// KickID identifies the latest host kick from structured message metadata.
	KickID anchor.ID
}

// NewKickDrivenMock builds a kick-driven mock client.
func NewKickDrivenMock(cfg KickDrivenConfig) *KickDrivenMock {
	return &KickDrivenMock{cfg: cfg}
}

// Complete dispatches to the configured handler for the detected kick.
func (m *KickDrivenMock) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	snap := buildSnapshot(req.Messages)
	handler := m.selectHandler(snap.KickID)
	if handler == nil {
		return &modelcall.Completion{}, nil
	}
	out := handler(ctx, snap)
	return &out, nil
}

// Stream emits one terminal chunk.
func (m *KickDrivenMock) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	ch := make(chan modelcall.StreamChunk)
	go func() {
		defer close(ch)
		completion, err := m.Complete(ctx, req)
		if err != nil || completion == nil {
			modelcall.SendChunk(ctx, ch, modelcall.StreamChunk{Done: true})
			return
		}
		if len(completion.ToolCalls) > 0 {
			modelcall.SendChunk(ctx, ch, modelcall.StreamChunk{ToolCalls: completion.ToolCalls, Done: true})
			return
		}
		modelcall.SendChunk(ctx, ch, modelcall.StreamChunk{Content: completion.Content, Done: true})
	}()
	return ch, nil
}

func (m *KickDrivenMock) selectHandler(kickID anchor.ID) KickHandler {
	switch kickID {
	case anchor.PhaseAdvanced:
		if m.cfg.OnPhaseAdvanced != nil {
			return m.cfg.OnPhaseAdvanced
		}
	case anchor.LegFinished:
		if m.cfg.OnLegFinished != nil {
			return m.cfg.OnLegFinished
		}
	case anchor.WorkerTaskFinished:
		if m.cfg.OnWorkerTaskFinished != nil {
			return m.cfg.OnWorkerTaskFinished
		}
	case anchor.GateBlocked:
		if m.cfg.OnGateBlocked != nil {
			return m.cfg.OnGateBlocked
		}
	case anchor.FeedbackPending:
		if m.cfg.OnFeedbackPending != nil {
			return m.cfg.OnFeedbackPending
		}
	case anchor.ComposeDone:
		if m.cfg.OnComposeDone != nil {
			return m.cfg.OnComposeDone
		}
	}
	return m.cfg.Fallback
}

// The snapshot retains the latest summary, user message, and structured host kick.
func buildSnapshot(messages []api.Message) Snapshot {
	snap := Snapshot{}
	for i := len(messages) - 1; i >= 0; i-- {
		msg := messages[i]
		if snap.LastWorkerJobID == "" && msg.WorkerSummary != nil {
			snap.LastWorkerSummary = msg.Content
			snap.LastWorkerJobID = msg.WorkerSummary.WorkerID
		}
		if snap.LastUserMessage == "" && msg.Role == api.MessageRoleUser {
			snap.LastUserMessage = msg.Content
		}
		if snap.KickID == "" && msg.Kind == api.MessageKindHostKick && msg.HostSignalID != "" {
			snap.KickID = anchor.ID(strings.TrimSpace(msg.HostSignalID))
		}
		if snap.KickID != "" && snap.LastWorkerJobID != "" && snap.LastUserMessage != "" {
			break
		}
	}
	return snap
}
