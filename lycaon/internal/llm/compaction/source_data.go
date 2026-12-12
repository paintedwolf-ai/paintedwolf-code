package compaction

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/pkg/api"
)

// maxHeaderIdentRunes bounds provider-supplied result_tool and result_call_id
// values in the single-line part header. Full values move into the splittable
// payload whenever a field exceeds this bound or contains control characters.
const maxHeaderIdentRunes = 64

// sanitizeHeaderField bounds a single header identifier to maxRunes and strips
// newlines/control characters so the header stays on one line and cannot block
// a page. altered is true if the value was modified or truncated.
func sanitizeHeaderField(s string, maxRunes int) (string, bool) {
	if s == "" {
		return "", false
	}
	var b strings.Builder
	b.Grow(min(len(s), maxRunes))
	altered := false
	count := 0
	for _, r := range s {
		if count >= maxRunes {
			altered = true
			break
		}
		if r == '\n' || r == '\r' || r == '\t' || unicode.IsControl(r) {
			b.WriteByte('_')
			altered = true
		} else {
			b.WriteRune(r)
		}
		count++
	}
	return b.String(), altered
}

// sourcePayload formats a source row's variable-length body as plain text:
// tool calls with compact once-encoded arguments and argument facts,
// overflow linkage when result_tool or result_call_id was bounded/sanitized,
// recorded execution fields, then the projected row text verbatim.
func sourcePayload(msg ContextMessage) (string, error) {
	content, _, _, _ := projectCompactionMessage(msg)
	_, toolAltered := sanitizeHeaderField(msg.ToolName, maxHeaderIdentRunes)
	_, callIDAltered := sanitizeHeaderField(msg.ToolCallID, maxHeaderIdentRunes)
	if len(msg.ToolCalls) == 0 && msg.Execution == nil && !toolAltered && !callIDAltered {
		return content, nil
	}
	lines := make([]string, 0, len(msg.ToolCalls)+3)
	for _, call := range msg.ToolCalls {
		line, err := formatToolCallPayload(call)
		if err != nil {
			return "", err
		}
		lines = append(lines, line)
	}
	if toolAltered || callIDAltered {
		line, err := formatResultLinkagePayload(msg.ToolName, msg.ToolCallID, toolAltered, callIDAltered)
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

func formatResultLinkagePayload(toolName, callID string, toolAltered, callIDAltered bool) (string, error) {
	var b strings.Builder
	b.WriteString("result_linkage")
	if toolAltered {
		raw, err := marshalCompactJSON(toolName)
		if err != nil {
			return "", fmt.Errorf("encode compaction result tool linkage: %w", err)
		}
		b.WriteString(" result_tool=")
		b.WriteString(raw)
	}
	if callIDAltered {
		raw, err := marshalCompactJSON(callID)
		if err != nil {
			return "", fmt.Errorf("encode compaction result call id linkage: %w", err)
		}
		b.WriteString(" result_call_id=")
		b.WriteString(raw)
	}
	return b.String(), nil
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

// formatEvidenceHandles formats as many handles as fit within maxRunes in O(n)
// time, reserving space for the omitted count suffix so the returned string
// never exceeds maxRunes.
func formatEvidenceHandles(handles []string, maxRunes int) (string, []string, int) {
	n := len(handles)
	if n == 0 || maxRunes <= 0 {
		return "", nil, n
	}
	handleRunes := make([]int, n)
	totalAll := 0
	for i, h := range handles {
		r := utf8.RuneCountInString(h)
		handleRunes[i] = r
		if i > 0 {
			totalAll += 2 // ", "
		}
		totalAll += r
	}
	if totalAll <= maxRunes {
		return strings.Join(handles, ", "), append([]string(nil), handles...), 0
	}

	// Single linear pass: reserve ", +<omitted> omitted" (11 + digits(omitted) runes).
	bestKept := -1
	omittedAllMarker := fmt.Sprintf("+%d omitted", n)
	if utf8.RuneCountInString(omittedAllMarker) <= maxRunes {
		bestKept = 0
	}
	prefixRunes := 0
	for kept := 1; kept < n; kept++ {
		if kept == 1 {
			prefixRunes = handleRunes[0]
		} else {
			prefixRunes += 2 + handleRunes[kept-1]
		}
		omitted := n - kept
		suffixRunes := 11 + len(strconv.Itoa(omitted))
		if prefixRunes+suffixRunes <= maxRunes {
			bestKept = kept
		}
	}
	if bestKept > 0 {
		omitted := n - bestKept
		return strings.Join(handles[:bestKept], ", ") + fmt.Sprintf(", +%d omitted", omitted),
			append([]string(nil), handles[:bestKept]...), omitted
	}
	if bestKept == 0 {
		return omittedAllMarker, nil, n
	}
	compact := fmt.Sprintf("+%d", n)
	if utf8.RuneCountInString(compact) <= maxRunes {
		return compact, nil, n
	}
	return "", nil, n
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
