package promptloop

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/datamark"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
	"github.com/lycaon/lycaon/internal/tools/surveyreceipt"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/pkg/api"
)

// composeToolResultMessage builds the message of a settled call, whatever its
// outcome, from its text and from everything the host knows about the call.
func (l *toolInvocations) composeToolResultMessage(
	ctx context.Context,
	sessionID string,
	call api.ToolCall,
	assistantMessageID string,
	origin api.MessageOrigin,
	run *toolInvocation,
) api.Message {
	msg := l.toolResultMessage(call.Name, call.ID, assistantMessageID, call.Args, run.content, run.facts)
	result := msg.ToolResult
	if refusal := run.captures.programRefusal; refusal != nil {
		result.UiVisibility = api.ToolResultUiVisibilityNormal
		if refusal.BeforeAdmission {
			result.UiVisibility = l.storedCode(ctx, sessionID, refusal.Code).UIVisibility()
		}
	}
	applyToolResultSidecars(call.Name, result, run.captures)
	run.content = l.attachVisual(ctx, sessionID, run.content, result, run.captures.visual)
	// Metadata can rewrite content, so provenance framing comes last.
	content := run.content
	if origin.IsExternallyAuthored() && !datamark.Framed(content) {
		content = datamark.Frame(retrievalSourceLabel(call.Name, run.captures.retrievedFrom), content, time.Now().UTC())
	}
	msg.Content, result.Content = content, content
	msg.SourceContext = run.captures.sourceContext
	msg.Origin, msg.Authority, msg.TrustTier = origin, api.ContentAuthorityNone, api.ContentTrustTierUntrusted
	msg.EvidenceHandles = deliveryHandles(run.captures.sourceDeliveries)
	return msg
}

func applyToolResultSidecars(toolName string, tr *api.ToolResult, captures toolCaptures) {
	guidance.ApplyTaskDispatchMetadata(toolName, tr, captures.dispatch)
	tr.Instruction = captures.instruction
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
}

// attachVisual stores the picture a call captured and stamps its ID into the
// result and the returned content. The call has its picture already, so a turn
// that is stopped now still keeps it.
func (l *toolInvocations) attachVisual(
	ctx context.Context,
	sessionID, content string,
	result *api.ToolResult,
	capture *tools.VisualCapture,
) string {
	if capture == nil || l.Deps.VisualStore == nil {
		return content
	}
	ctx = context.WithoutCancel(ctx)
	rootSessionID := l.pictureTree(ctx, sessionID)
	if rootSessionID == "" {
		return content
	}
	stamped, err := visual.AttachToolResult(ctx, l.Deps.VisualStore, rootSessionID, sessionID, result.ToolCallID, result, capture, content)
	if err != nil {
		visualLog.Warn("picture of a tool result was not stored",
			"session_id", sessionID, "tool_call_id", result.ToolCallID, "tool", result.Tool, "error", err)
		return content
	}
	return stamped
}

// pictureTree is the root session whose tree holds the session's pictures.
func (l *toolInvocations) pictureTree(ctx context.Context, sessionID string) string {
	if l.Context.Deps.RootSessionID == nil {
		return ""
	}
	return strings.TrimSpace(l.Context.Deps.RootSessionID(ctx, sessionID))
}

// discardPicture removes the picture stored for a result that a host fault
// replaced. A picture that was only shown again stays.
func (l *toolInvocations) discardPicture(ctx context.Context, sess *api.Session, result *api.ToolResult, capture *tools.VisualCapture) {
	if result.Visual == nil || capture == nil || strings.TrimSpace(capture.ArtifactID) != "" {
		return
	}
	if err := l.Deps.VisualStore.Discard(context.WithoutCancel(ctx), sess.ProjectID, result.Visual.ID); err != nil {
		visualLog.Warn("picture of an unrecorded call was not removed", "session_id", sess.ID, "artifact_id", result.Visual.ID, "error", err)
	}
}

