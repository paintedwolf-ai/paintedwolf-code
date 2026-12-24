package promptloop

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recall/recallargs"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
	"github.com/lycaon/lycaon/pkg/api"
)

var spillWireLog = observability.LazyComponent("tool_spill")

func (l *toolInvocations) publishOutputViewForSpill(
	ctx context.Context,
	sess *api.Session,
	out *toolCallOutcome,
	overlayPromote bool,
	spill tooloutput.WireSpillOutcome,
) (*outputviews.View, string) {
	if spill.SpillPath == "" || l.Deps.OutputViews == nil || sess == nil || out.toolCtx == nil || out.toolMsg.ToolResult == nil ||
		strings.TrimSpace(out.toolCtx.Host.SessionOutputDir) == "" {
		return nil, ""
	}
	origin := "tool_result"
	if overlayPromote {
		origin = "overlay_promote"
	}
	published, viewErr := l.Deps.OutputViews.Publish(ctx, outputviews.PublishRequest{
		SessionID:      sess.ID,
		ProjectID:      sess.ProjectID,
		OccurrenceKey:  out.toolCtx.Invocation.ID,
		ToolName:       out.toolName,
		ToolCallID:     out.toolMsg.ToolResult.ToolCallID,
		BlobRelPath:    spill.SpillPath,
		BlobSHA256:     spill.RetainedSHA256,
		Representation: outputviews.Representation(spill.Representation),
		Complete:       spill.Complete,
		RetainedBytes:  int64(spill.SpillBytes),
		OriginalBytes:  int64(spill.OriginalBytes),
		Origin:         origin,
		OutputDir:      out.toolCtx.Host.SessionOutputDir,
	})
	if viewErr != nil {
		reason := "unavailable"
		if errors.Is(viewErr, outputviews.ErrQuotaExceeded) {
			reason = "quota_exceeded"
		}
		spillWireLog.Warn("session output view unavailable",
			"tool", out.toolName,
			"session_id", sess.ID,
			"reason", reason,
			"error", viewErr)
		return nil, reason
	}
	return &published, ""
}

// outputNotice is one host notice about output the model did not receive whole.
type outputNotice struct {
	text string
	// locatorInBody marks a notice that names no retained copy, so the shown
	// JSON has to declare it.
	locatorInBody bool
}

// outputNotices renders code's notices from the fullest to the shortest.
func (l *toolInvocations) outputNotices(ctx context.Context, code policycode.Code, vars map[string]any) []outputNotice {
	cfg, next := l.Closeout.Deps.HintConfig, l.Closeout.Deps.HintNextSteps
	full := guidance.AppendOutputBanner("", code.String(), guidance.EnvelopeHintMessage(ctx, cfg, next, code.String(), vars))
	brief := guidance.AppendOutputBanner("", code.String(), briefNotice(cfg, code, vars))
	notices := []outputNotice{{text: full}, {text: brief}}
	// An incomplete copy has to be called incomplete, which the code alone does not.
	if complete, _ := vars["output_complete"].(bool); complete {
		notices = append(notices, outputNotice{text: hostmarker.CodeLine + " " + code.String(), locatorInBody: true})
	}
	return append(notices, truncationIndicators(code)...)
}

// briefNotice renders the one-sentence message a code declares, for a result
// without room for its full copy.
func briefNotice(cfg *guidance.HintConfig, code policycode.Code, vars map[string]any) string {
	if cfg == nil {
		return code.String()
	}
	text := oarcore.RenderCopy(strings.TrimSpace(cfg.HintCodes[code.String()].Message), oarcopy.FactsFromData(vars))
	return cmp.Or(strings.TrimSpace(text), code.String())
}

// truncationIndicators state only that output was cut and why.
func truncationIndicators(code policycode.Code) []outputNotice {
	return []outputNotice{{text: "[truncated] " + hostmarker.CodeLine + " " + code.String()}, {text: hostmarker.CodeLine + " " + code.String()}}
}

// structuredBody is a JSON result that names its retained copy.
type structuredBody struct {
	render func() string
	// key and locator are the member that names the copy.
	key, locator string
}

