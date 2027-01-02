package observability

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRequestLogContinuesPastCapWithoutTruncatingBeginning(t *testing.T) {
	dir := t.TempDir()
	basePath := filepath.Join(dir, "llm-requests.jsonl")
	const capBytes = 3000

	log, err := openJSONLDebugLogWithCap(basePath, capBytes)
	testutil.FailErr(t, "open capped log", err)
	defer log.close()

	const totalRecords = 10
	for i := 1; i <= totalRecords; i++ {
		msg := fmt.Sprintf("request-%02d:%s", i, strings.Repeat("x", 400))
		writeEntryWithRefs(log, "stream", []api.Message{
			{ID: fmt.Sprintf("m-%02d", i), Role: api.MessageRoleUser, Content: msg},
		})
	}

	entries, err := os.ReadDir(dir)
	testutil.FailErr(t, "read capture dir", err)
	var partFiles []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "llm-requests") && strings.HasSuffix(e.Name(), ".jsonl") {
			partFiles = append(partFiles, filepath.Join(dir, e.Name()))
		}
	}
	if len(partFiles) < 2 {
		t.Fatalf("expected capture to continue in multiple part files past %d-byte cap, got %v", capBytes, partFiles)
	}

	var got []llmCaptureEntry
	for _, p := range partFiles {
		info, err := os.Stat(p)
		testutil.FailErr(t, "stat part", err)
		if info.Size() > capBytes {
			t.Fatalf("part %s size %d exceeds cap %d", filepath.Base(p), info.Size(), capBytes)
		}
		got = append(got, readJSONL[llmCaptureEntry](t, p)...)
	}
	if len(got) != totalRecords {
		t.Fatalf("total records across parts = %d, want %d (beginning was lost)", len(got), totalRecords)
	}
	for i, rec := range got {
		wantID := fmt.Sprintf("m-%02d", i+1)
		if len(rec.Messages) != 1 || rec.Messages[0].ID != wantID {
			t.Fatalf("record %d message ID = %+v, want %s", i, rec.Messages, wantID)
		}
	}
}

func TestRepeatedToolAndMessageBodiesStoredOnceAcrossRollover(t *testing.T) {
	dir := t.TempDir()
	basePath := filepath.Join(dir, "llm-requests.jsonl")
	const capBytes = 10000

	log, err := openJSONLDebugLogWithCap(basePath, capBytes)
	testutil.FailErr(t, "open capped log", err)
	defer log.close()

	toolArgBody := "TOOL_ARG_MARKER:" + strings.Repeat("a", bodyRefRunes+400)
	contentPartBody := "CONTENT_PART_MARKER:" + strings.Repeat("b", bodyRefRunes+400)
	fileEditBody := "FILE_EDIT_MARKER:" + strings.Repeat("c", bodyRefRunes+400)
	toolResultBody := "TOOL_RESULT_MARKER:" + strings.Repeat("d", bodyRefRunes+400)

	// Write enough records that the capture rolls over into a second part file
	// while repeating the same large bodies in every record.
	for i := 1; i <= 8; i++ {
		msgs := []api.Message{
			{
				ID:      fmt.Sprintf("u-%d", i),
				Role:    api.MessageRoleUser,
				Content: fmt.Sprintf("turn-%d:%s", i, strings.Repeat("z", 1200)),
				ContentParts: []api.MessageContentPart{
					{Content: contentPartBody, Origin: api.MessageOriginUser},
				},
			},
			{
				ID:   fmt.Sprintf("a-%d", i),
				Role: api.MessageRoleAssistant,
				ToolCalls: []api.ToolCall{
					{
						Name: "command",
						ID:   "call-1",
						Args: map[string]any{"script": toolArgBody},
					},
				},
			},
			{
				ID:      fmt.Sprintf("t-%d", i),
				Role:    api.MessageRoleTool,
				Content: toolResultBody,
				ToolResult: &api.ToolResult{
					Content:  toolResultBody,
					Tool:     "command",
					ToolArgs: map[string]any{"script": toolArgBody},
					FileEdits: []api.FileEditSnapshot{
						{Path: "main.go", After: fileEditBody},
					},
				},
			},
		}
		writeEntryWithRefs(log, "stream", msgs)
	}

	entries, err := os.ReadDir(dir)
	testutil.FailErr(t, "read capture dir", err)
	var allRaw strings.Builder
	partCount := 0
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "llm-requests") && strings.HasSuffix(e.Name(), ".jsonl") {
			partCount++
			raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
			testutil.FailErr(t, "read part", err)
			allRaw.Write(raw)
		}
	}
	if partCount < 2 {
		t.Fatalf("expected rollover into >=2 parts, got %d", partCount)
	}

	combined := allRaw.String()
	for name, body := range map[string]string{
		"tool_arg":     toolArgBody,
		"content_part": contentPartBody,
		"file_edit":    fileEditBody,
		"tool_result":  toolResultBody,
	} {
		count := strings.Count(combined, body)
		if count != 1 {
			t.Errorf("%s body appeared %d times across %d part files, want 1", name, count, partCount)
		}
	}
}
