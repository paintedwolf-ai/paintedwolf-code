package promptloop

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/datamark"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
	"github.com/lycaon/lycaon/internal/tools/surveyreceipt"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/pkg/api"
)

func (l *toolInvocations) composeToolResultMessage(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	call api.ToolCall,
	assistantMessageID string,
	origin api.MessageOrigin,
	run *toolInvocation,
) api.Message {
	result := guidance.ComposeToolResult(run.content, run.facts, l.Closeout.Deps.HintConfig)
	if result != nil {
		if refusal := run.captures.programRefusal; refusal != nil {
			result.UiVisibility = api.ToolResultUiVisibilityNormal
			if refusal.BeforeAdmission {
				result.UiVisibility = guidance.UiVisibilityForCode(l.Closeout.Deps.HintConfig, refusal.Code)
			}
		}
		result.Tool = call.Name
		result.ToolCallID = call.ID
		result.AssistantMessageID = strings.TrimSpace(assistantMessageID)
		result.ToolArgs = call.Args
		rootSessionID := ""
		if l.Context.Deps.RootSessionID != nil {
			rootSessionID = l.Context.Deps.RootSessionID(ctx, sessionID)
		}
		projectID := ""
		if sess != nil {
			projectID = sess.ProjectID
		}
		run.content = applyToolResultSidecars(ctx, l.Deps.VisualStore, l.Deps.DesignateProjectCover, projectID, rootSessionID, sessionID, call.Name, run.content, result, run.captures)
	}
	// Metadata can rewrite content, so provenance framing comes last.
	content := run.content
	if api.ExternallyAuthored(origin) && !datamark.Framed(content) {
		content = datamark.Frame(retrievalSourceLabel(call.Name, run.captures.retrievedFrom), content, time.Now().UTC())
	}
	if result != nil {
		result.Content = content
	}
	return api.Message{
		SourceContext:   run.captures.sourceContext,
		ID:              uuid.NewString(),
		Role:            api.MessageRoleTool,
		Origin:          origin,
		Authority:       api.ContentAuthorityNone,
		TrustTier:       api.ContentTrustTierUntrusted,
		Content:         content,
		EvidenceHandles: deliveryHandles(run.captures.sourceDeliveries),
		ToolResult:      result,
	}
}

func applyToolResultSidecars(
	ctx context.Context,
	store visual.Store,
	designateCover func(ctx context.Context, projectID, rootSessionID, artifactID string) error,
	projectID string,
	rootSessionID string,
	producerSessionID string,
	toolName, toolContent string,
	tr *api.ToolResult,
	captures toolCaptures,
) string {
	guidance.ApplyTaskDispatchMetadata(toolName, tr, captures.dispatch)
	tr.WorkerReport = captures.workerReport
	tr.DisplaySubject = captures.displaySubject
	tr.OverlayPromotion = captures.overlayPromotion
	if captures.completion != nil {
		completion := *captures.completion
		tr.Completion = &completion
	}
	tr.FileEdits, tr.FileEditsOmitted = captures.fileEdits, captures.fileEditsOmitted
	if captures.externalAccess != nil {
		tr.ExternalAccess = tools.ExternalAccessFromCapture(captures.externalAccess)
	}
	if captures.skill != nil {
		tr.Skill = captures.skill
	}
	if captures.process != nil {
		tr.Process = captures.process
	}
	if captures.programProgressPublished || (tr.Process != nil && tr.Process.Running) {
		tr.UiVisibility = api.ToolResultUiVisibilityNormal
	}
	if captures.verdict != nil {
		tr.Verdict = captures.verdict
	}
	if captures.commandProgram != nil {
		tr.CommandProgram = captures.commandProgram
	}
	if captures.pythonReceiptID != "" {
		tr.PythonReceiptID = captures.pythonReceiptID
	}
	if captures.listener != nil {
		tr.Listener = captures.listener
	}
	tr.CardFacts = captures.cardFacts
	if visualCap := captures.visual; visualCap != nil && store != nil && strings.TrimSpace(rootSessionID) != "" {
		stamped, err := visual.AttachToolResult(ctx, store, rootSessionID, producerSessionID, tr.ToolCallID, tr, visualCap, toolContent)
		if err != nil {
			return toolContent
		}
		toolContent = stamped
		// Visual artifacts stay visible when textual output is benign.
		if tr.Visual != nil {
			tr.UiVisibility = api.ToolResultUiVisibilityNormal
		}
		if tr.Visual != nil && designateCover != nil && strings.TrimSpace(projectID) != "" && isCoverProducerTool(toolName) {
			src := tr.Visual.Source
			if (src == api.VisualArtifactSourceCapture || src == api.VisualArtifactSourceRender) &&
				visual.IsRasterMime(tr.Visual.Mime) {
				_ = designateCover(ctx, projectID, rootSessionID, tr.Visual.ID)
			}
		}
	}
	return toolContent
}

