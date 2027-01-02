package sessionadmin

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/lycaon/lycaon/internal/sourcecomparison"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/workercompletionxml"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const exportTitleMaxRunes = 80

// transcriptMarkdownOpts configures the human-readable export preamble.
type transcriptMarkdownOpts struct {
	Title      string
	SessionID  string
	ExportedAt time.Time
}

// writeMarkdownPreamble names the exported conversation.
func writeMarkdownPreamble(b *strings.Builder, opts transcriptMarkdownOpts) {
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = "session"
	}
	fmt.Fprintf(b, "# %s\n\n", title)
	fmt.Fprintf(b, "- Session: `%s`\n", strings.TrimSpace(opts.SessionID))
	fmt.Fprintf(b, "- Exported: %s\n\n", opts.ExportedAt.UTC().Format(time.RFC3339))
}

// writeMarkdownMessages turns the conversation shown to a person into Markdown.
func writeMarkdownMessages(b *strings.Builder, messages []wire.Message) error {
	for _, msg := range messagesForMarkdownExport(messages) {
		switch msg.Role {
		case wire.MessageRoleUser:
			b.WriteString("## You\n\n")
			writeBody(b, msg.Content)
		case wire.MessageRoleAssistant:
			b.WriteString("## Assistant\n\n")
			if len(msg.ToolCalls) > 0 {
				for _, tc := range msg.ToolCalls {
					name := strings.TrimSpace(tc.Name)
					if name == "" {
						name = "tool"
					}
					fmt.Fprintf(b, "> tool: %s\n\n", name)
				}
			}
			writeBody(b, msg.Content)
		case wire.MessageRoleTool:
			name := "tool"
			if msg.ToolResult != nil && strings.TrimSpace(msg.ToolResult.Tool) != "" {
				name = strings.TrimSpace(msg.ToolResult.Tool)
			}
			fmt.Fprintf(b, "> tool: %s\n\n", name)
			body := msg.Content
			if msg.ToolResult != nil && strings.TrimSpace(msg.ToolResult.Content) != "" {
				body = msg.ToolResult.Content
			}
			writeFence(b, "", body)
			writeWorkerResult(b, msg.WorkerSummary)
			if err := writeFileChanges(b, msg.ToolResult); err != nil {
				return err
			}
		case wire.MessageRoleSystem:
			b.WriteString("## System\n\n")
			writeBody(b, msg.Content)
		default:
			fmt.Fprintf(b, "## %s\n\n", string(msg.Role))
			writeBody(b, msg.Content)
		}
	}
	return nil
}

// writeWorkerResult puts what a worker reported under the call that started it.
func writeWorkerResult(b *strings.Builder, worker *wire.WorkerSummaryMeta) {
	if worker == nil {
		return
	}
	text := worker.Envelope
	facts := []string{cmp.Or(strings.TrimSpace(worker.WorkerName), worker.AgentType), string(worker.Status)}
	if report, ok := workercompletionxml.Unmarshal(worker.Envelope); ok {
		parts := []string{string(report.PolicyNotice), string(report.Summary), string(report.TaskResult), string(report.ReportJSON), string(report.RejectedJSON), string(report.DecisionRequestJSON), string(report.ProofJSON)}
		text = strings.Join(slices.DeleteFunc(parts, func(part string) bool { return strings.TrimSpace(part) == "" }), "\n\n")
		if report.MergeStatus != "" {
			facts = append(facts, "merge "+report.MergeStatus)
		}
		if report.HintCode != "" {
			facts = append(facts, "hint "+report.HintCode)
		}
	}
	fmt.Fprintf(b, "> worker: %s\n\n", strings.Join(facts, ", "))
	writeFence(b, "", text)
}

// writeFileChanges puts every change recorded with a result under it.
func writeFileChanges(b *strings.Builder, result *wire.ToolResult) error {
	if result == nil {
		return nil
	}
	edits, omitted := result.FileEdits, result.FileEditsOmitted
	if promotion := result.OverlayPromotion; promotion != nil {
		edits, omitted = slices.Concat(edits, promotion.Files), omitted+promotion.FilesOmitted
	}
	for _, edit := range edits {
		patch, err := sourcecomparison.Patch(edit)
		if err != nil {
			return fmt.Errorf("export change to %s: %w", edit.Path, err)
		}
		fmt.Fprintf(b, "> file: %s\n\n", edit.Path)
		writeFence(b, "diff", patch)
	}
	if omitted > 0 {
		fmt.Fprintf(b, "> more files changed: %d\n\n", omitted)
	}
	return nil
}

