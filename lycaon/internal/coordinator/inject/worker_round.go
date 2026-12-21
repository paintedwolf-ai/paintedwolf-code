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
	StartedBy    string
	Charter      api.WorkerTaskCharter
	Instructions []WorkerMessageLine
	// Workspace and PriorChange describe a later round's starting point.
	Workspace   string
	PriorChange string
	// EarlierResults are the worker's settled results, oldest first.
	EarlierResults       []string
	DeliveredResult      string
	PriorLegStatus       string
	ResultsAhead         int64
	UnhandledResults     int64
	CarriedSubscriptions []string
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
	resultsAhead := frame.ResultsAhead
	if resultsAhead < 0 {
		resultsAhead = 0
	}
	unhandled := frame.UnhandledResults
	if unhandled < 0 {
		unhandled = 0
	}
	var carried []string
	for _, h := range frame.CarriedSubscriptions {
		if s := strings.TrimSpace(h); s != "" {
			carried = append(carried, s)
		}
	}
	header, err := anchor.RenderInform(ctx, anchor.InjectWorkerRound, anchor.MatchContext{Surface: "worker", SessionID: sessionID}, renderer, map[string]any{
		"round": frame.Ordinal, "started_by": frame.StartedBy, "has_brief": brief != "", "instruction_count": len(frame.Instructions),
		"workspace": frame.Workspace, "prior_change": frame.PriorChange, "earlier_results": frame.EarlierResults,
		"results_ahead": resultsAhead, "unhandled_results": unhandled,
		"next_result_reaches_limit":  unhandled >= resultsAhead,
		"delivered_result":           strings.TrimSpace(frame.DeliveredResult),
		"prior_leg_status":           strings.TrimSpace(frame.PriorLegStatus),
		"has_carried_subscriptions":  len(carried) > 0,
		"carried_subscription_count": len(carried),
		"carried_subscriptions":      carried,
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
