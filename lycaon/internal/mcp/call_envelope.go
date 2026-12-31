package mcp

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/registered"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/tools/safecmd"
)

// shapeMCPOutput applies the per-call output cap.
func shapeMCPOutput(providerID, toolName, text string) (string, error) {
	max := int(safecmd.MCPCaps().InputBytes)
	if max <= 0 || len(text) <= max {
		return text, nil
	}
	qualified := QualifiedToolName(providerID, toolName)
	previewCap := safecmd.MCPZoomBytes
	if previewCap <= 0 {
		previewCap = 64 << 10
	}
	var parsed any
	isJSON := json.Unmarshal([]byte(text), &parsed) == nil
	note := "MCP CallTool result exceeded the host output-size cap; non-JSON preview only."
	if isJSON {
		note = "MCP CallTool result exceeded the host output-size cap; preview only."
	}
	shapeWithPreview := func(limit int) (string, error) {
		preview := runeclamp.CutBytes(text, limit)
		return safecmd.Shape(safecmd.ShapeInput{
			Tool:      qualified,
			Truncated: true,
			Banner:    fmt.Sprintf("MCP result truncated at %d bytes (was %d).", max, len(text)),
			Value: map[string]any{
				"truncated":      true,
				"original_bytes": len(text),
				"cap_bytes":      max,
				"preview":        preview,
				"json":           isJSON,
				"note":           note,
			},
		})
	}
	out, err := shapeWithPreview(min(len(text), previewCap))
	if err == nil && len(out) <= max {
		return out, nil
	}
	if err == nil {
		// Control characters and quotes expand under JSON encoding; binary-search
		// the longest valid UTF-8 preview whose finished JSON stays within max.
		lo, hi := 0, min(len(text), previewCap)
		best := ""
		for lo <= hi {
			mid := lo + (hi-lo)/2
			candidate, candErr := shapeWithPreview(mid)
			if candErr == nil && len(candidate) <= max {
				best = candidate
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		if best != "" {
			return best, nil
		}
	}
	// Preserve the output cap.
	return runeclamp.FitBytesWithMarker(text, max, runeclamp.TruncatedSuffix), nil
}

// MCPServerCodePrefix namespaces a server-declared reject code.
const MCPServerCodePrefix = "MCP_SERVER_"

// declaredMCPRejectCode returns the policy code a server error raises and the
// server's namespaced code. A server code raises itself only when a policy row
// declares it; otherwise the error raises MCP_TOOL_ERROR and the server code
// stays a diagnostic.
func declaredMCPRejectCode(structured any) (policycode.Code, string) {
	code := normalizeMCPCode(extractDeclaredMCPCode(structured))
	if code == "" {
		return policycode.McpToolError, ""
	}
	server := MCPServerCodePrefix + code
	if declared, ok := registered.Lookup(server); ok {
		return declared, server
	}
	return policycode.McpToolError, server
}

// normalizeMCPCode canonicalizes and bounds a server code.
func normalizeMCPCode(code string) string {
	const maxCodeLen = 64
	var b strings.Builder
	for _, r := range strings.TrimSpace(code) {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r - ('a' - 'A'))
		case (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
		if b.Len() >= maxCodeLen {
			break
		}
	}
	return strings.Trim(b.String(), "_")
}

// extractDeclaredMCPCode reads the structured code field.
func extractDeclaredMCPCode(structured any) string {
	switch t := structured.(type) {
	case map[string]any:
		if c, ok := t["code"].(string); ok {
			return strings.TrimSpace(c)
		}
	case map[string]string:
		return strings.TrimSpace(t["code"])
	}
	return ""
}