// messagesForMarkdownExport keeps the conversation a person sees: a row's kind
// must be shown to people and belong to the conversation (its model_history). A
// worker's card belongs to it too: the model has its report from elsewhere.
// Internal rows and uncommitted draft prose are removed; visible tool calls and
// results retain their transcript order.
func messagesForMarkdownExport(messages []wire.Message) []wire.Message {
	out := make([]wire.Message, 0, len(messages))
	for _, msg := range messages {
		if msg.Kind.HiddenFromPerson() || msg.Kind.ExcludedFromModelHistory() && msg.Kind != wire.MessageKindWorkerCard {
			continue
		}
		if wire.IsInternalTranscriptMessage(msg) {
			continue
		}
		if msg.Role == wire.MessageRoleTool && msg.ToolResult != nil && isMarkdownExportHiddenTool(msg.ToolResult.Tool) {
			continue
		}
		if msg.Role == wire.MessageRoleAssistant && len(msg.ToolCalls) > 0 {
			calls := make([]wire.ToolCall, 0, len(msg.ToolCalls))
			for _, call := range msg.ToolCalls {
				if !isMarkdownExportHiddenTool(call.Name) {
					calls = append(calls, call)
				}
			}
			msg.ToolCalls = calls
		}
		if msg.Role == wire.MessageRoleAssistant && msg.Kind == wire.MessageKindDraft && msg.DraftStatus != wire.DraftStatusCommitted {
			msg.Content = ""
		}
		if msg.Role == wire.MessageRoleAssistant && strings.TrimSpace(msg.Content) == "" && len(msg.ToolCalls) == 0 {
			continue
		}
		out = append(out, msg)
	}
	return out
}

func isMarkdownExportHiddenTool(name string) bool {
	r, retired := toolcontract.Retired(name)
	return retired && r.ContentContract == "paintedwolf.markdown_note"
}

// sanitizeTranscriptExportFilename builds "<title>-<short-id>.<ext>".
func sanitizeTranscriptExportFilename(title, sessionID, ext string) string {
	base := sanitizeExportTitle(title)
	short := strings.TrimSpace(sessionID)
	if len(short) > 8 {
		short = short[:8]
	}
	if short == "" {
		short = "session"
	}
	ext = strings.ToLower(strings.TrimSpace(ext))
	if ext == "" {
		ext = "md"
	}
	ext = strings.TrimPrefix(ext, ".")
	return fmt.Sprintf("%s-%s.%s", base, short, ext)
}

func sanitizeExportTitle(title string) string {
	title = strings.TrimSpace(title)
	if title == "" {
		title = "session"
	}
	var b strings.Builder
	prevDash := false
	for _, r := range title {
		switch {
		case r == '/' || r == '\\' || r == 0:
			if !prevDash && b.Len() > 0 {
				b.WriteRune('-')
				prevDash = true
			}
		case unicode.IsControl(r):
			continue
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			prevDash = false
		case r == '-' || r == '_' || r == '.':
			if !prevDash && b.Len() > 0 {
				b.WriteRune('-')
				prevDash = true
			}
		case unicode.IsSpace(r):
			if !prevDash && b.Len() > 0 {
				b.WriteRune('-')
				prevDash = true
			}
		default:
			if !prevDash && b.Len() > 0 {
				b.WriteRune('-')
				prevDash = true
			}
		}
		if runeCount(b.String()) >= exportTitleMaxRunes {
			break
		}
	}
	out := strings.Trim(b.String(), "-._")
	if out == "" {
		return "session"
	}
	return out
}

func writeBody(b *strings.Builder, content string) {
	content = strings.TrimRight(content, "\n")
	if content == "" {
		b.WriteString("\n")
		return
	}
	b.WriteString(content)
	b.WriteString("\n\n")
}

// writeFence quotes content whole. The fence is longer than any run of
// backticks inside, so nothing in the content can close it.
func writeFence(b *strings.Builder, language, content string) {
	longest, run := 0, 0
	for _, r := range content {
		if r != '`' {
			run = 0
			continue
		}
		run++
		longest = max(longest, run)
	}
	fence := strings.Repeat("`", max(3, longest+1))
	b.WriteString(fence + language + "\n" + content)
	if !strings.HasSuffix(content, "\n") {
		b.WriteByte('\n')
	}
	b.WriteString(fence + "\n\n")
}

func runeCount(s string) int {
	return len([]rune(s))
}
