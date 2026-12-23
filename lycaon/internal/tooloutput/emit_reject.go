package tooloutput

import (
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
)

// Structured reasons for oversized tool output.
const (
	EmitReasonUnpaginatedSurvey  = "unpaginated_survey"
	EmitReasonOpaqueOverflow     = "opaque_overflow"
	EmitReasonStructuredSpillCap = "structured_spill_cap"
)

// ClassifyEmitReject classifies oversized payloads without truncation receipts.
func ClassifyEmitReject(tool, content string, maxSpillBytes int) (code policycode.Code, data map[string]any) {
	cap := EffectiveMaxSpillFileBytes(maxSpillBytes)
	n := len(content)
	if n <= cap {
		return policycode.Code{}, nil
	}
	if HasTruncationReceipt(content) {
		return policycode.Code{}, nil
	}
	tool = strings.TrimSpace(strings.ToLower(tool))
	reason := EmitReasonOpaqueOverflow
	if IsStructuredToolJSON(content) {
		reason = EmitReasonUnpaginatedSurvey
	}
	data = map[string]any{
		"bytes":              n,
		"cap":                cap,
		"reason":             reason,
		"unpaginated_survey": reason == EmitReasonUnpaginatedSurvey,
		"opaque_overflow":    reason == EmitReasonOpaqueOverflow,
		"tool":               tool,
	}
	return policycode.ToolResultTooLarge, data
}

// EnrichSpillCapReject adds spill-cap reject context for commit-time backstops.
func EnrichSpillCapReject(tool, content string, maxSpillBytes int) map[string]any {
	_, data := ClassifyEmitReject(tool, content, maxSpillBytes)
	if data == nil {
		cap := EffectiveMaxSpillFileBytes(maxSpillBytes)
		data = map[string]any{
			"bytes": len(content),
			"cap":   cap,
			"tool":  strings.TrimSpace(strings.ToLower(tool)),
		}
	}
	data["reason"] = EmitReasonStructuredSpillCap
	return data
}
