package compaction

import (
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

const overlayPromoteDietTombstone = "[overlay-promote diet — elided; use preview_overlay or promote_overlay(overlay_id)]"

func isOverlayPromoteDietTool(name string) bool {
	return toolcontract.IsClass(name, toolcontract.ClassOverlayPromote) || name == toolcontract.ToolPackBoard
}

// DietOverlayPromoteMessages retains the latest overlay assessments and pack board.
// Source reads remain subject to the shared context-budget pipeline.
func DietOverlayPromoteMessages(messages []api.Message) []api.Message {
	if len(messages) == 0 {
		return messages
	}
	calls := pairToolResultsToCalls(messages)
	keep := overlayPromoteKeepIndices(messages, calls)
	if len(keep) == 0 {
		return messages
	}
	out := make([]api.Message, len(messages))
	copy(out, messages)
	for i, m := range messages {
		if m.Role != api.MessageRoleTool {
			continue
		}
		call, ok := calls[i]
		if !ok {
			continue
		}
		name := strings.TrimSpace(strings.ToLower(call.Name))
		if isOverlayPromoteDietTool(name) {
			if !keep[i] {
				out[i].Content = overlayPromoteDietTombstone
			}
			continue
		}
	}
	return out
}

func overlayPromoteKeepIndices(messages []api.Message, calls map[int]api.ToolCall) map[int]bool {
	keep := map[int]bool{}
	lastOverlay := map[string]int{}
	lastPackBoard := -1
	for i, m := range messages {
		if m.Role != api.MessageRoleTool {
			continue
		}
		call, ok := calls[i]
		if !ok {
			continue
		}
		name := strings.TrimSpace(strings.ToLower(call.Name))
		switch {
		case name == toolcontract.ToolPackBoard:
			lastPackBoard = i
		case toolcontract.IsClass(name, toolcontract.ClassOverlayPromote):
			overlayID := overlayPromoteToolOverlayID(call.Args)
			if overlayID == "" {
				continue
			}
			key := name + ":" + overlayID
			lastOverlay[key] = i
		}
	}
	if lastPackBoard >= 0 {
		keep[lastPackBoard] = true
	}
	for _, idx := range lastOverlay {
		keep[idx] = true
	}
	return keep
}

func overlayPromoteToolOverlayID(args map[string]any) string {
	if id := strings.TrimSpace(asString(args["overlay_id"])); id != "" {
		return id
	}
	return strings.TrimSpace(asString(args["job_id"]))
}
