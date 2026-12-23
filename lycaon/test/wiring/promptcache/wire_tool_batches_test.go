package promptcache

import (
	"encoding/json"
	"fmt"
	"strings"
)

type wireBodyFeatures struct {
	MaxAssistantToolBatch int
	MatchedOrderedResults int
	WireViolations        []string
}

func evaluateToolBatch(
	callIDs []string,
	resultIDs []string,
	seenAllCalls map[string]bool,
	seenAllResults map[string]bool,
	out *wireBodyFeatures,
) {
	batchCalls := make([]string, 0, len(callIDs))
	batchCallIdx := make(map[string]int, len(callIDs))
	for i, id := range callIDs {
		if strings.TrimSpace(id) == "" {
			out.WireViolations = append(out.WireViolations, fmt.Sprintf("empty_tool_call_id@pos=%d", i))
			continue
		}
		if seenAllCalls[id] {
			out.WireViolations = append(out.WireViolations, fmt.Sprintf("duplicate_tool_call_id:%s", id))
			continue
		}
		seenAllCalls[id] = true
		batchCallIdx[id] = len(batchCalls)
		batchCalls = append(batchCalls, id)
	}

	orderedMatches := 0
	for i, rid := range resultIDs {
		if strings.TrimSpace(rid) == "" {
			out.WireViolations = append(out.WireViolations, fmt.Sprintf("empty_tool_result_id@pos=%d", i))
			continue
		}
		if seenAllResults[rid] {
			out.WireViolations = append(out.WireViolations, fmt.Sprintf("duplicate_tool_result_id:%s", rid))
			continue
		}
		seenAllResults[rid] = true
		wantIdx, ok := batchCallIdx[rid]
		if !ok {
			out.WireViolations = append(out.WireViolations, fmt.Sprintf("unmatched_tool_result_id:%s", rid))
			continue
		}
		if wantIdx != orderedMatches {
			out.WireViolations = append(out.WireViolations, fmt.Sprintf("tool_result_order_mismatch:%s@pos=%d(want=%d)", rid, i, wantIdx))
			continue
		}
		orderedMatches++
	}

	if len(batchCalls) > out.MaxAssistantToolBatch ||
		(len(batchCalls) == out.MaxAssistantToolBatch && orderedMatches > out.MatchedOrderedResults) {
		out.MaxAssistantToolBatch = len(batchCalls)
		out.MatchedOrderedResults = orderedMatches
	}
}

// inspectOpenAIWireBody parses a captured chat-completions request to verify
// unique nonempty tool-call and result IDs in order, and to measure the widest
// assistant tool-call batch.
func inspectOpenAIWireBody(body []byte) (wireBodyFeatures, error) {
	var payload struct {
		Messages []struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return wireBodyFeatures{}, fmt.Errorf("decode openai wire body: %w", err)
	}
	var out wireBodyFeatures
	seenCalls := make(map[string]bool)
	seenResults := make(map[string]bool)

	for i := 0; i < len(payload.Messages); i++ {
		msg := payload.Messages[i]
		if msg.Role != "assistant" || len(msg.ToolCalls) == 0 {
			continue
		}
		callIDs := make([]string, len(msg.ToolCalls))
		for j, tc := range msg.ToolCalls {
			callIDs[j] = tc.ID
		}
		var resultIDs []string
		for k := i + 1; k < len(payload.Messages) && payload.Messages[k].Role == "tool"; k++ {
			resultIDs = append(resultIDs, payload.Messages[k].ToolCallID)
		}
		evaluateToolBatch(callIDs, resultIDs, seenCalls, seenResults, &out)
	}
	return out, nil
}
