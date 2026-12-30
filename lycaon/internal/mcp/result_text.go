package mcp

import (
	"encoding/json"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// RenderToolResult records offsets while writing the visible protocol fields.
func RenderToolResult(res *sdkmcp.CallToolResult) evidence.ToolOutput {
	if res == nil {
		return evidence.ToolOutput{}
	}
	var parts []string
	var carried []sdkmcp.Content
	for _, c := range res.Content {
		if tc, ok := c.(*sdkmcp.TextContent); ok {
			if tc.Text != "" {
				parts = append(parts, tc.Text)
			}
		} else if c != nil {
			carried = append(carried, c)
		}
	}
	var body strings.Builder
	var fields evidence.MCPContent
	if len(parts) == 0 {
		body.WriteString(structuredResultJSON(res.StructuredContent))
		fields.StructuredBytes = body.Len()
	} else {
		body.WriteString(strings.Join(parts, "\n"))
	}
	if len(carried) > 0 {
		if body.Len() > 0 {
			body.WriteByte('\n')
		}
		body.WriteString("[non-text content not inlined: ")
		for i, c := range carried {
			if i != 0 {
				body.WriteString("; ")
			}
			kind, mime, uri := contentDescription(c)
			body.WriteString(kind)
			if m := strings.TrimSpace(mime); m != "" {
				body.WriteString(" " + m)
			}
			if u := strings.TrimSpace(uri); u != "" {
				body.WriteByte(' ')
				start := body.Len()
				body.WriteString(u)
				fields.Resources = append(fields.Resources, evidence.ResourceSpan{Start: start, End: body.Len()})
			}
		}
		body.WriteByte(']')
	}
	return evidence.ToolOutput{Body: body.String(), MCP: &fields}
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

func contentDescription(c sdkmcp.Content) (kind, mime, uri string) {
	switch t := c.(type) {
	case *sdkmcp.ImageContent:
		return "image", t.MIMEType, ""
	case *sdkmcp.AudioContent:
		return "audio", t.MIMEType, ""
	case *sdkmcp.ResourceLink:
		return "resource_link", t.MIMEType, t.URI
	case *sdkmcp.EmbeddedResource:
		if t.Resource != nil {
			return "resource", t.Resource.MIMEType, t.Resource.URI
		}
		return "resource", "", ""
	default:
		return "content", "", ""
	}
}
