package inject

import (
	"context"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

const maxExecutionStateRows = 3

// ExecutionStateScope is what the projection knows of the chat beyond its messages.
type ExecutionStateScope struct {
	// Check is the declared check command.
	Check string
	// RootID is the chat's active folder, which bare paths are relative to.
	RootID string
}

// RenderExecutionStateMessage separates host instructions from receipt data.
// It does not infer completion or execute a rejected operation. The window comes
// from ReadExecutionStateWindow.
func RenderExecutionStateMessage(ctx context.Context, renderer *prompts.InjectRenderer, sessionID string, window []api.Message, scope ExecutionStateScope) api.Message {
	if renderer == nil {
		return api.Message{}
	}
	vars := executionStateVars(ctx, window, scope)
	if vars == nil {
		return api.Message{}
	}
	var parts []api.MessageContentPart
	var text []string
	for _, view := range []string{"instructions", "observations"} {
		vars["view"] = view
		block, err := anchor.RenderInform(ctx, anchor.InjectExecutionState, anchor.MatchContext{Surface: "coordinator", SessionID: sessionID}, renderer, vars)
		if err != nil {
			return api.Message{}
		}
		part := api.MessageContentPart{Content: strings.TrimSpace(block), Origin: api.MessageOriginHost,
			Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted, Source: api.ContentSourceExecutionState}
		if view == "instructions" {
			part.Authority = api.ContentAuthoritySystem
		}
		parts = append(parts, part)
		text = append(text, part.Content)
	}
	return api.Message{Role: api.MessageRoleSystem, Content: strings.Join(text, "\n\n"), Origin: api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted, ContentParts: parts}
}

func executionStateVars(ctx context.Context, window []api.Message, scope ExecutionStateScope) map[string]any {
	projection := projectExecutionState(ctx, window, scope)
	if len(projection.Operations) == 0 && !projection.Recovery {
		return nil
	}
	return map[string]any{
		"operations": executionRowVars(projection.Operations), "executions": executionRowVars(projection.Executions),
		"operations_omitted": projection.OperationsOmitted,
		"executions_omitted": projection.ExecutionsOmitted,
		"declared_command":   quotedExecutionValue(scope.Check),
		"verdict_stated": slices.ContainsFunc(projection.Executions, func(row executionStateRow) bool {
			return row.SourceVerdict != ""
		}),
	}
}

func executionRowVars(rows []executionStateRow) []map[string]any {
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		invoked := "unknown"
		if row.Invoked != nil {
			if *row.Invoked {
				invoked = "true"
			} else {
				invoked = "false"
			}
		}
		vars := map[string]any{
			"tool": row.Tool, "call_id": row.CallID, "status": row.Status, "invoked": invoked, "code": row.Code,
			"path": row.Path, "command": row.Command, "cwd": row.Cwd, "resolvable": row.Resolvable,
			"source_verdict": row.SourceVerdict, "source_revision": row.SourceRevision, "source_root_digest": row.SourceRootDigest,
		}
		if row.ExitStatus != nil {
			vars["exited"], vars["exit_status"] = true, *row.ExitStatus
		}
		if row.RecordAfter {
			vars["record_after"] = true
		}
		if row.ToolRequestAfter {
			vars["tool_request_after"] = true
		}
		out = append(out, vars)
	}
	return out
}

func pairedExecutionReceipt(result *api.ToolResult) bool {
	return result != nil && result.Invocation != nil && result.Invocation.ID != "" &&
		result.ToolCallID != "" && len(result.ToolCallID) <= 128 && result.Invocation.ToolCallID == result.ToolCallID && result.Invocation.Tool == result.Tool
}

// prerequisiteTool is the tool whose completed call clears code's rejection.
func prerequisiteTool(code string) string {
	return hintregistry.PropertiesOf(code).PrerequisiteTool
}

func prerequisiteRecord(code string) string {
	return hintregistry.PropertiesOf(code).PrerequisiteRecord
}

func lastExecutionRows(rows []executionStateRow) []executionStateRow {
	return rows[max(0, len(rows)-maxExecutionStateRows):]
}

// Omit oversized values rather than presenting a truncated executable or path.
func quotedExecutionValue(value string) string {
	if value == "" || len(value) > 256 || !utf8.ValidString(value) {
		return ""
	}
	raw, err := literaljson.Marshal(value)
	if err != nil || len(raw) > 256 {
		return ""
	}
	return string(raw)
}

func rejectedCommandProgram(result *api.ToolResult) (*api.CommandProgramReceipt, bool) {
	if result == nil || result.Invocation == nil || result.CommandProgram == nil {
		return nil, false
	}
	program := result.CommandProgram
	if program.ID == "" || program.ParentReceiptID != result.Invocation.ID || program.State != api.CommandProgramStateRejected {
		return nil, false
	}
	return program, true
}

func commandProgramHadEffects(program *api.CommandProgramReceipt) bool {
	if program == nil {
		return false
	}
	for _, activity := range program.Activities {
		if activity.CompletedEffects > 0 || activity.UncertainEffects > 0 {
			return true
		}
	}
	return false
}

func commandProgramSubject(program *api.CommandProgramReceipt) string {
	if program == nil {
		return ""
	}
	for _, activity := range program.Activities {
		if subject := strings.TrimSpace(activity.Subject); subject != "" {
			return subject
		}
	}
	return ""
}

// rejectedChange reports a rejected file change, or a call rejected until a
// record such as a plan item changes.
func rejectedChange(result *api.ToolResult) bool {
	if program, ok := rejectedCommandProgram(result); ok {
		return prerequisiteRecord(program.StopCode) != ""
	}
	receipt := result.Invocation
	if receipt.Status != api.InvocationStatusRejected || receipt.Failure == nil {
		return false
	}
	return prerequisiteRecord(receipt.Failure.Code) != "" || toolcontract.ChangesFiles(result.Tool)
}