func isCoverProducerTool(toolName string) bool {
	switch strings.TrimSpace(toolName) {
	case "capture_page", "render_view":
		return true
	default:
		return false
	}
}

var spillWireLog = observability.LazyComponent("tool_spill")

// truncateToolResultForSession fits screened tool output to the session wire.
func (l *toolInvocations) truncateToolResultForSession(
	ctx context.Context,
	tool string,
	projection toolResultStorageProjection,
	rawContent string,
	maxBytes, maxSpillBytes int,
	sess *api.Session,
) toolResultProjection {
	return l.truncateToolResultForSessionWithMeta(ctx, tool, projection, rawContent, maxBytes, maxSpillBytes, sess, toolOutputFitMeta{})
}

func (l *toolInvocations) truncateToolResultForSessionWithMeta(
	ctx context.Context,
	tool string,
	projection toolResultStorageProjection,
	rawContent string,
	maxBytes, maxSpillBytes int,
	sess *api.Session,
	meta toolOutputFitMeta,
) toolResultProjection {
	hostDataDir := ""
	if sess != nil {
		hostDataDir = project.HostDataDir(l.Deps.DataDir, sess.ProjectID)
		if hostDataDir != "" {
			_, _ = project.EnsureHostDataDir(l.Deps.DataDir, sess.ProjectID)
		}
	}
	durableContent := projection.content
	limit := agentpresence.OutputLimit{}
	if tool == "git_diff" {
		fitted, reject := projectGitDiff(ctx, hostDataDir, tooloutput.Screened(durableContent), maxSpillBytes)
		if reject != nil {
			return toolResultProjection{reject: reject}
		}
		if fitted != durableContent {
			limit.Spilled = true
			rawContent = fitted
			durableContent = fitted
		}
	}
	// Clamp after redaction so truncation cannot split a matched secret.
	if clamp, ok := surveyreceipt.ClampSessionToolOutput(durableContent, maxBytes); ok {
		msg := guidance.EnvelopeHintMessage(ctx, l.Closeout.Deps.HintConfig, l.Closeout.Deps.HintNextSteps, "TOOL_SURVEY_BYTE_CLAMPED", clamp.Vars)
		return toolResultProjection{
			content: guidance.AppendOutputBanner(clamp.Output, "TOOL_SURVEY_BYTE_CLAMPED", msg),
			limit:   agentpresence.OutputLimit{KeptEntries: clamp.KeptEntries, KeptThroughLine: clamp.KeptThroughLine},
		}.withCode("TOOL_SURVEY_BYTE_CLAMPED")
	}
	overlayPromote := tooloutput.IsOverlayPromoteTool(tool)
	if overlayPromote {
		maxBytes = tooloutput.OverlayToolResultMaxBytes(maxBytes)
	}
	screened := tooloutput.Screened(durableContent)
	inline := screened
	if overlayPromote {
		if compact, ok := tooloutput.InlineOverlayPromoteJSON(durableContent); ok {
			inline = tooloutput.Screened(compact)
		}
	}

	var out tooloutput.WireSpillOutcome
	if overlayPromote && hostDataDir != "" {
		out = tooloutput.WireSpillOverlayPromote(ctx, hostDataDir, screened, inline, maxBytes, maxSpillBytes)
	} else {
		out = tooloutput.WireSpillToolOutput(ctx, hostDataDir, screened, maxBytes, maxSpillBytes)
	}
	if out.RejectCode != "" {
		rejectData := out.RejectData
		if out.RejectCode == tooloutput.ToolOutputSpillCapExceededCode {
			rejectData = tooloutput.EnrichSpillCapReject(tool, projection.args, durableContent, maxSpillBytes)
		}
		spillWireLog.Info("tool spill rejected at commit",
			"code", out.RejectCode,
			"tool", tool,
			"original_bytes", out.OriginalBytes,
			"reason", rejectData["reason"])
		return toolResultProjection{reject: &toolrejection.ToolReject{Code: out.RejectCode, Data: rejectData}}
	}
	if !out.Truncated {
		// Uncut output preserves the original one-request overlay.
		if maxBytes <= 0 || len(rawContent) <= maxBytes {
			return toolResultProjection{content: rawContent, limit: limit}
		}
		return toolResultProjection{content: out.Preview, limit: limit}
	}
	if out.SpillCapped {
		spillWireLog.Info("tool spill capped",
			"tool", tool,
			"original_bytes", out.OriginalBytes,
			"spill_bytes", out.SpillBytes,
			"spill_path", out.SpillPath)
	} else if out.SpillPath != "" {
		spillWireLog.Info("tool spill written",
			"tool", tool,
			"spill_bytes", out.SpillBytes,
			"spill_path", out.SpillPath)
	}
	var view *outputviews.View
	viewUnavailableReason := ""
	if out.SpillPath != "" && l.Deps.OutputViews != nil && sess != nil && strings.TrimSpace(meta.sessionOutputDir) != "" {
		origin := "tool_result"
		if overlayPromote {
			origin = "overlay_promote"
		}
		published, viewErr := l.Deps.OutputViews.Publish(ctx, outputviews.PublishRequest{
			SessionID:      sess.ID,
			ProjectID:      sess.ProjectID,
			OccurrenceKey:  meta.occurrenceKey,
			ToolName:       tool,
			ToolCallID:     meta.toolCallID,
			BlobRelPath:    out.SpillPath,
			BlobSHA256:     out.RetainedSHA256,
			Representation: out.Representation,
			Complete:       out.Complete,
			RetainedBytes:  int64(out.SpillBytes),
			OriginalBytes:  int64(out.OriginalBytes),
			Origin:         origin,
			OutputDir:      meta.sessionOutputDir,
		})
		if viewErr == nil {
			view = &published
			if !overlayPromote && tooloutput.IsStructuredToolJSON(out.Preview) {
				injected := tooloutput.InjectOutputView(out.Preview, tooloutput.OutputViewMetadata{
					OutputPath:     published.OutputPath,
					Representation: published.Representation,
					Complete:       published.Complete,
					RetainedBytes:  published.RetainedBytes,
					OriginalBytes:  published.OriginalBytes,
				})
				if maxBytes <= 0 || len(injected) <= maxBytes {
					out.Preview = injected
				} else if fitted, ok := tooloutput.FitWireJSON(injected, maxBytes); ok {
					out.Preview = fitted
				}
			}
		} else {
			if errors.Is(viewErr, outputviews.ErrQuotaExceeded) {
				viewUnavailableReason = "quota_exceeded"
			} else {
				viewUnavailableReason = "unavailable"
			}
			spillWireLog.Warn("session output view unavailable",
				"tool", tool,
				"session_id", sess.ID,
				"reason", viewUnavailableReason,
				"error", viewErr)
		}
	}

	hintVars := spillHintVars(out, view, viewUnavailableReason)
	if overlayPromote {
		hintVars["overlay_id"] = toolOutputField(durableContent, "result_handle")
		hint := guidance.EnvelopeHintMessage(ctx, l.Closeout.Deps.HintConfig, l.Closeout.Deps.HintNextSteps, compaction.OverlayPromoteSpillCode, hintVars)
		full := guidance.AppendOutputBanner(out.Preview, compaction.OverlayPromoteSpillCode, hint)
		return toolResultProjection{
			content: full,
			limit:   agentpresence.OutputLimit{Spilled: true},
			spill: &spillHintBinding{
				hintCode:        compaction.OverlayPromoteSpillCode,
				hintVars:        hintVars,
				initialBanner:   guidance.AppendOutputBanner("", compaction.OverlayPromoteSpillCode, hint),
				screenedContent: screened.String(),
				retainedSHA256:  out.RetainedSHA256,
				retainedBytes:   int64(out.SpillBytes),
				spillCapped:     out.SpillCapped,
				reach:           toolreach.FromContext(ctx),
			},
		}.withCode(compaction.OverlayPromoteSpillCode)
	}
	hintCode := "TOOL_OUTPUT_TRUNCATED"
	if out.SpillCapped {
		hintCode = "TOOL_OUTPUT_SPILL_CAPPED"
		hintVars["cap"] = tooloutput.EffectiveMaxSpillFileBytes(maxSpillBytes)
	}

	hint := guidance.EnvelopeHintMessage(ctx, l.Closeout.Deps.HintConfig, l.Closeout.Deps.HintNextSteps, hintCode, hintVars)
	full := guidance.AppendOutputBanner(out.Preview, hintCode, hint)
	return toolResultProjection{
		content: full,
		limit:   agentpresence.OutputLimit{Spilled: true},
		spill: &spillHintBinding{
			hintCode:        hintCode,
			hintVars:        hintVars,
			initialBanner:   guidance.AppendOutputBanner("", hintCode, hint),
			screenedContent: screened.String(),
			retainedSHA256:  out.RetainedSHA256,
			retainedBytes:   int64(out.SpillBytes),
			spillCapped:     out.SpillCapped,
			reach:           toolreach.FromContext(ctx),
		},
	}.withCode(hintCode)
}

