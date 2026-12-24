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
	StartedBy    string
	Charter      api.WorkerTaskCharter
	Instructions []WorkerMessageLine
	// Workspace and PriorChange describe a later round's starting point.
	Workspace   string
	PriorChange string
	// StartRejected reports that the workspace leaves out the rejected result
	// the worker was started on.
	StartRejected bool
	// EarlierResults are the worker's settled results, oldest first.
	EarlierResults   []string
	DeliveredResult  string
	PriorLegStatus   string
	ResultsAhead     int64
	UnhandledResults int64
	// CarriedSubscriptions are the subscriptions the round has running.
	CarriedSubscriptions []string
}

// empty reports a frame with nothing to tell beside a brief.
func (f WorkerRoundFrame) empty() bool {
	return f.StartedBy == "" && len(f.Instructions) == 0 && f.Workspace == "" && f.PriorChange == "" && !f.StartRejected &&
		len(f.EarlierResults) == 0 && f.DeliveredResult == "" && f.PriorLegStatus == "" &&
		f.ResultsAhead == 0 && f.UnhandledResults == 0 && len(f.CarriedSubscriptions) == 0
}

// RenderWorkerCharter renders one worker charter whole through the pack's
// worker-charter template.
func RenderWorkerCharter(ctx context.Context, renderer *prompts.InjectRenderer, charter api.WorkerTaskCharter) (string, error) {
	rows := spawn.CharterRows(trimWorkerCharter(charter))
	if len(rows) == 0 {
		return "", nil
	}
	if renderer == nil {
		return "", fmt.Errorf("worker charter inject renderer not configured")
	}
	rendered, err := anchor.RenderInform(ctx, anchor.InjectWorkerCharter, anchor.MatchContext{Surface: "worker"}, renderer, map[string]any{"charter": rows})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(rendered), nil
}

// RenderWorkerRoundBlock renders host framing for the round and, as a
// separate part, the charter and instructions the coordinator wrote.
func RenderWorkerRoundBlock(ctx context.Context, renderer *prompts.InjectRenderer, sessionID string, frame WorkerRoundFrame) (WorkerMessagesBlock, error) {
	brief, err := RenderWorkerCharter(ctx, renderer, frame.Charter)
	if err != nil {
		return WorkerMessagesBlock{}, fmt.Errorf("render worker round charter: %w", err)
	}
	if brief == "" && frame.empty() {
		return WorkerMessagesBlock{}, nil
	}
	if renderer == nil {
		return WorkerMessagesBlock{}, fmt.Errorf("worker round inject renderer not configured")
	}
	resultsAhead := frame.ResultsAhead
	if resultsAhead < 0 {
		resultsAhead = 0
	}
	unhandled := frame.UnhandledResults
	if unhandled < 0 {
		unhandled = 0
	}
	var carried []string
	for _, handle := range frame.CarriedSubscriptions {
		if s := strings.TrimSpace(handle); s != "" {
			carried = append(carried, s)
		}
	}
	header, err := anchor.RenderInform(ctx, anchor.InjectWorkerRound, anchor.MatchContext{Surface: "worker", SessionID: sessionID}, renderer, map[string]any{
		"round": frame.Ordinal, "started_by": frame.StartedBy, "has_brief": brief != "", "instruction_count": len(frame.Instructions),
		"workspace": frame.Workspace, "prior_change": frame.PriorChange, "start_rejected": frame.StartRejected, "earlier_results": frame.EarlierResults,
		"results_ahead": resultsAhead, "unhandled_results": unhandled,
		"next_result_reaches_limit": unhandled >= resultsAhead,
		"carried_subscriptions":     carried,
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
		data = append(data, "Instructions this round:\n"+workerMessageData(frame.Instructions))
	}
	return WorkerMessagesBlock{Header: header, Messages: strings.Join(data, "\n\n")}, nil
}
