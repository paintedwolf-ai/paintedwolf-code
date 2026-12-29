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
	Ordinal             int64
	Charter             api.WorkerTaskCharter
	Instructions        []WorkerMessageLine
	InstructionsOmitted int
	// Workspace and PriorChange describe a later round's starting point.
	Workspace   string
	PriorChange string
	// EarlierResults are the worker's settled results, oldest first.
	EarlierResults []string
}

// RenderWorkerRoundBlock renders host framing for the round and, as a
// separate part, the charter and instructions the coordinator wrote.
func RenderWorkerRoundBlock(ctx context.Context, renderer *prompts.InjectRenderer, sessionID string, frame WorkerRoundFrame) WorkerMessagesBlock {
	brief := ""
	if frame.Charter.Goal != "" {
		brief = spawn.FormatCharter(frame.Charter)
	}
	if renderer == nil || (brief == "" && len(frame.Instructions) == 0) {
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
	if len(frame.Instructions) > 0 || frame.InstructionsOmitted > 0 {
		section := "Instructions this round:\n"
		if frame.InstructionsOmitted > 0 {
			section += fmt.Sprintf("(%d instruction(s) omitted to stay within the frame limit)\n", frame.InstructionsOmitted)
		}
		if len(frame.Instructions) > 0 {
			section += workerMessageData(frame.Instructions, false)
		}
		data = append(data, strings.TrimRight(section, "\n"))
	}
	return WorkerMessagesBlock{Header: strings.TrimSpace(header), Messages: strings.Join(data, "\n\n")}
}