// spillHintBinding carries the single-publication spill metadata from output
// fitting to evidence commit so spill banners bind to the authoritative minted
// handle once it exists.
type spillHintBinding struct {
	hintCode        string
	hintVars        map[string]any
	initialBanner   string
	screenedContent string
	retainedSHA256  string
	retainedBytes   int64
	spillCapped     bool
	reach           toolreach.Request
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
		vars["python_output_path"] = `os.path.join(os.environ["output"], "` + view.RelPath + `")`
		vars["output_representation"] = view.Representation
		vars["output_complete"] = view.Complete
		vars["retained_bytes"] = view.RetainedBytes
		vars["original_bytes"] = view.OriginalBytes
	} else if unavailableReason != "" {
		vars["output_unavailable_reason"] = unavailableReason
	}
	return vars
}

func (l *toolInvocations) refreshSpillBannerForEvidenceHandle(
	ctx context.Context,
	sessionID string,
	handle string,
	content string,
	spill *spillHintBinding,
) string {
	if spill == nil || strings.TrimSpace(handle) == "" || spill.initialBanner == "" {
		return content
	}
	// Verify the host-owned trailing boundary before computing or applying any
	// replacement so untrusted payload bytes are never matched or mutated.
	bodyPrefix, closingTrailer, ok := splitHostSpillFooter(content, spill.initialBanner)
	if !ok {
		return content
	}
	vars := make(map[string]any, len(spill.hintVars)+2)
	for k, v := range spill.hintVars {
		vars[k] = v
	}
	vars["evidence_handle"] = handle
	vars["evidence_handle_full"] = !spill.spillCapped &&
		sessionID != "" &&
		l.Deps.ResolveEvidenceHandleFull != nil &&
		l.Deps.ResolveEvidenceHandleFull(ctx, sessionID, handle, spill.retainedSHA256, spill.retainedBytes)
	hintCtx := ctx
	if spill.reach.Known() {
		hintCtx = toolreach.WithRequest(ctx, spill.reach)
	}
	hint := guidance.EnvelopeHintMessage(hintCtx, l.Closeout.Deps.HintConfig, l.Closeout.Deps.HintNextSteps, spill.hintCode, vars)
	refreshed := guidance.AppendOutputBanner("", spill.hintCode, hint)
	return bodyPrefix + refreshed + closingTrailer
}

