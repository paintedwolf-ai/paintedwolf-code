package transcript

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/pkg/api"
)

// projectSourceText separates retained source bytes from their result coordinates.
func projectSourceText(message api.Message, parts []api.MessageContentPart) []api.MessageContentPart {
	if message.Role != api.MessageRoleTool || message.Origin != api.MessageOriginTool || message.ToolResult == nil ||
		message.ToolResult.Outcome != api.ToolResultOutcomeCompleted || len(parts) != 1 {
		return parts
	}
	part := parts[0]
	if part.Origin != api.MessageOriginTool || part.Authority.Effective() != api.ContentAuthorityNone {
		return parts
	}
	if !toolcontract.IsClass(message.ToolResult.Tool, toolcontract.ClassSourceExcerptProjection) {
		return parts
	}
	switch message.ToolResult.Tool {
	case toolcontract.RecordedRecall:
		return projectRecallText(message, part, parts)
	case toolcontract.ToolSourceHistory:
		return projectSourceHistoryVersion(message, part, parts)
	}
	return parts
}

// resultHandles splits the leading tags of the result's own handles from its body.
func resultHandles(message api.Message, body string) ([]string, string) {
	var tags []string
	for {
		tag, rest := hostmarker.SplitEvidenceHandleTag(body)
		if tag == "" || !slices.Contains(message.EvidenceHandles, hostmarker.EvidenceTagHandle(tag)) {
			return tags, body
		}
		tags = append(tags, strings.TrimSpace(tag))
		body = rest
	}
}

// projectSourceHistoryVersion presents a retained version's original source bytes.
func projectSourceHistoryVersion(message api.Message, part api.MessageContentPart, parts []api.MessageContentPart) []api.MessageContentPart {
	handles, body := resultHandles(message, part.Content)
	projected, ok := toolpresentation.ProjectSourceHistoryVersion(body)
	if !ok {
		return parts
	}
	source := sourceText{projected, strings.Join(handles, " ")}
	return sourceParts(part, "source_history_metadata", handles, projected.Metadata, []sourceText{source}, projected.Suffix)
}

type sourceText struct {
	toolpresentation.SourceVersion
	handle string
}

func (s sourceText) label() string {
	label := "File contents"
	if s.Path != "" {
		label += fmt.Sprintf(" %q", s.Path)
	}
	if s.Version != "" {
		label += fmt.Sprintf(" at version %q", s.Version)
	}
	label += fmt.Sprintf(" (lines %d–%d)", s.Start, s.End)
	if s.handle != "" {
		label += fmt.Sprintf("; evidence %q", s.handle)
	}
	return label + ":"
}

// sourceParts emits result metadata followed by one fenced part per source block, in metadata order.
func sourceParts(part api.MessageContentPart, metadataSource string, handles []string, metadata []byte, sources []sourceText, suffix string) []api.MessageContentPart {
	out := make([]api.MessageContentPart, 0, len(sources)+1)
	part.Source = metadataSource
	part.Content = "Tool result metadata:\n" + strings.Join(append(handles, string(metadata)), "\n")
	out = append(out, part)
	for _, source := range sources {
		fence := sourceFence(source.Text)
		part.Source = "source"
		part.Content = source.label() + "\n" + fence + "\n" + source.Text + "\n" + fence
		out = append(out, part)
	}
	if strings.TrimSpace(suffix) != "" {
		part.Source = "result_suffix"
		part.Content = suffix
		out = append(out, part)
	}
	return out
}

func sourceFence(source string) string {
	var ticks, tildes, tickRun, tildeRun int
	for _, char := range source {
		if char == '`' {
			tickRun++
			ticks = max(ticks, tickRun)
		} else {
			tickRun = 0
		}
		if char == '~' {
			tildeRun++
			tildes = max(tildes, tildeRun)
		} else {
			tildeRun = 0
		}
	}
	if ticks <= tildes {
		return strings.Repeat("`", max(3, ticks+1))
	}
	return strings.Repeat("~", max(3, tildes+1))
}