// designateCover makes the still picture of a stored result the project's cover.
func (l *toolInvocations) designateCover(ctx context.Context, sess *api.Session, sessionID string, result *api.ToolResult) {
	picture := result.RepresentativeStill()
	if picture == nil || !isCoverProducerTool(result.Tool) || !visual.IsRasterMime(picture.Mime) ||
		(picture.Source != api.VisualArtifactSourceCapture && picture.Source != api.VisualArtifactSourceRender) ||
		l.Deps.DesignateProjectCover == nil || sess == nil || strings.TrimSpace(sess.ProjectID) == "" {
		return
	}
	rootSessionID := l.pictureTree(ctx, sessionID)
	if err := l.Deps.DesignateProjectCover(ctx, sess.ProjectID, rootSessionID, picture.ID); err != nil {
		visualLog.Warn("project cover was not set", "session_id", rootSessionID, "project_id", sess.ProjectID, "error", err)
	}
}

func isCoverProducerTool(toolName string) bool {
	switch strings.TrimSpace(toolName) {
	case toolcontract.ToolCapturePage, toolcontract.ToolRenderView:
		return true
	default:
		return false
	}
}

var (
	spillWireLog = observability.LazyComponent("tool_spill")
	visualLog    = observability.LazyComponent("tool_visual")
)

