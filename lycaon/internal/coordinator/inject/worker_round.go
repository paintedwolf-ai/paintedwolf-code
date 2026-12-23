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
	// EarlierResults are the worker's settled results, oldest first.
	EarlierResults []string
	// DeliveredResult is the result a continuation round follows.
	DeliveredResult string
	// PriorLegStatus is the last result's leg status when it was blocked.
	PriorLegStatus   string
	ResultsAhead     int64
	UnhandledResults int64
	// CarriedSubscriptions are the subscriptions the round has running.
	CarriedSubscriptions []string
}

// RenderWorkerRoundBlock renders host framing for the round and, as a
// separate part, the charter and instructions the coordinator wrote.
func RenderWorkerRoundBlock(ctx context.Context, renderer *prompts.InjectRenderer, sessionID string, frame WorkerRoundFrame) (WorkerMessagesBlock, error) {
	charter := spawn.CharterRows(trimWorkerCharter(frame.Charter))
	if len(charter) == 0 && len(frame.Instructions) == 0 {
		return WorkerMessagesBlock{}, nil
	}
	render := sessionInforms(renderer, sessionID)
	content, err := renderRoundContent(ctx, render, charter, frame.Instructions)
	if err != nil {
		return WorkerMessagesBlock{}, fmt.Errorf("render worker round content: %w", err)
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
	header, err := render(ctx, anchor.InjectWorkerRound, RecipientWorker, map[string]any{
		"round": frame.Ordinal, "started_by": frame.StartedBy, "has_brief": len(charter) > 0, "instruction_count": len(frame.Instructions),
		"workspace": frame.Workspace, "prior_change": frame.PriorChange, "earlier_results": frame.EarlierResults,
		"results_ahead": resultsAhead, "unhandled_results": unhandled,
		"next_result_reaches_limit": unhandled >= resultsAhead,
		"carried_subscriptions":     carried,
		"delivered_result":          strings.TrimSpace(frame.DeliveredResult),
		"prior_leg_status":          strings.TrimSpace(frame.PriorLegStatus),
	})
	if err != nil {
		return WorkerMessagesBlock{}, fmt.Errorf("render worker round header: %w", err)
	}
	header = strings.TrimSpace(header)
	if header == "" {
		return WorkerMessagesBlock{}, fmt.Errorf("worker round header rendered empty")
	}
	return WorkerMessagesBlock{Header: header, Messages: content}, nil
}

// renderRoundContent renders a round's brief and instructions through the pack.
func renderRoundContent(ctx context.Context, render informRenderer, charter []map[string]any, instructions []WorkerMessageLine) (string, error) {
	out, err := render(ctx, anchor.InjectWorkerRoundContent, RecipientWorker, map[string]any{
		"charter": charter, "messages": messageRows(instructions, false),
	})
	return strings.TrimRight(out, "\n"), err
}
