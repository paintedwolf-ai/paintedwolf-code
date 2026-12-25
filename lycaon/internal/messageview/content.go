package messageview

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/actioncard"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/pkg/api"
)

const InlineContentBytes = 8192
const InlineArgumentsBytes = 4096

// ContentReference identifies the screened text revision.
func ContentReference(field, callID, text string) api.ChatContentReference {
	hash := sha256.Sum256([]byte(text))
	return api.ChatContentReference{Field: field, ToolCallID: callID, SHA256: hex.EncodeToString(hash[:]), TotalRunes: utf8.RuneCountInString(text), SizeBytes: len(text)}
}

// projectedContent carries the compacted wire message alongside the screened
// pre-compaction argument maps so action presenters never read compacted args.
type projectedContent struct {
	msg        api.Message
	callArgs   []map[string]any
	resultArgs map[string]any
}

// contentBodies says how a projection carries bodies over the inline limit.
type contentBodies int

const (
	// referencedBodies leaves an oversized body to a later read of its reference.
	referencedBodies contentBodies = iota
	// wholeBodies carries every body, for a reader that cannot follow references.
	wholeBodies
)

// projectContent keeps ordinary interactions ready and references oversized
// bodies unless the reader needs them whole.
func projectContent(msg api.Message, bodies contentBodies) projectedContent {
	out := msg
	var callArgs []map[string]any
	if len(out.ToolCalls) != 0 {
		out.ToolCalls = append([]api.ToolCall(nil), out.ToolCalls...)
		callArgs = make([]map[string]any, len(out.ToolCalls))
		for i := range out.ToolCalls {
			call := &out.ToolCalls[i]
			if call.ArgsRef == nil {
				callArgs[i] = call.Args
				call.DisplayTitle = toolpresentation.Title(call.Name, call.Args)
				if bodies == referencedBodies {
					call.Args, call.ArgsRef = argumentPreview(call.Name, call.ID, call.Args, "tool_calls."+strconv.Itoa(i)+".args", out.HostSecretRedaction)
				}
			}
			call.ExtraContent = nil
		}
	}
	var resultArgs map[string]any
	if out.ToolResult != nil {
		result := *out.ToolResult
		result.ToolArgs, _ = maskArgs(result.Tool, result.ToolArgs)
		if result.ToolArgsRef == nil {
			resultArgs = result.ToolArgs
			subject := result.DisplaySubject
			if subject == "" && result.Visual != nil {
				subject = result.Visual.Caption
			}
			result.DisplayTitle = toolpresentation.SubjectTitle(result.Tool, result.ToolArgs, subject)
			if bodies == referencedBodies {
				result.ToolArgs, result.ToolArgsRef = argumentPreview(result.Tool, result.ToolCallID, result.ToolArgs, "tool_result.tool_args", out.HostSecretRedaction)
			}
		}
		if bodies == referencedBodies && result.ContentRef == nil && len(result.Content) > InlineContentBytes && !protectedOutput(result.Tool) {
			text, spans := readableContent(result.Content, contentSpans(msg, "tool_result.content"))
			ref := prepareContentReference("tool_output", result.ToolCallID, text, spans)
			result.ContentRef = &ref
			result.Content = ""
		}
		out.ToolResult = &result
		// Tool output is carried only by ToolResult; portable command programs
		// also keep inline content on the message for API consumers.
		out.Content, out.ContentParts = "", nil
		if toolcontract.ProgramResultTool(result.Tool) || result.CommandProgram != nil {
			out.Content = result.Content
		}
	}
	return projectedContent{msg: out, callArgs: callArgs, resultArgs: resultArgs}
}

func argumentPreview(tool, callID string, args map[string]any, prefix string, meta *api.HostSecretRedactionMeta) (map[string]any, *api.ChatContentReference) {
	body, err := json.Marshal(args)
	if err != nil || len(body) <= InlineArgumentsBytes {
		return args, nil
	}
	text, spans, err := argumentContent(args, prefix, meta)
	if err != nil {
		return args, nil
	}
	ref := prepareContentReference("tool_args", callID, text, spans)
	// The host subtitle carries orientation; the reader carries exact arguments.
	// Python keeps bounded display projections of its title-bearing fields so
	// oversized scripts or purposes stay compact without losing their title or
	// masking a late redaction.
	preview := map[string]any{}
	for _, key := range toolpresentation.PreviewTitleKeys(tool) {
		raw, ok := args[key].(string)
		if !ok || len(fieldMarks(meta, prefix+"."+key)) > 0 {
			continue
		}
		if bounded := actioncard.BoundPythonTitleValue(raw); bounded != "" {
			preview[key] = bounded
		}
	}
	return preview, &ref
}

var ErrContentNotFound = errors.New("chat content not found")

// RetainedContent uses the same observer mask as the transcript, before previewing.
func RetainedContent(msg api.Message, field, callID string) (string, []api.RedactedSpan, error) {
	msg = RedactMessage(ProjectLegacyTruncation(msg))
	switch field {
	case "content":
		if callID != "" {
			return "", nil, ErrContentNotFound
		}
		return msg.Content, contentSpans(msg, "content"), nil
	case "tool_output":
		if msg.ToolResult == nil || msg.ToolResult.ToolCallID != callID || protectedOutput(msg.ToolResult.Tool) {
			return "", nil, ErrContentNotFound
		}
		text, spans := readableContent(msg.ToolResult.Content, contentSpans(msg, "tool_result.content"))
		return text, spans, nil
	case "tool_args":
		for i, call := range msg.ToolCalls {
			if call.ID == callID {
				return argumentContent(call.Args, "tool_calls."+strconv.Itoa(i)+".args", msg.HostSecretRedaction)
			}
		}
		if msg.ToolResult != nil && msg.ToolResult.ToolCallID == callID {
			return argumentContent(msg.ToolResult.ToolArgs, "tool_result.tool_args", msg.HostSecretRedaction)
		}
	}
	return "", nil, ErrContentNotFound
}

func protectedOutput(tool string) bool {
	return toolcontract.IsOwner(tool, toolcontract.OwnerSecrets)
}

func contentSpans(msg api.Message, field string) []api.RedactedSpan {
	var spans []api.RedactedSpan
	for _, span := range msg.HostSecretRedaction.SpanList() {
		if span.Field == field {
			spans = append(spans, span)
		}
	}
	return spans
}