// truncateToolResultForSession fits screened tool output to the session wire.
func (l *toolInvocations) truncateToolResultForSession(
	ctx context.Context,
	tool string,
	projection toolResultStorageProjection,
	rawContent string,
	maxBytes, maxSpillBytes int,
	sess *api.Session,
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
	if tool == toolcontract.ToolGitDiff {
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
		code := policycode.ToolSurveyByteClamped.String()
		msg := guidance.EnvelopeHintMessage(ctx, l.Closeout.Deps.HintConfig, l.Closeout.Deps.HintNextSteps, code, clamp.Vars)
		combined := guidance.AppendOutputBanner(clamp.Output, code, msg)
		banner := guidance.AppendOutputBanner("", code, msg)
		if maxBytes > 0 && len(combined) > maxBytes {
			if bodyBudget := maxBytes - len(banner) - 2; bodyBudget > 0 {
				if reclamp, ok2 := surveyreceipt.ClampSessionToolOutput(durableContent, bodyBudget); ok2 {
					clamp = reclamp
					msg = guidance.EnvelopeHintMessage(ctx, l.Closeout.Deps.HintConfig, l.Closeout.Deps.HintNextSteps, code, clamp.Vars)
					combined = guidance.AppendOutputBanner(clamp.Output, code, msg)
					banner = guidance.AppendOutputBanner("", code, msg)
				}
			}
			if len(combined) > maxBytes {
				combined, banner = fitTruncatedToolOutputWithBanner(clamp.Output, clamp.Output, code, msg, compactSpillFacts{}, maxBytes)
			}
		}
		return toolResultProjection{
			content:      combined,
			outputBanner: banner,
			limit:        agentpresence.OutputLimit{KeptEntries: clamp.KeptEntries, KeptThroughLine: clamp.KeptThroughLine},
		}.withCode(policycode.ToolSurveyByteClamped)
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
	if !out.RejectCode.IsZero() {
		rejectData := out.RejectData
		if out.RejectCode.String() == policycode.ToolOutputSpillCapExceeded.String() {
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
	reach := toolreach.FromContext(ctx)
	compactFacts := compactSpillFacts{
		spillPath:        out.SpillPath,
		spillCapped:      out.SpillCapped,
		commandReachable: reach.Status("command") == toolreach.Callable && reach.Program("sed"),
	}
	hintVars := spillHintVars(out)
	if overlayPromote {
		hintVars["overlay_id"] = toolOutputField(durableContent, "result_handle")
		spillCode := policycode.OverlayPromoteSpill.String()
		hint := guidance.EnvelopeHintMessage(ctx, l.Closeout.Deps.HintConfig, l.Closeout.Deps.HintNextSteps, spillCode, hintVars)
		fitted, banner := fitTruncatedToolOutputWithBanner(out.Preview, durableContent, spillCode, hint, compactFacts, maxBytes)
		if fitted == "" {
			data := tooloutput.TooLargeRejectData(out.OriginalBytes, maxBytes, "structured_json_cannot_fit_cap")
			if out.SpillPath != "" {
				data["spill_path"] = out.SpillPath
			}
			return toolResultProjection{reject: &toolrejection.ToolReject{
				Code: policycode.ToolResultTooLarge,
				Data: data,
			}}
		}
		return toolResultProjection{
			content:      fitted,
			outputBanner: banner,
			limit:        agentpresence.OutputLimit{Spilled: true},
		}.withCode(policycode.OverlayPromoteSpill)
	}
	hintCode := policycode.ToolOutputTruncated
	if out.SpillCapped {
		hintCode = policycode.ToolOutputSpillCapped
		hintVars["cap"] = tooloutput.EffectiveMaxSpillFileBytes(maxSpillBytes)
	}

	hint := guidance.EnvelopeHintMessage(ctx, l.Closeout.Deps.HintConfig, l.Closeout.Deps.HintNextSteps, hintCode.String(), hintVars)
	fitted, banner := fitTruncatedToolOutputWithBanner(out.Preview, durableContent, hintCode.String(), hint, compactFacts, maxBytes)
	if fitted == "" {
		data := tooloutput.TooLargeRejectData(out.OriginalBytes, maxBytes, "structured_json_cannot_fit_cap")
		if out.SpillPath != "" {
			data["spill_path"] = out.SpillPath
		}
		return toolResultProjection{reject: &toolrejection.ToolReject{
			Code: policycode.ToolResultTooLarge,
			Data: data,
		}}
	}
	return toolResultProjection{
		content:      fitted,
		outputBanner: banner,
		limit:        agentpresence.OutputLimit{Spilled: true},
	}.withCode(hintCode)
}

type compactSpillFacts struct {
	spillPath        string
	spillCapped      bool
	commandReachable bool
}

// fitTruncatedToolOutputWithBanner enforces maxBytes on the final model-visible
// UTF-8 payload including the very last byte of the truncation/recall notice
// banner without splitting any multibyte UTF-8 rune. structuredSource is the
// pre-truncation screened payload so FitWireJSON can fit valid structured JSON
// cleanly even when preview was already byte-cut by WireSpillToolOutput.
func fitTruncatedToolOutputWithBanner(preview, structuredSource, code, hint string, facts compactSpillFacts, maxBytes int) (content, outputBanner string) {
	banner := guidance.AppendOutputBanner("", code, hint)
	if combined := guidance.AppendOutputBanner(preview, code, hint); maxBytes <= 0 || len(combined) <= maxBytes {
		return combined, banner
	}
	if len(banner)+2 >= maxBytes {
		compact := compactOutputBanner(code, facts)
		if len(compact) <= maxBytes {
			banner = compact
		} else if len(banner) > maxBytes {
			indicator := fitCompactTruncationIndicator(code, maxBytes)
			return indicator, indicator
		}
	}
	if len(banner) == maxBytes {
		return banner, banner
	}
	bodyBudget := maxBytes - len(banner) - 2 // reserve "\n\n" separator
	if bodyBudget <= 0 {
		return banner, banner
	}
	jsonCandidate := preview
	if !tooloutput.IsStructuredToolJSON(jsonCandidate) && tooloutput.IsStructuredToolJSON(structuredSource) {
		jsonCandidate = structuredSource
	}
	if tooloutput.IsStructuredToolJSON(jsonCandidate) {
		if len(jsonCandidate) <= bodyBudget && len(jsonCandidate)+2+len(banner) <= maxBytes {
			return jsonCandidate + "\n\n" + banner, banner
		}
		if fitted, ok := tooloutput.FitWireJSON(jsonCandidate, bodyBudget); ok && len(fitted)+2+len(banner) <= maxBytes {
			return fitted + "\n\n" + banner, banner
		}
		// If the verbose banner leaves too little room for valid structured JSON,
		// try progressively shorter structured spill banners while preserving both
		// the truncation code and the durable spill locator.
		tryStructuredBanner := func(candidateBanner string, requireDeclaredLocator bool) (string, bool) {
			if len(candidateBanner) >= len(banner) {
				return "", false
			}
			budget := maxBytes - len(candidateBanner) - 2
			if budget <= 0 {
				return "", false
			}
			if len(jsonCandidate) <= budget && len(jsonCandidate)+2+len(candidateBanner) <= maxBytes {
				if !requireDeclaredLocator || structuredJSONCarriesSpillLocator(jsonCandidate, facts) {
					return jsonCandidate + "\n\n" + candidateBanner, true
				}
			}
			if fitted, ok := tooloutput.FitWireJSON(jsonCandidate, budget); ok && len(fitted)+2+len(candidateBanner) <= maxBytes {
				if !requireDeclaredLocator || structuredJSONCarriesSpillLocator(fitted, facts) {
					return fitted + "\n\n" + candidateBanner, true
				}
			}
			return "", false
		}
		compact := compactOutputBanner(code, facts)
		if out, ok := tryStructuredBanner(compact, false); ok {
			return out, compact
		}
		if facts.commandReachable && strings.TrimSpace(facts.spillPath) != "" {
			pathOnlyFacts := compactSpillFacts{spillPath: facts.spillPath, spillCapped: facts.spillCapped}
			pathOnly := compactOutputBanner(code, pathOnlyFacts)
			if out, ok := tryStructuredBanner(pathOnly, false); ok {
				return out, pathOnly
			}
		}
		if codeBanner := "Code: " + strings.TrimSpace(code); strings.TrimSpace(code) != "" {
			if out, ok := tryStructuredBanner(codeBanner, true); ok {
				return out, codeBanner
			}
		}
		// Never byte-cut known structured JSON; signal caller to emit explicit refusal.
		return "", ""
	}
	base := strings.TrimSuffix(preview, runeclamp.TruncatedSuffix)
	const suffix = runeclamp.TruncatedSuffix
	var cut string
	if bodyBudget <= len(suffix) {
		cut = runeclamp.CutBytes(base, bodyBudget)
	} else {
		cut = runeclamp.CutBytes(base, bodyBudget-len(suffix)) + suffix
	}
	if strings.TrimSpace(cut) == "" {
		return banner, banner
	}
	return cut + "\n\n" + banner, banner
}

// structuredJSONCarriesSpillLocator reports whether content's top-level tool
// JSON object explicitly declares wire_spill_path equal to facts.spillPath
// (never matching incidental occurrences inside preview text or other fields).
// When facts.spillCapped is true, capped-spill semantics must remain explicit
// in the banner, so the code-only banner does not qualify.
func structuredJSONCarriesSpillLocator(content string, facts compactSpillFacts) bool {
	if facts.spillCapped {
		return false
	}
	spillPath := strings.TrimSpace(facts.spillPath)
	if spillPath == "" {
		return true
	}
	_, body, _, ok := hostmarker.SplitToolJSONBody(content)
	if !ok {
		return false
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(body), &obj); err != nil {
		return false
	}
	declared, ok := obj["wire_spill_path"].(string)
	return ok && strings.TrimSpace(declared) == spillPath
}

// compactOutputBanner renders a compact notice strictly from structured spill
// and tool-reachability facts (never parsing rendered guidance prose).
func compactOutputBanner(code string, facts compactSpillFacts) string {
	spillPath := strings.TrimSpace(facts.spillPath)
	if spillPath != "" {
		label := "Spilled"
		if facts.spillCapped {
			label = "Capped spill"
		}
		if facts.commandReachable {
			return guidance.AppendOutputBanner("", code, fmt.Sprintf("%s to `%s`; run `sed -n '1,50p' %s`", label, spillPath, spillPath))
		}
		return guidance.AppendOutputBanner("", code, fmt.Sprintf("%s to `%s`", label, spillPath))
	}
	return guidance.AppendOutputBanner("", code, "Output truncated.")
}

// fitCompactTruncationIndicator preserves the truncation indicator and code
// even when maxBytes is smaller than the full guidance banner.
func fitCompactTruncationIndicator(code string, maxBytes int) string {
	code = strings.TrimSpace(code)
	const marker = "[truncated]"
	if code != "" {
		withCode := marker + " Code: " + code
		if len(withCode) <= maxBytes {
			return withCode
		}
		codeOnly := "Code: " + code
		if len(codeOnly) <= maxBytes {
			return codeOnly
		}
	}
	if len(marker) <= maxBytes {
		return marker
	}
	return runeclamp.CutBytes(marker, maxBytes)
}

func spillHintVars(out tooloutput.WireSpillOutcome) map[string]any {
	return map[string]any{
		"spill_path":     out.SpillPath,
		"spill_bytes":    out.SpillBytes,
		"original_bytes": out.OriginalBytes,
		"max_file_bytes": readcaps.MaxFileBytes,
		"spill_readable": out.SpillPath != "" && out.SpillBytes <= readcaps.MaxFileBytes,
	}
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
