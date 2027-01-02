package sessionadmin

import (
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func renderTranscriptMarkdown(t *testing.T, messages []wire.Message, opts transcriptMarkdownOpts) string {
	t.Helper()
	var b strings.Builder
	writeMarkdownPreamble(&b, opts)
	testutil.FailErr(t, "write messages", writeMarkdownMessages(&b, messages))
	return b.String()
}

// A result is quoted whole, and nothing in it ends its own code block.
func TestRenderTranscriptMarkdownQuotesResultsWhole(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{
		"long":            strings.Repeat("line of output é\n", 4000),
		"fenced":          "before\n```go\nfmt.Println(1)\n```\nafter",
		"longer fence":    "````md\n```\ninner\n```\n````",
		"ends in ticks":   "echo `date`",
		"blank last line": "one\n\n",
		"empty":           "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			md := renderTranscriptMarkdown(t, []wire.Message{
				{
					Role: wire.MessageRoleTool, Visibility: wire.MessageVisibilityTranscript,
					ToolResult: &wire.ToolResult{Tool: "read", ToolCallID: "c1", Content: content},
				},
				{Role: wire.MessageRoleUser, Content: "next", Visibility: wire.MessageVisibilityTranscript},
			}, transcriptMarkdownOpts{SessionID: "s"})
			_, block, found := strings.Cut(md, "> tool: read\n\n")
			if !found {
				t.Fatalf("result missing: %.200s", md)
			}
			fence, block, _ := strings.Cut(block, "\n")
			quoted, rest, closed := cutAtClosingFence(block, fence)
			if len(fence) < 3 || strings.Trim(fence, "`") != "" || !closed {
				t.Fatalf("result has no closed code block, fence %q", fence)
			}
			if strings.TrimSuffix(quoted, "\n") != strings.TrimSuffix(content, "\n") {
				t.Fatalf("block holds %d bytes, want %d", len(quoted), len(content))
			}
			if rest != "\n## You\n\nnext\n\n" {
				t.Fatalf("text after the block = %q", rest)
			}
		})
	}
}

// cutAtClosingFence ends a block where CommonMark does: at the first line that
// holds only backticks, at least as many as opened it.
func cutAtClosingFence(block, fence string) (quoted, rest string, closed bool) {
	at := 0
	for line := range strings.Lines(block) {
		if ticks := strings.TrimSpace(line); len(ticks) >= len(fence) && strings.Trim(ticks, "`") == "" {
			return block[:at], block[at+len(line):], true
		}
		at += len(line)
	}
	return "", "", false
}

func TestRenderTranscriptMarkdownDropsInternalRowsAndLabelsRoles(t *testing.T) {
	t.Parallel()
	msgs := []wire.Message{
		{Role: wire.MessageRoleUser, Content: "hello", Visibility: wire.MessageVisibilityTranscript},
		{Role: wire.MessageRoleAssistant, Content: "hi\n\n```go\nfmt.Println(1)\n```", Visibility: wire.MessageVisibilityTranscript},
		{
			Role:       wire.MessageRoleAssistant,
			ToolCalls:  []wire.ToolCall{{ID: "c1", Name: "read"}},
			Visibility: wire.MessageVisibilityTranscript,
		},
		{
			Role:       wire.MessageRoleTool,
			Content:    "file body",
			ToolResult: &wire.ToolResult{Tool: "read", ToolCallID: "c1", Content: "file body"},
			Visibility: wire.MessageVisibilityTranscript,
		},
		{Role: wire.MessageRoleUser, Content: "hidden nudge", Visibility: wire.MessageVisibilityInternal},
	}
	md := renderTranscriptMarkdown(t, msgs, transcriptMarkdownOpts{
		Title:      "Demo Chat",
		SessionID:  "abcdef12-3456-7890",
		ExportedAt: time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC),
	})
	if !strings.Contains(md, "# Demo Chat") {
		t.Fatalf("missing title header: %s", md)
	}
	if !strings.Contains(md, "## You") || !strings.Contains(md, "hello") {
		t.Fatalf("missing user turn: %s", md)
	}
	if !strings.Contains(md, "## Assistant") || !strings.Contains(md, "```go") {
		t.Fatalf("missing assistant / code fence: %s", md)
	}
	if !strings.Contains(md, "> tool: read") {
		t.Fatalf("missing tool summary: %s", md)
	}
	if strings.Contains(md, "hidden nudge") {
		t.Fatalf("internal row leaked: %s", md)
	}
	if !strings.Contains(md, "Exported: 2026-07-28T12:00:00Z") {
		t.Fatalf("missing export timestamp: %s", md)
	}
}