// structuredBodies lists the forms of a JSON result to try: with the facts of
// its output view, then naming only the retained copy. The copy has one
// address, the session file when there is one: a message that also names the
// stored text keeps it from making room for newer results.
func structuredBodies(body string, spill tooloutput.WireSpillOutcome, view *outputviews.View, overlay bool) []structuredBody {
	if overlay {
		return []structuredBody{{render: func() string {
			if inline, ok := tooloutput.InlineOverlayPromoteJSON(body); ok {
				return inline
			}
			return body
		}}}
	}
	located := sync.OnceValue(func() string { return tooloutput.InjectWireSpillPath(body, spill.SpillPath) })
	if view == nil {
		return []structuredBody{{render: located, key: "wire_spill_path", locator: spill.SpillPath}}
	}
	named := func(render func() string) structuredBody {
		return structuredBody{render: render, key: "output_path", locator: view.OutputPath}
	}
	return []structuredBody{named(func() string {
		return tooloutput.InjectOutputView(located(), tooloutput.OutputViewMetadata{
			OutputPath:     view.OutputPath,
			Representation: string(view.Representation),
			Complete:       view.Complete,
			RetainedBytes:  view.RetainedBytes,
			OriginalBytes:  view.OriginalBytes,
		})
	}), named(func() string { return tooloutput.InjectOutputPath(located(), view.OutputPath) })}
}

// declaresLocator reports whether text's top-level object names the retained
// copy; the same path inside output or another member does not count.
func (b structuredBody) declaresLocator(text string) bool {
	if b.locator == "" {
		return false
	}
	_, body, _, ok := hostmarker.SplitToolJSONBody(text)
	if !ok {
		return false
	}
	var object map[string]any
	if json.Unmarshal([]byte(body), &object) != nil {
		return false
	}
	declared, _ := object[b.key].(string)
	return declared == b.locator
}

func spillHintVars(
	out tooloutput.WireSpillOutcome,
	view *outputviews.View,
	unavailableReason string,
) map[string]any {
	vars := map[string]any{
		"spill_path":            out.SpillPath,
		"spill_bytes":           out.SpillBytes,
		"retained_bytes":        out.SpillBytes,
		"original_bytes":        out.OriginalBytes,
		"max_file_bytes":        readcaps.MaxFileBytes,
		"spill_readable":        out.SpillPath != "" && out.SpillBytes <= readcaps.MaxFileBytes,
		"output_representation": out.Representation,
		"output_complete":       out.Complete,
	}
	if view != nil && view.OutputPath != "" {
		vars["output_path"] = view.OutputPath
		vars["shell_output_path"] = toolreach.QuotePath(view.OutputPath, nil)
		if python, ok := toolreach.PythonPath(view.OutputPath); ok {
			vars["python_output_path"] = python
		}
		vars["output_representation"] = string(view.Representation)
		vars["output_complete"] = view.Complete
		vars["retained_bytes"] = view.RetainedBytes
		vars["original_bytes"] = view.OriginalBytes
	} else if unavailableReason != "" {
		vars["output_unavailable_reason"] = unavailableReason
	}
	return vars
}

// addEvidenceHandleVars names the retained observation handle and the recall
// call that returns it.
func addEvidenceHandleVars(vars map[string]any, handle string) {
	vars["evidence_handle"] = handle
	vars["evidence_recall_call"] = evidenceRecallCall(handle)
}

// addOverlayVars names the promoted overlay and the preview_overlay call for
// it, which its reader completes with the path to check.
func addOverlayVars(vars map[string]any, id string) {
	vars["overlay_id"] = id
	if id != "" {
		vars["overlay_preview_call"] = overlayPreviewCall(id)
	}
}

func evidenceRecallCall(handle string) hostsyntax.ToolCall {
	return recallargs.HandleCall(handle)
}

func overlayPreviewCall(id string) hostsyntax.ToolCall {
	return hostsyntax.NewToolCall("preview_overlay", map[string]any{"overlay_id": id}, true)
}

// toolOutputField reads a string member of the last JSON object in a tool's
// own output.
func toolOutputField(content, key string) string {
	content = strings.TrimSpace(content)
	for i := len(content) - 1; i >= 0; i-- {
		if content[i] != '{' {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(content[i:]), &payload); err != nil {
			continue
		}
		if v, ok := payload[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
