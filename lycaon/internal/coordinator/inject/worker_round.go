package inject

import (
	"context"
	"fmt"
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

// RenderWorkerCharter bounds and renders one worker charter through the pack's
// worker-charter template.
func RenderWorkerCharter(ctx context.Context, renderer *prompts.InjectRenderer, charter api.WorkerTaskCharter) (string, error) {
	bounded, _ := boundWorkerCharter(charter)
	rows := spawn.CharterRows(bounded)
	if len(rows) == 0 {
		return "", nil
	}
	if renderer == nil {
		return "", fmt.Errorf("worker charter inject renderer not configured")
	}
	rendered, err := renderer.Render(ctx, "worker-charter", map[string]any{"charter": rows})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(rendered), nil
}

// RenderWorkerRoundBlock renders host framing for the round and, as a
// separate part, the charter and instructions the coordinator wrote.
func RenderWorkerRoundBlock(ctx context.Context, renderer *prompts.InjectRenderer, sessionID string, frame WorkerRoundFrame) (WorkerMessagesBlock, error) {
	bounded, elisions := boundWorkerCharter(frame.Charter)
	rows := spawn.CharterRows(bounded)
	if len(rows) == 0 && len(frame.Instructions) == 0 {
		return WorkerMessagesBlock{}, nil
	}
	if renderer == nil {
		return WorkerMessagesBlock{}, fmt.Errorf("worker round inject renderer not configured")
	}
	brief := ""
	if len(rows) > 0 {
		rendered, err := renderer.Render(ctx, "worker-charter", map[string]any{"charter": rows})
		if err != nil {
			return WorkerMessagesBlock{}, fmt.Errorf("render worker round charter: %w", err)
		}
		brief = strings.TrimSpace(rendered)
	}
	header, err := anchor.RenderInform(ctx, anchor.InjectWorkerRound, anchor.MatchContext{Surface: "worker", SessionID: sessionID}, renderer, map[string]any{
		"round": frame.Ordinal, "has_brief": brief != "", "instruction_count": len(frame.Instructions),
		"workspace": frame.Workspace, "prior_change": frame.PriorChange, "earlier_results": frame.EarlierResults,
		"elisions": cutListRows(elisions),
	})
	if err != nil {
		return WorkerMessagesBlock{}, fmt.Errorf("render worker round header: %w", err)
	}
	header = strings.TrimSpace(header)
	if header == "" {
		return WorkerMessagesBlock{}, fmt.Errorf("worker round header rendered empty")
	}
	var data []string
	if brief != "" {
		data = append(data, "Brief:\n"+brief)
	}
	if len(frame.Instructions) > 0 {
		data = append(data, "Instructions this round:\n"+workerMessageData(frame.Instructions, false))
	}
	return WorkerMessagesBlock{Header: header, Messages: strings.Join(data, "\n\n")}, nil
}
