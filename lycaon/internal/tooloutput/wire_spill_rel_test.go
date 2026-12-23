package tooloutput_test

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

func TestIsAgentWireSpillRel(t *testing.T) {
	ok := []string{
		"tool-output/a.txt",
		"tool-output/notes..draft.txt",
		"promote-spills/job-1.json",
		"promote-spills/job-1.paths",
		tooloutput.PromoteSpillPathsRelPath("job-1"),
		"prompt-attachments/uuid-name.txt",
	}
	for _, p := range ok {
		if !tooloutput.IsAgentWireSpillRel(p) {
			t.Fatalf("expected allowlisted %q", p)
		}
	}
	bad := []string{
		"",
		"tool-output",
		"tool-output/",
		"tool-output/../x",
		"../tool-output/a.txt",
		"/tmp/host/tool-output/a.txt",
		settingsoverlay.Rel("host/tool-output/a.txt"),
		"src/main.go",
		"credential-vault.age",
		"scan-results/id.json",
		"evidence/x.jsonl",
	}
	for _, p := range bad {
		if tooloutput.IsAgentWireSpillRel(p) {
			t.Fatalf("expected reject %q", p)
		}
	}
}

func TestAgentWireSpillScopeRelSeatbelt(t *testing.T) {
	host := t.TempDir()
	spillAbs := filepath.Join(host, "tool-output", "a.txt")
	scope, ok := tooloutput.AgentWireSpillScopeRel(host, spillAbs)
	if !ok || scope != "tool-output/a.txt" {
		t.Fatalf("scope=%q ok=%v", scope, ok)
	}
	evidenceAbs := filepath.Join(host, "evidence", "x.jsonl")
	if _, ok := tooloutput.AgentWireSpillScopeRel(host, evidenceAbs); ok {
		t.Fatal("evidence under host must not admit")
	}
}

// A shortened result names its saved copy with exact numbers and keeps the
// handle and notice around it; an address outside the results folder never
// reaches the model.
func TestInjectOutputViewDescribesOnlyASavedResult(t *testing.T) {
	const address = "@output/results/host-1/body.json"
	const content = "[command#1]\n{\"count\":12345678901234567890,\"wire_spill_path\":\"tool-output/a.txt\"}\n\nCode: TOOL_OUTPUT_TRUNCATED"
	decode := func(text string) map[string]any {
		t.Helper()
		prefix, body, suffix, ok := hostmarker.SplitToolJSONBody(text)
		if !ok || prefix != "[command#1]\n" || suffix != "\n\nCode: TOOL_OUTPUT_TRUNCATED" {
			t.Fatalf("framing changed: prefix=%q suffix=%q", prefix, suffix)
		}
		decoder := json.NewDecoder(strings.NewReader(body))
		decoder.UseNumber()
		var out map[string]any
		testutil.FailErr(t, "decode wire body", decoder.Decode(&out))
		return out
	}
	cut := decode(tooloutput.InjectOutputView(content, tooloutput.OutputViewMetadata{
		OutputPath: address, Representation: "json", RetainedBytes: 100, OriginalBytes: 900,
	}))
	want := map[string]any{
		"count": json.Number("12345678901234567890"), "output_path": address, "output_representation": "json",
		"output_complete": false, "output_bytes": json.Number("100"), "original_bytes": json.Number("900"),
	}
	if !reflect.DeepEqual(cut, want) {
		t.Fatalf("cut view = %#v, want %#v", cut, want)
	}
	whole := decode(tooloutput.InjectOutputView(content, tooloutput.OutputViewMetadata{OutputPath: address, Complete: true, OriginalBytes: 900}))
	if _, stated := whole["original_bytes"]; stated || whole["output_complete"] != true {
		t.Fatalf("complete view = %#v", whole)
	}
	for _, path := range []string{"", "/tmp/results/host-1/body.json", "@output/results//body.json", "@output/results/../body.json", "@output/results/a/b/body.json", "@output/results/host-1/other.json"} {
		if got := tooloutput.InjectOutputView(content, tooloutput.OutputViewMetadata{OutputPath: path}); got != content {
			t.Errorf("address %q reached the result: %q", path, got)
		}
	}
	if got := tooloutput.InjectOutputView("plain text", tooloutput.OutputViewMetadata{OutputPath: address}); got != "plain text" {
		t.Errorf("text result = %q", got)
	}
}