// The export holds exactly the kinds shown to a person that belong to the
// conversation, and the cards of workers.
func TestRenderTranscriptMarkdownExportsConversationShownToPerson(t *testing.T) {
	t.Parallel()
	for _, kind := range wire.AllMessageKindValues() {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			content := "row of kind " + string(kind)
			md := renderTranscriptMarkdown(t, []wire.Message{{
				Role: wire.MessageRoleUser, Kind: kind, Content: content, Visibility: wire.MessageVisibilityTranscript,
			}}, transcriptMarkdownOpts{SessionID: "s"})
			want := !kind.HiddenFromPerson() && !kind.ExcludedFromModelHistory() || kind == wire.MessageKindWorkerCard
			if exported := strings.Contains(md, content); exported != want {
				t.Fatalf("exported = %t, want %t (hidden from person %t, excluded from model history %t):\n%s",
					exported, want, kind.HiddenFromPerson(), kind.ExcludedFromModelHistory(), md)
			}
		})
	}
}

func TestRenderTranscriptMarkdownHidesDraftProseButKeepsActions(t *testing.T) {
	t.Parallel()
	msgs := []wire.Message{
		{
			Role:        wire.MessageRoleAssistant,
			Kind:        wire.MessageKindDraft,
			DraftStatus: wire.DraftStatusStep,
			Content:     "private orchestration prose",
			ToolCalls:   []wire.ToolCall{{ID: "c1", Name: "read"}},
			Visibility:  wire.MessageVisibilityTranscript,
		},
		{
			Role:       wire.MessageRoleAssistant,
			ToolCalls:  []wire.ToolCall{{ID: "c-note", Name: "surface_note"}},
			Visibility: wire.MessageVisibilityTranscript,
		},
		{
			Role:       wire.MessageRoleTool,
			Content:    `{"status":"noted"}`,
			ToolResult: &wire.ToolResult{Tool: "surface_note", ToolCallID: "c-note", Content: `{"status":"noted"}`},
			Visibility: wire.MessageVisibilityTranscript,
		},
		{
			Role:       wire.MessageRoleAssistant,
			Kind:       wire.MessageKindAgentNote,
			Content:    "visible verified note",
			Visibility: wire.MessageVisibilityTranscript,
		},
		{
			Role:        wire.MessageRoleAssistant,
			Kind:        wire.MessageKindDraft,
			DraftStatus: wire.DraftStatusRejected,
			Content:     "rejected private attempt",
			ToolCalls:   []wire.ToolCall{{ID: "c2", Name: "grep"}},
			Visibility:  wire.MessageVisibilityTranscript,
		},
		{
			Role:       wire.MessageRoleTool,
			Content:    "match",
			ToolResult: &wire.ToolResult{Tool: "grep", ToolCallID: "c2", Content: "match"},
			Visibility: wire.MessageVisibilityTranscript,
		},
		{
			Role:        wire.MessageRoleAssistant,
			Kind:        wire.MessageKindDraft,
			DraftStatus: wire.DraftStatusCommitted,
			Content:     "accepted final answer",
			Visibility:  wire.MessageVisibilityTranscript,
		},
	}
	md := renderTranscriptMarkdown(t, msgs, transcriptMarkdownOpts{Title: "Demo", SessionID: "s1"})
	if strings.Contains(md, "private orchestration prose") || strings.Contains(md, "rejected private attempt") {
		t.Fatalf("draft prose leaked into Markdown export: %s", md)
	}
	if !strings.Contains(md, "> tool: read") {
		t.Fatalf("draft action missing from Markdown export: %s", md)
	}
	if !strings.Contains(md, "> tool: grep") {
		t.Fatalf("rejected draft action missing from Markdown export: %s", md)
	}
	if !strings.Contains(md, "accepted final answer") {
		t.Fatalf("accepted answer missing from Markdown export: %s", md)
	}
	if strings.Contains(md, "surface_note") || strings.Contains(md, `{"status":"noted"}`) {
		t.Fatalf("surface_note transport leaked into Markdown export: %s", md)
	}
	if !strings.Contains(md, "visible verified note") {
		t.Fatalf("agent note missing from Markdown export: %s", md)
	}
}

func TestSanitizeTranscriptExportFilename(t *testing.T) {
	t.Parallel()
	got := sanitizeTranscriptExportFilename(`My / weird\title`, "abcdef12-3456-7890", "md")
	if got != "My-weird-title-abcdef12.md" {
		t.Fatalf("got %q", got)
	}
	got = sanitizeTranscriptExportFilename("", "xyz", "json")
	if got != "session-xyz.json" {
		t.Fatalf("empty title got %q", got)
	}
}
