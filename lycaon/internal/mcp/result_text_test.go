package mcp

import (
	"encoding/base64"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestExtractTextBlocksJoined(t *testing.T) {
	res := &sdkmcp.CallToolResult{Content: []sdkmcp.Content{
		&sdkmcp.TextContent{Text: "first"},
		&sdkmcp.TextContent{Text: "second"},
	}}
	if got := RenderToolResult(res).Body; got != "first\nsecond" {
		t.Fatalf("text = %q", got)
	}
}

// A tool that declares an outputSchema may answer with structuredContent alone; the
// model must still receive that content rather than an empty string.
func TestStructuredOnlyResultIsRendered(t *testing.T) {
	res := &sdkmcp.CallToolResult{
		StructuredContent: map[string]any{"rows": []any{float64(1), float64(2)}},
	}
	got := RenderToolResult(res).Body
	if got == "" {
		t.Fatal("structured-only result rendered as empty")
	}
	if !strings.Contains(got, `"rows"`) {
		t.Fatalf("structured payload missing from %q", got)
	}
}

// Text wins when both are present: the server serialized its own copy, and re-appending
// the structured tree would duplicate the whole payload in the transcript.
func TestTextPreferredOverStructured(t *testing.T) {
	res := &sdkmcp.CallToolResult{
		Content:           []sdkmcp.Content{&sdkmcp.TextContent{Text: "rendered"}},
		StructuredContent: map[string]any{"rows": []any{float64(1)}},
	}
	if got := RenderToolResult(res).Body; got != "rendered" {
		t.Fatalf("text = %q", got)
	}
}

// Binary and referenced content carries no text to inline, but dropping it silently
// reads to the model as a tool that returned nothing.
func TestNonTextContentIsAccountedFor(t *testing.T) {
	rawImage := []byte("IMG-SECRET-PAYLOAD-987654321")
	encodedImage := base64.StdEncoding.EncodeToString(rawImage)
	res := &sdkmcp.CallToolResult{Content: []sdkmcp.Content{
		&sdkmcp.ImageContent{Data: rawImage, MIMEType: "image/png"},
		&sdkmcp.ResourceLink{URI: "file:///tmp/report.pdf", MIMEType: "application/pdf"},
	}}
	got := RenderToolResult(res).Body
	for _, want := range []string{"image/png", "file:///tmp/report.pdf", "not inlined"} {
		if !strings.Contains(got, want) {
			t.Fatalf("result %q missing %q", got, want)
		}
	}
	if strings.Contains(got, string(rawImage)) {
		t.Fatalf("raw image bytes leaked into the transcript: %q", got)
	}
	if strings.Contains(got, encodedImage) {
		t.Fatalf("base64 image bytes leaked into the transcript: %q", got)
	}
}

func TestEmptyResultStaysEmpty(t *testing.T) {
	if got := RenderToolResult(&sdkmcp.CallToolResult{}).Body; got != "" {
		t.Fatalf("empty result = %q", got)
	}
	if got := RenderToolResult(nil).Body; got != "" {
		t.Fatalf("nil result = %q", got)
	}
}

func TestExtractToolEvidence_PreservesProtocolParts(t *testing.T) {
	res := &sdkmcp.CallToolResult{
		Content: []sdkmcp.Content{
			&sdkmcp.TextContent{Text: "summary"},
			&sdkmcp.ResourceLink{URI: "https://docs.example/a"},
			&sdkmcp.EmbeddedResource{Resource: &sdkmcp.ResourceContents{
				URI:  "file:///repo/main.go",
				Text: "package main",
			}},
		},
		StructuredContent: map[string]any{"url": "https://api.example/b"},
	}
	out := RenderToolResult(res)
	if strings.Contains(out.Body, "package main") || out.MCP.StructuredBytes != 0 {
		t.Fatal("unpublished content entered the observation")
	}
	if len(out.MCP.Resources) != 2 {
		t.Fatalf("resources = %v", out.MCP.Resources)
	}
	for i, uri := range []string{"https://docs.example/a", "file:///repo/main.go"} {
		span := out.MCP.Resources[i]
		if out.Body[span.Start:span.End] != uri {
			t.Fatalf("resource %d does not identify its URI", i)
		}
	}
}
