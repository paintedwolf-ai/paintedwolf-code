package mcp

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// ExtractToolEvidence extracts the structured protocol fields from an MCP tool
// result so evidence recording reads server fields directly instead of scraping text.
func ExtractToolEvidence(res *sdkmcp.CallToolResult) *evidence.MCPContent {
	if res == nil {
		return nil
	}
	out := &evidence.MCPContent{
		StructuredContent: res.StructuredContent,
	}
	for _, c := range res.Content {
		switch t := c.(type) {
		case *sdkmcp.TextContent:
			if t.Text != "" {
				out.Text = append(out.Text, t.Text)
			}
		case *sdkmcp.ResourceLink:
			if u := strings.TrimSpace(t.URI); u != "" {
				out.ResourceURIs = append(out.ResourceURIs, u)
			}
		case *sdkmcp.EmbeddedResource:
			if t.Resource != nil {
				if u := strings.TrimSpace(t.Resource.URI); u != "" {
					out.ResourceURIs = append(out.ResourceURIs, u)
				}
				if t.Resource.Text != "" {
					out.Text = append(out.Text, t.Resource.Text)
				}
			}
		}
	}
	return out
}

// ExtractToolResultText renders an MCP tool result into model-readable text.
func ExtractToolResultText(res *sdkmcp.CallToolResult) string {
	if res == nil {
		return ""
	}
	var parts []string
	var carried []string
	for _, c := range res.Content {
		if tc, ok := c.(*sdkmcp.TextContent); ok {
			if tc.Text != "" {
				parts = append(parts, tc.Text)
			}
			continue
		}
		if note := nonTextContentNote(c); note != "" {
			carried = append(carried, note)
		}
	}
	if len(parts) == 0 {
		if structured := structuredResultJSON(res.StructuredContent); structured != "" {
			parts = append(parts, structured)
		}
	}
	if len(carried) > 0 {
		parts = append(parts, fmt.Sprintf("[non-text content not inlined: %s]", strings.Join(carried, "; ")))
	}
	return strings.Join(parts, "\n")
}

// structuredResultJSON renders structuredContent as compact JSON, or "" when the server
// sent nothing usable. A marshal failure yields "" rather than an error string: the
// caller's contract is the text the model reads, and a Go error message is not it.
func structuredResultJSON(structured any) string {
	if structured == nil {
		return ""
	}
	raw, err := json.Marshal(structured)
	if err != nil {
		return ""
	}
	if s := strings.TrimSpace(string(raw)); s != "" && s != "null" {
		return s
	}
	return ""
}

// nonTextContentNote describes one non-text block by kind and, where the block carries
// them, MIME type and URI. Field reads only — never a guess from the payload.
func nonTextContentNote(c sdkmcp.Content) string {
	switch t := c.(type) {
	case *sdkmcp.ImageContent:
		return describeContent("image", t.MIMEType, "")
	case *sdkmcp.AudioContent:
		return describeContent("audio", t.MIMEType, "")
	case *sdkmcp.ResourceLink:
		return describeContent("resource_link", t.MIMEType, t.URI)
	case *sdkmcp.EmbeddedResource:
		mime, uri := "", ""
		if t.Resource != nil {
			mime, uri = t.Resource.MIMEType, t.Resource.URI
		}
		return describeContent("resource", mime, uri)
	case nil:
		return ""
	default:
		return "content"
	}
}

func describeContent(kind, mime, uri string) string {
	out := kind
	if m := strings.TrimSpace(mime); m != "" {
		out += " " + m
	}
	if u := strings.TrimSpace(uri); u != "" {
		out += " " + u
	}
	return out
}
