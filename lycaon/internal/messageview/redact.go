// Package messageview projects durable messages onto observer surfaces.
package messageview

import (
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

const RedactedToolArgPlaceholder = "[redacted]"

// RedactToolCallArgs copies calls and records spans for masked fields.
func RedactToolCallArgs(calls []api.ToolCall) ([]api.ToolCall, []api.RedactedSpan) {
	if len(calls) == 0 {
		return calls, nil
	}
	out := make([]api.ToolCall, len(calls))
	var spans []api.RedactedSpan
	for i, call := range calls {
		out[i] = call
		args, maskedKey := maskArgs(call.Name, call.Args)
		out[i].Args = args
		if maskedKey != "" {
			spans = append(spans, api.RedactedSpan{
				Field:  "tool_calls." + strconv.Itoa(i) + ".args." + maskedKey,
				Start:  0,
				Length: len([]rune(RedactedToolArgPlaceholder)),
				Kind:   api.RedactionKindObserverMask,
				Source: api.RedactionSourcePolicy,
			})
		}
	}
	return out, spans
}

// RedactMessage masks terminal input on a copy and records policy spans.
func RedactMessage(msg api.Message) api.Message {
	out := msg
	calls, spans := RedactToolCallArgs(msg.ToolCalls)
	out.ToolCalls = calls
	if msg.ToolResult != nil {
		args, maskedKey := maskArgs(msg.ToolResult.Tool, msg.ToolResult.ToolArgs)
		if maskedKey != "" {
			result := *msg.ToolResult
			result.ToolArgs = args
			out.ToolResult = &result
			spans = append(spans, api.RedactedSpan{Field: "tool_result.tool_args." + maskedKey, Start: 0, Length: len(RedactedToolArgPlaceholder), Kind: api.RedactionKindObserverMask, Source: api.RedactionSourcePolicy})
		}
	}
	if len(spans) > 0 {
		out.HostSecretRedaction = withMaskSpans(msg.HostSecretRedaction, spans)
	}
	return out
}

// withMaskSpans adds observer spans beside what the durable screen recorded.
func withMaskSpans(prior *api.HostSecretRedactionMeta, spans []api.RedactedSpan) *api.HostSecretRedactionMeta {
	merged := spans
	if kept := prior.SpanList(); len(kept) > 0 {
		merged = append(append([]api.RedactedSpan(nil), kept...), spans...)
	}
	unique := make([]api.RedactedSpan, 0, len(merged))
	seen := make(map[api.RedactedSpan]bool)
	for _, span := range merged {
		if !seen[span] {
			unique = append(unique, span)
			seen[span] = true
		}
	}
	return api.NewHostSecretRedactionMeta(unique)
}

// RedactMessages projects a message slice without changing its input.
func RedactMessages(msgs []api.Message) []api.Message {
	if len(msgs) == 0 {
		return msgs
	}
	out := make([]api.Message, len(msgs))
	for i, msg := range msgs {
		out[i] = RedactMessage(msg)
	}
	return out
}

func maskArgs(tool string, args map[string]any) (map[string]any, string) {
	if args == nil {
		return args, ""
	}
	contract, ok := toolcontract.Lookup(strings.TrimSpace(tool))
	if !ok || contract.KeystrokeArg == "" {
		return args, ""
	}
	if _, ok := args[contract.KeystrokeArg]; !ok {
		return args, ""
	}
	out := make(map[string]any, len(args))
	for key, value := range args {
		out[key] = value
	}
	out[contract.KeystrokeArg] = RedactedToolArgPlaceholder
	return out, contract.KeystrokeArg
}
