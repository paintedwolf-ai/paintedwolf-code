package transcript

import (
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/pkg/api"
)

const maxCommandProjectionBytes = 256 << 10

// projectCommandResult separates host result text from its transport metadata.
func projectCommandResult(message api.Message, parts []api.MessageContentPart) []api.MessageContentPart {
	if message.Role != api.MessageRoleTool || message.Origin != api.MessageOriginTool || message.ToolResult == nil || len(parts) != 1 {
		return parts
	}
	part := parts[0]
	result := message.ToolResult
	if part.Origin != api.MessageOriginTool || part.Authority.Effective() != api.ContentAuthorityNone || !toolpresentation.CommandResultProjectsStreams(result.Tool) || len(part.Content) > maxCommandProjectionBytes {
		return parts
	}
	// Do not re-expand an already-truncated command result into multi-part fenced
	// markdown that would exceed the session's effective tool result byte cap.
	for _, fb := range result.Feedback {
		if fb.Code == "TOOL_OUTPUT_TRUNCATED" || fb.Code == "TOOL_OUTPUT_SPILL_CAPPED" {
			return parts
		}
	}
	if !commandReceiptBound(result) {
		return parts
	}
	receipt := result.CommandProgram
	handles, body := resultHandles(message, part.Content)
	state, suffix, ok := toolpresentation.DecodeCommandResult(body, receipt)
	if !ok {
		return parts
	}
	encoded, feedback, ok := state.Presentation(message.ID, receipt)
	if !ok {
		return parts
	}
	out := make([]api.MessageContentPart, 0, 5)
	appendText := func(source, label, text string) {
		if text == "" {
			return
		}
		next := part
		next.Source = source
		next.Content = label + text
		out = append(out, next)
	}
	appendText("command_refusal", "Command refusal:\n", feedback)
	appendText("command_metadata", "Command result metadata:\n", strings.Join(append(handles, string(encoded)), "\n"))
	appendStream := func(source, label, text string) {
		if text == "" {
			return
		}
		fence := sourceFence(text)
		appendText(source, label+"\n"+fence+"\n", text+"\n"+fence)
	}
	for _, job := range state.EndedJobs {
		appendStream("command_ended_job", "Ended job "+job.Handle+":", ansi.Strip(job.Report))
	}
	stdout, stderr := state.Streams()
	appendStream("command_stderr", "Command stderr:", stderr)
	appendStream("command_stdout", "Command stdout:", stdout)
	appendText("result_suffix", "", suffix)
	if strings.TrimSpace(suffix) != "" && len(ProjectContentParts(message.Role, out)) > len(ProjectContentParts(message.Role, parts)) {
		return parts
	}
	return out
}