// splitHostSpillFooter splits content strictly at the host-owned trailing
// banner boundary (either at EOF or immediately preceding the host datamark
// closing trailer). It never searches inside untrusted payload bytes.
func splitHostSpillFooter(content, initialBanner string) (bodyPrefix, closingTrailer string, ok bool) {
	if strings.HasSuffix(content, initialBanner) {
		return content[:len(content)-len(initialBanner)], "", true
	}
	if datamark.Framed(content) {
		if idx := strings.LastIndex(content, "\n⟪/"); idx >= 0 && strings.HasSuffix(content, "⟫") {
			inner := content[:idx]
			if strings.HasSuffix(inner, initialBanner) {
				return inner[:len(inner)-len(initialBanner)], content[idx:], true
			}
		}
	}
	return "", "", false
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

func (l *toolInvocations) reloadHistoryAfterToolCompaction(ctx context.Context, sessionID string, sess *api.Session, surfaceID string, history []api.Message, st *promptLoopTurnState) ([]api.Message, error) {
	if l.Deps.CompactOversizedToolResults != nil {
		if err := l.Deps.CompactOversizedToolResults(ctx, sessionID, sess); err != nil {
			return history, err
		}
	}
	if l.Deps.ReloadHistory == nil {
		return history, nil
	}
	reloaded, err := l.Deps.ReloadHistory(ctx, sessionID, sess, surfaceID)
	if err != nil {
		return history, err
	}
	return st.applySecretStorageOverlays(reloaded), nil
}
