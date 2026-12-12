package compaction

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	secretRedactionNotice = " [host redacted secret values; sources unchanged by redaction]"
	secretReferenceNotice = " [host wrote protected values as references; sources still hold the values; copy references exactly]"
)

// sourcePayload formats a source row's variable-length body as plain text:
// tool calls with compact once-encoded arguments and argument facts,
// recorded execution fields, then the projected row text verbatim.
func sourcePayload(msg ContextMessage) (string, error) {
	content, _, _, _ := projectCompactionMessage(msg)
	if len(msg.ToolCalls) == 0 && msg.Execution == nil {
		return content, nil
	}
	lines := make([]string, 0, len(msg.ToolCalls)+2)
	for _, call := range msg.ToolCalls {
		line, err := formatToolCallPayload(call)
		if err != nil {
			return "", err
		}
		lines = append(lines, line)
	}
	if msg.Execution != nil {
		lines = append(lines, formatExecutionPayload(msg.Execution))
	}
	if content != "" {
		lines = append(lines, content)
	}
	return strings.Join(lines, "\n"), nil
}

func formatToolCallPayload(call api.ToolCall) (string, error) {
	var b strings.Builder
	b.WriteString("tool_call")
	if call.ID != "" {
		b.WriteString(" id=")
		b.WriteString(call.ID)
	}
	if call.Name != "" {
		b.WriteString(" name=")
		b.WriteString(call.Name)
	}
	if len(call.Args) > 0 {
		raw, err := marshalCompactJSON(call.Args)
		if err != nil {
			return "", fmt.Errorf("encode compaction tool evidence: %w", err)
		}
		b.WriteString(" arguments=")
		b.WriteString(raw)
	}
	if call.ArgsRef != nil {
		raw, err := marshalCompactJSON(call.ArgsRef)
		if err != nil {
			return "", fmt.Errorf("encode compaction tool evidence reference: %w", err)
		}
		b.WriteString(" arguments_ref=")
		b.WriteString(raw)
	}
	if call.ArgsTruncated {
		b.WriteString(" arguments_truncated=true")
	}
	if call.ArgsMalformed {
		b.WriteString(" arguments_malformed=true")
	}
	return b.String(), nil
}

func formatExecutionPayload(exec *messageview.ContinuationExecution) string {
	var b strings.Builder
	b.WriteString("recorded_execution")
	appendField := func(key, value string) {
		if value == "" {
			return
		}
		b.WriteByte(' ')
		b.WriteString(key)
		b.WriteByte('=')
		b.WriteString(value)
	}
	appendField("call_id", exec.CallID)
	appendField("receipt_id", exec.ReceiptID)
	appendField("outcome", exec.Outcome)
	appendField("status", exec.Status)
	fmt.Fprintf(&b, " invoked=%t", exec.Invoked)
	appendField("source_revision", exec.SourceRevision)
	appendField("source_verdict", exec.SourceVerdict)
	appendField("process_handle", exec.ProcessHandle)
	appendField("program_id", exec.ProgramID)
	appendField("program_source", exec.ProgramSource)
	appendField("program_state", exec.ProgramState)
	if exec.ExitCode != nil {
		fmt.Fprintf(&b, " exit_code=%d", *exec.ExitCode)
	}
	appendField("stop_code", exec.StopCode)
	if exec.Effects != nil {
		fmt.Fprintf(&b, " effects_completed=%d effects_uncertain=%d", exec.Effects.Completed, exec.Effects.Uncertain)
	}
	if len(exec.BackgroundHandles) > 0 {
		b.WriteString(" background_handles=")
		b.WriteString(strings.Join(exec.BackgroundHandles, ","))
	}
	return b.String()
}

func marshalCompactJSON(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

func formatEvidenceHandles(handles []string, maxRunes int) (string, []string, int) {
	if len(handles) == 0 {
		return "", nil, 0
	}
	all := strings.Join(handles, ", ")
	if utf8.RuneCountInString(all) <= maxRunes {
		return all, append([]string(nil), handles...), 0
	}
	for kept := len(handles) - 1; kept >= 1; kept-- {
		omitted := len(handles) - kept
		candidate := strings.Join(handles[:kept], ", ") + fmt.Sprintf(", +%d omitted", omitted)
		if utf8.RuneCountInString(candidate) <= maxRunes {
			return candidate, append([]string(nil), handles[:kept]...), omitted
		}
	}
	return fmt.Sprintf("+%d omitted", len(handles)), nil, len(handles)
}

func formatPartHeaderPrefix(row summarySourceRow, part int, more bool) string {
	var b strings.Builder
	b.WriteString("- message_id=")
	b.WriteString(row.msg.ID)
	b.WriteString(" ordinal=")
	b.WriteString(strconv.FormatInt(row.msg.Ord, 10))
	b.WriteString(" part=")
	b.WriteString(strconv.Itoa(part))
	if more {
		b.WriteString(" more=true")
	} else {
		b.WriteString(" more=false")
	}
	b.WriteString(" role=")
	b.WriteString(row.msg.Role)
	b.WriteString(" origin=")
	b.WriteString(row.origin)
	b.WriteString(" authority=")
	b.WriteString(row.authority)
	b.WriteString(" trust_tier=")
	b.WriteString(row.trustTier)
	if strategy := compactionStrategy(row.msg); strategy != "" {
		b.WriteString(" compaction_strategy=")
		b.WriteString(strategy)
	}
	if row.msg.HostSecretRedaction.Redactions() > 0 {
		b.WriteString(" host_secret_redaction=true")
		b.WriteString(secretRedactionNotice)
	}
	if row.msg.HostSecretRedaction.References() > 0 {
		b.WriteString(" host_secret_references=true")
		b.WriteString(secretReferenceNotice)
	}
	if row.msg.ToolName != "" {
		b.WriteString(" result_tool=")
		b.WriteString(row.msg.ToolName)
	}
	if row.msg.ToolCallID != "" {
		b.WriteString(" result_call_id=")
		b.WriteString(row.msg.ToolCallID)
	}
	if len(row.msg.EvidenceHandles) > 0 {
		b.WriteString(" evidence_handles=")
	}
	return b.String()
}

func summaryPartTemplateRows(parts []summaryPagePart) []map[string]any {
	out := make([]map[string]any, 0, len(parts))
	for _, part := range parts {
		out = append(out, map[string]any{
			"message_id":             part.MessageID,
			"ordinal":                part.Ord,
			"part":                   part.Part,
			"more":                   part.More,
			"role":                   part.Role,
			"origin":                 part.Origin,
			"authority":              part.Authority,
			"trust_tier":             part.TrustTier,
			"compaction_strategy":    part.Strategy,
			"host_secret_redaction":  part.SecretRedaction,
			"host_secret_references": part.SecretReference,
			"result_tool":            part.ResultTool,
			"result_call_id":         part.ResultCallID,
			"evidence_handles":       part.HandlesText,
			"payload":                part.Payload,
		})
	}
	return out
}
