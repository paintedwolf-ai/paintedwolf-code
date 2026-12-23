package transcript

import (
	"encoding/json"
	"maps"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

const maxToolFeedbackBytes = 32 << 10

// Invocation outcomes and remedies travel as structured host data.
func toolFeedbackParts(msg api.Message) []api.MessageContentPart {
	if msg.Role != api.MessageRoleTool || msg.ToolResult == nil {
		return nil
	}
	type entry struct {
		api.ToolFeedback
		DetailsOmitted  bool   `json:"details_omitted,omitempty"`
		ResultMessageID string `json:"result_message_id,omitempty"`
	}
	invocation, invocationOmitted := invocationFeedback(msg.ToolResult)
	var entries []json.RawMessage
	budget := maxToolFeedbackBytes - toolFeedbackEnvelopeReserve - len(invocation)
	omitted := 0
	for _, feedback := range msg.ToolResult.Feedback {
		// The policy host has already budgeted or withheld this occurrence.
		// Replaying its retained metadata could expose an unavailable reader.
		if feedback.AdvisoryInlineOnly {
			continue
		}
		feedback.Details = projectedFeedbackDetails(msg.ToolResult, feedback)
		if len(feedback.Details) == 0 && feedback.Subject == nil {
			continue
		}
		raw, err := literaljson.Marshal(entry{ToolFeedback: feedback})
		if err != nil || len(raw) > budget {
			compact := api.ToolFeedback{Code: feedback.Code}
			limit := maxHostDiagnosticBytes
			if msg.ToolResult.Tool == toolcontract.ToolSubmitVerdict {
				limit = maxVerdictDiagnosticBytes
			}
			compact.Details = boundedHostDiagnostics(feedback.Details, limit)
			raw, err = literaljson.Marshal(entry{ToolFeedback: compact, DetailsOmitted: true, ResultMessageID: msg.ID})
			if err != nil || len(raw)+1 > budget {
				raw, err = literaljson.Marshal(entry{ToolFeedback: api.ToolFeedback{Code: feedback.Code}, DetailsOmitted: true, ResultMessageID: msg.ID})
			}
		}
		if err != nil || len(raw)+1 > budget || len(entries) >= 32 {
			omitted++
			continue
		}
		entries = append(entries, raw)
		budget -= len(raw) + 1
	}
	if len(entries) == 0 && omitted == 0 && len(invocation) == 0 && !invocationOmitted {
		return nil
	}
	resultReference := ""
	if invocationOmitted {
		resultReference = msg.ID
	}
	body, err := literaljson.Marshal(struct {
		Feedback          []json.RawMessage `json:"tool_feedback,omitempty"`
		Omitted           int               `json:"omitted,omitempty"`
		Invocation        json.RawMessage   `json:"invocation,omitempty"`
		InvocationOmitted bool              `json:"invocation_omitted,omitempty"`
		ResultMessageID   string            `json:"result_message_id,omitempty"`
	}{entries, omitted, invocation, invocationOmitted, resultReference})
	if err != nil {
		return nil
	}
	return []api.MessageContentPart{{
		Content: string(body), Origin: api.MessageOriginHost,
		Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
		Source: api.ContentSourceToolFeedback,
	}}
}

func invocationFeedback(result *api.ToolResult) (json.RawMessage, bool) {
	receipt := result.Invocation
	if receipt == nil || receipt.ID == "" || receipt.Tool != result.Tool || receipt.ToolCallID != result.ToolCallID {
		return nil, false
	}
	code := ""
	if receipt.Failure != nil {
		code = receipt.Failure.Code
	}
	body, err := literaljson.Marshal(struct {
		ID               string               `json:"id"`
		Tool             string               `json:"tool"`
		ToolCallID       string               `json:"tool_call_id"`
		Status           api.InvocationStatus `json:"status"`
		Invoked          bool                 `json:"invoked"`
		Code             string               `json:"code,omitempty"`
		SourceRevision   string               `json:"source_revision,omitempty"`
		SourceRootDigest string               `json:"source_root_digest,omitempty"`
		SourceVerdict    string               `json:"source_verdict,omitempty"`
	}{receipt.ID, receipt.Tool, receipt.ToolCallID, receipt.Status, receipt.Invoked, code, receipt.SourceRevision, receipt.SourceRootDigest, receipt.SourceVerdict})
	if err != nil || len(body) > maxInvocationFeedbackBytes {
		return nil, true
	}
	return body, false
}

func projectedFeedbackDetails(result *api.ToolResult, feedback api.ToolFeedback) map[string]any {
	_, hasNextCalls := feedback.Details[api.ToolFeedbackNextCalls]
	invocation := result.Invocation
	isInvocationRejection := invocation != nil && invocation.Status == api.InvocationStatusRejected &&
		invocation.Tool == result.Tool && invocation.ToolCallID == result.ToolCallID &&
		invocation.Failure != nil && invocation.Failure.Code == feedback.Code
	if !hasNextCalls && !isInvocationRejection {
		return feedback.Details
	}
	details := maps.Clone(feedback.Details)
	delete(details, api.ToolFeedbackNextCalls)
	if isInvocationRejection {
		delete(details, "tool")
		delete(details, "owner_ref")
		delete(details, "failure_class")
		delete(details, "retryable")
	}
	return details
}
