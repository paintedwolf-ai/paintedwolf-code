package history

import (
	"context"
	"encoding/json"
	"maps"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

// projectRecordedToolBodies preserves active exchanges while moving large bodies behind recall.
func projectRecordedToolBodies(ctx context.Context, recallAvailable bool, rows []api.Message, tokens ...int) []api.Message {
	out := projectCompletedCommands(ctx, recallAvailable, rows, tokens...)
	for i, row := range out {
		if !isOversizedToolBody(row) {
			continue
		}
		if len(tokens) > 0 && tokens[0] > 1 && retainedToolTailTokens(out, i) <= tokens[0] {
			break
		}
		if projected, ok := projectToolBody(ctx, recallAvailable, row); ok {
			out[i] = projected
		}
	}
	return out
}

// Overflow can tighten older exchanges without dropping the active turn's newest output.
func projectOlderToolBodies(ctx context.Context, recallAvailable bool, rows []api.Message) []api.Message {
	start := latestExchangeStart(rows)
	older := projectRecordedToolBodies(ctx, recallAvailable, rows[:start])
	return append(older, rows[start:]...)
}

// projectToolBodiesThrough replays a held projection on every oversized body up to through.
func projectToolBodiesThrough(ctx context.Context, recallAvailable bool, rows []api.Message, through int64) []api.Message {
	out := append([]api.Message(nil), rows...)
	for i, row := range out {
		if row.Ord > through || !isOversizedToolBody(row) {
			continue
		}
		if projected, ok := projectToolBody(ctx, recallAvailable, row); ok {
			out[i] = projected
		}
	}
	return out
}

// extendBodyProjection carries a projection that reached the active turn forward
// to the next anchor, so each append does not rewrite one more retained row. The
// latest exchange stays whole, and a projection that stopped short of the turn
// leaves the turn's bodies alone.
func extendBodyProjection(ctx context.Context, recallAvailable bool, before, projected []api.Message) []api.Message {
	last := lastProjectedBody(before, projected)
	opener := api.UserIntentBoundary(projected) - 1
	if last == 0 || opener < 0 || last < projected[opener].Ord {
		return projected
	}
	through := (last/PrefixGridRowStep+1)*PrefixGridRowStep - 1
	return projectToolBodiesThrough(ctx, recallAvailable, projected, min(through, projected[latestExchangeStart(projected)].Ord-1))
}

func projectToolBody(ctx context.Context, recallAvailable bool, row api.Message) (api.Message, bool) {
	raw := row.Content
	if row.RequestAssembly.ModelProjected {
		raw = row.ToolResult.Content
	}
	content, fitted, isHistory := raw, len(raw) <= 2048, false
	if !fitted {
		content, fitted, isHistory = projectRecallHistoryPage(ctx, recallAvailable, raw, 2048, row.ToolResult.ToolArgs)
		if !fitted && !isHistory && row.ToolResult.Tool == toolcontract.ToolRecall {
			content, fitted = projectRecallSearch(raw, 2048)
		}
	}
	if !fitted {
		record := recall.HistoryRequest{ThroughOrd: row.Ord, MessageID: row.ID,
			SourceSeq: row.Seq, Format: "text", BodyRunes: 4096}
		envelope, err := json.Marshal(struct {
			Compacted bool                  `json:"compacted"`
			Outcome   api.ToolResultOutcome `json:"outcome,omitempty"`
			Record    recall.HistoryRequest `json:"record_request"`
		}{true, row.ToolResult.Outcome, record})
		if err != nil {
			return row, false
		}
		content = string(envelope)
		historyJSON, err := json.Marshal(record)
		if err == nil {
			if rendered, err := guidance.RenderGuidanceWithReach(ctx, recallReach(ctx, recallAvailable), "compaction/tool-result-reference", map[string]any{
				"tool":             row.ToolResult.Tool,
				"outcome":          row.ToolResult.Outcome,
				"evidence_handles": row.EvidenceHandles,
				"history_json":     string(historyJSON),
			}); err == nil && rendered != "" && len(rendered) <= 2048 {
				content = rendered
			}
		}
		if !isHistory {
			if partial, fitted := tooloutput.FitWireJSON(raw, 2048-len(content)-1); fitted {
				content += "\n" + partial
			}
		}
	}
	tiers := []api.ContentTrustTier{row.TrustTier}
	for _, part := range api.MessageTextParts(row) {
		tiers = append(tiers, part.TrustTier)
	}
	row.TrustTier = api.FloorTrustTier(tiers...)
	row.Authority = api.ContentAuthorityNone
	row.Content = content
	row.ContentParts = nil
	row.RequestAssembly.ModelProjected = false
	result := *row.ToolResult
	result.Content = content
	row.ToolResult = &result
	return row, true
}

func projectRecallHistoryPage(ctx context.Context, recallAvailable bool, raw string, maxBytes int, originalArgs map[string]any) (string, bool, bool) {
	prefix, body, suffix, ok := hostmarker.SplitToolJSONBody(raw)
	if !ok {
		return "", false, false
	}
	var root map[string]any
	if err := json.Unmarshal([]byte(body), &root); err != nil {
		return "", false, false
	}
	history, ok := root["history"].(map[string]any)
	if !ok {
		return "", false, false
	}
	entries, ok := history["entries"].([]any)
	if !ok || len(entries) == 0 {
		return "", false, true
	}
	if recallAvailable {
		if action, err := guidance.RenderGuidanceWithReach(ctx, recallReach(ctx, true), "recall/history-continuation", nil); err == nil {
			root["next_action"] = action
		}
	} else {
		delete(root, "next_action")
	}
	if format, _ := history["format"].(string); len(entries) == 1 && format != "index" {
		entry, ok := entries[0].(map[string]any)
		if !ok {
			return "", false, true
		}
		body, _ := entry["content"].(string)
		runes := []rune(body)
		if len(runes) == 0 {
			return "", false, true
		}
		offset, totalRunes, prevNext := int(jsonInt(entry["offset"])), int(jsonInt(entry["runes"])), int(jsonInt(history["next_offset"]))
		low, high, best := 1, len(runes), ""
		for low <= high {
			mid := (low + high) / 2
			trimmed := string(runes[:mid])
			entry["content"] = trimmed
			if next := offset + mid; mid < len(runes) || totalRunes > next || prevNext > next {
				history["next_offset"] = next
				if coordinates := recallContinuationCoordinates(root, originalArgs); coordinates != nil {
					coordinates["offset"] = next
					if _, present := coordinates["source_seq"]; !present {
						if seq, present := entry["seq"]; present {
							coordinates["source_seq"] = seq
						}
					}
				}
				root["truncated"] = true
			}
			if receipt, ok := root["receipt"].(map[string]any); ok {
				receipt["bytes_returned"] = len(trimmed)
				receipt["truncated"] = true
			}
			if encoded, err := json.Marshal(root); err == nil && len(prefix)+len(encoded)+len(suffix) <= maxBytes {
				best, low = prefix+string(encoded)+suffix, mid+1
			} else {
				high = mid - 1
			}
		}
		return best, best != "", true
	}
	low, high, best := 1, len(entries), ""
	for low <= high {
		mid := (low + high) / 2
		history["entries"] = entries[:mid]
		if mid < len(entries) {
			if last, ok := entries[mid-1].(map[string]any); ok {
				history["next_after_ord"] = last["ord"]
				if coordinates := recallContinuationCoordinates(root, originalArgs); coordinates != nil {
					coordinates["after_ord"] = last["ord"]
				}
			}
			root["truncated"] = true
		}
		if encoded, err := json.Marshal(root); err == nil && len(prefix)+len(encoded)+len(suffix) <= maxBytes {
			best, low = prefix+string(encoded)+suffix, mid+1
		} else {
			high = mid - 1
		}
	}
	return best, best != "", true
}

func recallContinuationCoordinates(root, originalArgs map[string]any) map[string]any {
	request, ok := root["next_request"].(map[string]any)
	if !ok {
		coordinates, ok := originalArgs["history"].(map[string]any)
		if !ok {
			return nil
		}
		request = map[string]any{"history": maps.Clone(coordinates)}
		if limit, ok := originalArgs["limit"]; ok {
			request["limit"] = limit
		}
		root["next_request"] = request
	}
	coordinates, _ := request["history"].(map[string]any)
	return coordinates
}

func jsonInt(v any) int64 {
	if n, ok := v.(float64); ok {
		return int64(n)
	}
	return 0
}

func hasOversizedToolBody(rows []api.Message) bool {
	for _, row := range rows {
		if isOversizedToolBody(row) {
			return true
		}
	}
	return false
}

func isOversizedToolBody(row api.Message) bool {
	if row.Role != api.MessageRoleTool || row.ToolResult == nil || row.ID == "" || row.Ord <= 0 || len(row.Content) <= 2048 {
		return false
	}
	return true
}

// trimNoticeTokenReserve reserves space for the synthetic trim notice inserted when older rows are dropped.
const trimNoticeTokenReserve = 64

// isCompactionCheckpointHead reports whether row i is part of the checkpoint-and-continuation pair.
func isCompactionCheckpointHead(rows []api.Message, i int) bool {
	return rows[i].CompactionCheckpoint || i > 0 && rows[i-1].CompactionCheckpoint
}

func retainedToolTailMessages(rows []api.Message, tokens int) int {
	lastAssistant := -1
	for i := api.UserIntentBoundary(rows); i < len(rows); i++ {
		if isCompactionCheckpointHead(rows, i) || rows[i].Role != api.MessageRoleAssistant {
			continue
		}
		lastAssistant = i
		if retainedToolTailTokens(rows, i) <= tokens {
			return nonSystemMessageCount(rows[i:])
		}
	}
	if lastAssistant >= 0 {
		return nonSystemMessageCount(rows[lastAssistant:])
	}
	return 0
}

func nonSystemMessageCount(rows []api.Message) int {
	kept := 0
	for _, row := range rows {
		if row.Role != api.MessageRoleSystem {
			kept++
		}
	}
	return kept
}

func retainedToolTailTokens(rows []api.Message, idx int) int {
	start := idx
	for start > 0 && rows[start].Role == api.MessageRoleTool {
		start--
	}
	kept := make([]api.Message, 0, len(rows))
	dropped := false
	for i, row := range rows {
		if i >= start || row.ContextPinned || isCompactionCheckpointHead(rows, i) {
			kept = append(kept, row)
		} else {
			dropped = true
		}
	}
	tokens := compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(kept))
	if dropped {
		tokens += trimNoticeTokenReserve
	}
	return tokens
}
