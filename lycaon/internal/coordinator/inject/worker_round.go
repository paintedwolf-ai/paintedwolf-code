package inject

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerRoundFrame is a worker's running round as each of its requests shows
// it: the charter and the round's instructions stay put after their
// delivery and through compaction, until the round delivers.
type WorkerRoundFrame struct {
	Ordinal      int64
	Charter      api.WorkerTaskCharter
	Instructions []WorkerMessageLine
	// Workspace and PriorChange describe a later round's starting point.
	Workspace   string
	PriorChange string
	// EarlierResults are the worker's settled results, oldest first.
	EarlierResults []string
}

// RenderWorkerCharter renders one worker charter through the pack's
// worker-charter template.
func RenderWorkerCharter(ctx context.Context, renderer *prompts.InjectRenderer, charter api.WorkerTaskCharter) (string, error) {
	rows := spawn.CharterRows(charter)
	if renderer == nil || len(rows) == 0 {
		return "", nil
	}
	rendered, err := renderer.Render(ctx, "worker-charter", map[string]any{"charter": rows})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(rendered), nil
}

// RenderWorkerRoundBlock renders host framing for the round and, as a
// separate part, the charter and instructions the coordinator wrote.
func RenderWorkerRoundBlock(ctx context.Context, renderer *prompts.InjectRenderer, sessionID string, frame WorkerRoundFrame) WorkerMessagesBlock {
	if renderer == nil {
		return WorkerMessagesBlock{}
	}
	brief, err := RenderWorkerCharter(ctx, renderer, frame.Charter)
	if err != nil {
		return WorkerMessagesBlock{}
	}
	if brief == "" && len(frame.Instructions) == 0 {
		return WorkerMessagesBlock{}
	}
	header, err := anchor.RenderInform(ctx, anchor.InjectWorkerRound, anchor.MatchContext{Surface: "worker", SessionID: sessionID}, renderer, map[string]any{
		"round": frame.Ordinal, "has_brief": brief != "", "instruction_count": len(frame.Instructions),
		"workspace": frame.Workspace, "prior_change": frame.PriorChange, "earlier_results": frame.EarlierResults,
	})
	if err != nil || strings.TrimSpace(header) == "" {
		return WorkerMessagesBlock{}
	}
	var data []string
	if brief != "" {
		data = append(data, "Brief:\n"+brief)
	}
	if len(frame.Instructions) > 0 {
		data = append(data, "Instructions this round:\n"+workerMessageData(frame.Instructions, false))
	}
	return WorkerMessagesBlock{Header: strings.TrimSpace(header), Messages: strings.Join(data, "\n\n")}
}
