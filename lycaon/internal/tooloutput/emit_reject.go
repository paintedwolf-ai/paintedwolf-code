package tooloutput

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Structured reasons for oversized tool output.
const (
	EmitReasonUnpaginatedSurvey  = "unpaginated_survey"
	EmitReasonBareRepoScope      = "bare_repo_scope"
	EmitReasonOpaqueOverflow     = "opaque_overflow"
	EmitReasonStructuredSpillCap = "structured_spill_cap"
)

// ClassifyEmitReject classifies oversized payloads without truncation receipts.
func ClassifyEmitReject(tool string, args map[string]any, content string, maxSpillBytes int) (code policycode.Code, data map[string]any) {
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
		if toolcontract.IsClass(tool, toolcontract.ClassBareRepoScopeReject) && isBareRepoScope(args) {
			reason = EmitReasonBareRepoScope
		} else {
			reason = EmitReasonUnpaginatedSurvey
		}
	}
	data = map[string]any{
		"bytes":              n,
		"cap":                cap,
		"reason":             reason,
		"bare_repo_scope":    reason == EmitReasonBareRepoScope,
		"unpaginated_survey": reason == EmitReasonUnpaginatedSurvey,
		"opaque_overflow":    reason == EmitReasonOpaqueOverflow,
		"tool":               tool,
	}
	if reason == EmitReasonBareRepoScope {
		data["path"] = "."
	}
	if reason == EmitReasonUnpaginatedSurvey {
		if missing := unpaginatedMissingArgs(tool, args); len(missing) > 0 {
			data["missing_args"] = strings.Join(missing, ", ")
		}
	}
	return policycode.ToolResultTooLarge, data
}

// EnrichSpillCapReject adds spill-cap reject context for commit-time backstops.
func EnrichSpillCapReject(tool string, args map[string]any, content string, maxSpillBytes int) map[string]any {
	_, data := ClassifyEmitReject(tool, args, content, maxSpillBytes)
	if data == nil {
		cap := EffectiveMaxSpillFileBytes(maxSpillBytes)
		data = map[string]any{
			"bytes": len(content),
			"cap":   cap,
			"tool":  strings.TrimSpace(strings.ToLower(tool)),
		}
	}
	data["reason"] = EmitReasonStructuredSpillCap
	data["bare_repo_scope"] = toolcontract.IsClass(tool, toolcontract.ClassBareRepoScopeReject) && isBareRepoScope(args)
	if data["bare_repo_scope"] == true {
		data["path"] = "."
	}
	return data
}

func isBareRepoScope(args map[string]any) bool {
	if args == nil {
		return false
	}
	if strings.TrimSpace(stringArg(args, "content")) != "" {
		return false
	}
	if strings.TrimSpace(stringArg(args, "pattern")) != "" {
		return false
	}
	if paths, ok := args["paths"].([]any); ok && len(paths) > 0 {
		return false
	}
	path := strings.TrimSpace(stringArg(args, "path"))
	return path == "" || path == "."
}

func unpaginatedMissingArgs(tool string, args map[string]any) []string {
	contract, ok := toolcontract.Lookup(tool)
	if !ok || len(contract.PaginatedArguments) == 0 {
		return nil
	}
	for _, key := range contract.PaginatedArguments {
		if hasPaginationArg(args, key) {
			return nil
		}
	}
	return slices.Clone(contract.PaginatedArguments)
}

func stringArg(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	v, _ := args[key].(string)
	return v
}

func hasPaginationArg(args map[string]any, key string) bool {
	if args == nil {
		return false
	}
	v, ok := args[key]
	if !ok || v == nil {
		return false
	}
	switch val := v.(type) {
	case float64:
		return val > 0
	case int:
		return val > 0
	case int64:
		return val > 0
	case string:
		return strings.TrimSpace(val) != ""
	case []any:
		return len(val) > 0
	case []string:
		return len(val) > 0
	default:
		return false
	}
}
