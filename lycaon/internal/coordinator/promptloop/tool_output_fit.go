package promptloop

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/datamark"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// toolWireDataHeaderBytes is the exact byte length of the "Data from tool:\n"
// prefix added by transcript.Project for model-facing MessageRoleTool payloads.
const toolWireDataHeaderBytes = len("Data from tool:\n")

// toolWireProjectionOverhead measures the exact model-facing byte overhead that
// transcript.Project adds around a MessageRoleTool payload (data header plus
// structured tool_feedback invocation metadata) so fitToolOutput keeps the
// final wire tool_result strictly within maxBytes.
func toolWireProjectionOverhead(tc api.ToolCall, origin api.MessageOrigin, run toolInvocation, toolCtx tools.ToolContext) int {
	rev, digest := invocation.SourceRevisionForRoot(tools.HostWriteRoot(toolCtx))
	if src := run.captures.sourceRun; src != nil {
		rev, digest = src.SourceRevision, src.SourceRootDigest
	}
	status := api.InvocationStatusCompleted
	if run.facts.Resolution() == api.ToolResultOutcomeRejected {
		status = api.InvocationStatusRejected
	}
	probe := api.Message{
		ID:        uuid.Nil.String(),
		Role:      api.MessageRoleTool,
		Origin:    origin,
		Authority: api.ContentAuthorityNone,
		TrustTier: api.ContentTrustTierUntrusted,
		Content:   "x",
		ToolResult: &api.ToolResult{
			Tool:       tc.Name,
			ToolCallID: tc.ID,
			Content:    "x",
			Invocation: &api.InvocationReceipt{
				ID:               uuid.Nil.String(),
				Tool:             tc.Name,
				ToolCallID:       tc.ID,
				Status:           status,
				Invoked:          true,
				SourceRevision:   rev,
				SourceRootDigest: digest,
			},
		},
	}
	for _, msg := range transcript.Project([]api.Message{probe}) {
		if msg.Role == api.MessageRoleTool {
			return max(toolWireDataHeaderBytes, len(msg.Content)-len("x"))
		}
	}
	return toolWireDataHeaderBytes
}

type toolOutputFraming struct {
	frameSource     string
	wireHeaderBytes int
}

// fitToolOutput is the one gate every tool result passes on its way to the
// model: a successful result past the spill cap that carries no truncation
// receipt is refused, and every other result is fitted to the session wire,
// whole, truncated with a receipt, or refused.
func (l *toolBatch) fitToolOutput(ctx context.Context, sess *api.Session, tool string, args map[string]any, content string, succeeded bool, framing toolOutputFraming) toolResultProjection {
	maxBytes, maxSpillBytes := l.toolResultLimits(ctx, sess)
	if maxBytes > 0 && strings.TrimSpace(content) != "" {
		overhead := max(0, framing.wireHeaderBytes)
		if framing.frameSource != "" {
			alreadyFramed := datamark.Framed(content)
			if alreadyFramed && len(content)+overhead > maxBytes {
				// Truncating an already-framed payload would sever its closing delimiter;
				// unwrap before fitting so composeToolResultMessage emits a valid closed frame.
				content = unwrapDatamarkFrame(content)
				alreadyFramed = false
			}
			if !alreadyFramed {
				// Reserve worst-case provenance framing overhead (including the '\n'
				// inserted when body lacks a trailing newline) so the final model-visible
				// wire tool_result strictly fits within maxBytes.
				overhead += len(datamark.Frame(framing.frameSource, "x", time.Now().UTC())) - 1
			}
		}
		if overhead > 0 {
			if maxBytes <= overhead {
				return toolResultProjection{
					reject: &toolrejection.ToolReject{
						Code: tooloutput.ToolResultTooLargeCode,
						Data: map[string]any{
							"bytes":          len(content),
							"cap":            maxBytes,
							"frame_overhead": overhead,
							"reason":         "provenance_frame_exceeds_cap",
						},
					},
				}
			}
			maxBytes -= overhead
		}
	}
	if succeeded {
		if code, data := tooloutput.ClassifyEmitReject(tool, args, content, maxSpillBytes); code != "" {
			spillWireLog.Info("tool emit rejected", "code", code, "tool", tool, "bytes", data["bytes"], "cap", data["cap"])
			return toolResultProjection{reject: &toolrejection.ToolReject{Code: code, Data: data}}
		}
	}
	// Compact only after stamping evidence handles.
	storage := l.Projection.projectToolResultForStorage(ctx, content, args)
	return l.Tools.truncateToolResultForSession(ctx, tool, storage, content, maxBytes, maxSpillBytes, sess)
}

// unwrapDatamarkFrame strips a well-formed datamark envelope when an already-framed
// payload exceeds maxBytes and must be re-fitted and cleanly re-framed.
func unwrapDatamarkFrame(text string) string {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "⟪external:") {
		return text
	}
	closeOpen := strings.Index(trimmed, "⟫\n")
	if closeOpen < 0 {
		return text
	}
	nonce := trimmed[len("⟪external:"):closeOpen]
	marker := datamark.UntrustedTeaching + "\n\n"
	bodyStart := strings.Index(trimmed, marker)
	if bodyStart < 0 {
		return text
	}
	body := trimmed[bodyStart+len(marker):]
	closing := "\n⟪/external:" + nonce + "⟫"
	if strings.HasSuffix(body, closing) {
		body = strings.TrimSuffix(body, closing)
	}
	return body
}
