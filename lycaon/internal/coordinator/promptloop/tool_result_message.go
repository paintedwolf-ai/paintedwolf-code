package promptloop

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recall/recallargs"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/datamark"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/outputviews"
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

func (l *toolInvocations) composeToolResultMessage(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	call api.ToolCall,
	assistantMessageID string,
	origin api.MessageOrigin,
	run *toolInvocation,
) api.Message {
	result := guidance.ComposeToolResult(run.content, run.facts)
	if result != nil {
		if refusal := run.captures.programRefusal; refusal != nil {
			result.UiVisibility = api.ToolResultUiVisibilityNormal
			if refusal.BeforeAdmission {
				result.UiVisibility = l.storedCode(ctx, sessionID, refusal.Code).UIVisibility()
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
	if origin.IsExternallyAuthored() && !datamark.Framed(content) {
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
	case toolcontract.ToolCapturePage, toolcontract.ToolRenderView:
		return true
	default:
		return false
	}
}

var spillWireLog = observability.LazyComponent("tool_spill")

// truncateToolResultForSessionWithMeta fits screened tool output to the session wire.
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
	view, viewUnavailableReason := l.publishOutputViewForSpill(ctx, tool, sess, meta, overlayPromote, out)
	return l.formatSpillProjection(ctx, out, view, viewUnavailableReason, durableContent, screened, overlayPromote, maxBytes, maxSpillBytes)
}

func (l *toolInvocations) publishOutputViewForSpill(
	ctx context.Context,
	tool string,
	sess *api.Session,
	meta toolOutputFitMeta,
	overlayPromote bool,
	out tooloutput.WireSpillOutcome,
) (*outputviews.View, string) {
	if out.SpillPath == "" || l.Deps.OutputViews == nil || sess == nil || strings.TrimSpace(meta.sessionOutputDir) == "" {
		return nil, ""
	}
	origin := "tool_result"
	if overlayPromote {
		origin = "overlay_promote"
	}
	published, viewErr := l.Deps.OutputViews.Publish(ctx, outputviews.PublishRequest{
		SessionID:      sess.ID,
		ProjectID:      sess.ProjectID,
		OccurrenceKey:  meta.occurrenceKey,
		ToolName:       tool,
		BlobRelPath:    out.SpillPath,
		BlobSHA256:     out.RetainedSHA256,
		Representation: outputviews.Representation(out.Representation),
		Complete:       out.Complete,
		RetainedBytes:  int64(out.SpillBytes),
		OriginalBytes:  int64(out.OriginalBytes),
		Origin:         origin,
		OutputDir:      meta.sessionOutputDir,
	})
	if viewErr != nil {
		reason := outputviews.UnavailableReason(viewErr)
		spillWireLog.Warn("session output view unavailable",
			"tool", tool,
			"session_id", sess.ID,
			"reason", reason,
			"error", viewErr)
		return nil, reason
	}
	return &published, ""
}

// outputViewPreview adds the retained view's facts to a structured preview.
// It reports false when they cannot fit with the preview.
func outputViewPreview(preview string, view outputviews.View, maxBytes int) (string, bool) {
	injected := tooloutput.InjectOutputView(preview, tooloutput.OutputViewMetadata{
		OutputPath:     view.OutputPath,
		Representation: string(view.Representation),
		Complete:       view.Complete,
		RetainedBytes:  view.RetainedBytes,
		OriginalBytes:  view.OriginalBytes,
	})
	if maxBytes <= 0 || len(injected) <= maxBytes {
		return injected, true
	}
	return tooloutput.FitWireJSON(injected, maxBytes)
}

func (l *toolInvocations) formatSpillProjection(
	ctx context.Context,
	out tooloutput.WireSpillOutcome,
	view *outputviews.View,
	viewUnavailableReason string,
	durableContent string,
	screened tooloutput.ScreenedOutput,
	overlayPromote bool,
	maxBytes int,
	maxSpillBytes int,
) toolResultProjection {
	hintVars := spillHintVars(out, view, viewUnavailableReason)
	hintCode := policycode.ToolOutputTruncated
	if overlayPromote {
		addOverlayVars(hintVars, toolOutputField(durableContent, "result_handle"))
		hintCode = policycode.OverlayPromoteSpill
	} else if out.SpillCapped {
		hintCode = policycode.ToolOutputSpillCapped
		hintVars["cap"] = tooloutput.EffectiveMaxSpillFileBytes(maxSpillBytes)
	}
	hint := guidance.EnvelopeHintMessage(ctx, l.Closeout.Deps.HintConfig, l.Closeout.Deps.HintNextSteps, hintCode.String(), hintVars)
	reach := toolreach.FromContext(ctx)
	// The message names the retained copy at one address. With a session file
	// that is the file: naming the stored text as well would keep it from ever
	// making room for a newer result.
	preview, retainedPath := out.Preview, out.SpillPath
	if view != nil {
		preview, retainedPath = tooloutput.InjectOutputPath(preview, view.OutputPath), view.OutputPath
	}
	compactFacts := compactSpillFacts{
		retainedPath:     retainedPath,
		spillCapped:      out.SpillCapped,
		commandReachable: reach.Status("command") == toolreach.Callable && reach.Program("sed"),
	}
	fit := func(preview string) (string, string) {
		fitted, banner := fitTruncatedToolOutputWithBanner(preview, durableContent, hintCode.String(), hint, compactFacts, maxBytes)
		if room := l.evidenceBannerRoom(ctx, hintCode.String(), hintVars, banner, out.SpillCapped); room > 0 && room < maxBytes && len(fitted)+room > maxBytes {
			reserved, reservedBanner := fitTruncatedToolOutputWithBanner(preview, durableContent, hintCode.String(), hint, compactFacts, maxBytes-room)
			if reserved != "" && reservedBanner == banner {
				return reserved, banner
			}
		}
		return fitted, banner
	}
	var fitted, banner string
	if view != nil && !overlayPromote && tooloutput.IsStructuredToolJSON(preview) {
		if described, ok := outputViewPreview(preview, *view, maxBytes); ok {
			fitted, banner = fit(described)
		}
	}
	// Under a small limit the output matters more than the view's facts, and
	// the banner names the retained copy.
	if fitted == "" {
		fitted, banner = fit(preview)
	}
	if fitted == "" {
		data := tooloutput.TooLargeRejectData(out.OriginalBytes, maxBytes, "structured_json_cannot_fit_cap")
		if retainedPath != "" {
			data["retained_path"] = retainedPath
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
		spill: &spillHintBinding{
			hintCode:        hintCode.String(),
			hintVars:        hintVars,
			initialBanner:   banner,
			screenedContent: screened.String(),
			retainedSHA256:  out.RetainedSHA256,
			retainedBytes:   int64(out.SpillBytes),
			spillCapped:     out.SpillCapped,
			maxGrowth:       bannerGrowth(maxBytes, len(fitted)),
			reach:           reach,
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
	// maxGrowth bounds how much longer the banner naming the handle may be.
	maxGrowth int
	reach     toolreach.Request
}

func bannerGrowth(maxBytes, used int) int {
	if maxBytes <= 0 {
		return math.MaxInt
	}
	return maxBytes - used
}

// evidenceBannerRoom reports how many bytes the banner may grow once the
// observation has a handle, so fitting leaves room for the recall call.
func (l *toolInvocations) evidenceBannerRoom(ctx context.Context, code string, hintVars map[string]any, banner string, spillCapped bool) int {
	vars := maps.Clone(hintVars)
	addEvidenceHandleVars(vars, evidence.FormatHandle(evidence.KindAdvisoryDetail, math.MaxInt32))
	room := 0
	for _, full := range []bool{false, !spillCapped} {
		vars["evidence_handle_full"] = full
		hint := guidance.EnvelopeHintMessage(ctx, l.Closeout.Deps.HintConfig, l.Closeout.Deps.HintNextSteps, code, vars)
		room = max(room, len(guidance.AppendOutputBanner("", code, hint))-len(banner))
	}
	return room
}

type compactSpillFacts struct {
	// retainedPath is the session file, or the stored text when there is none.
	retainedPath     string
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
		if facts.commandReachable && strings.TrimSpace(facts.retainedPath) != "" {
			pathOnlyFacts := compactSpillFacts{retainedPath: facts.retainedPath, spillCapped: facts.spillCapped}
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
// JSON object declares facts.retainedPath as its output_path or wire_spill_path
// (never matching incidental occurrences inside preview text or other fields).
// When facts.spillCapped is true, capped-spill semantics must remain explicit
// in the banner, so the code-only banner does not qualify.
func structuredJSONCarriesSpillLocator(content string, facts compactSpillFacts) bool {
	if facts.spillCapped {
		return false
	}
	retainedPath := strings.TrimSpace(facts.retainedPath)
	if retainedPath == "" {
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
	for _, key := range []string{"output_path", "wire_spill_path"} {
		if declared, ok := obj[key].(string); ok && strings.TrimSpace(declared) == retainedPath {
			return true
		}
	}
	return false
}

// compactOutputBanner renders a compact notice strictly from structured spill
// and tool-reachability facts (never parsing rendered guidance prose).
func compactOutputBanner(code string, facts compactSpillFacts) string {
	retainedPath := strings.TrimSpace(facts.retainedPath)
	if retainedPath != "" {
		label := "Spilled"
		if facts.spillCapped {
			label = "Capped spill"
		}
		if facts.commandReachable {
			return guidance.AppendOutputBanner("", code, fmt.Sprintf("%s to `%s`; run `sed -n '1,50p' %s`", label, retainedPath, toolreach.QuotePath(retainedPath, nil)))
		}
		return guidance.AppendOutputBanner("", code, fmt.Sprintf("%s to `%s`", label, retainedPath))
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
		vars["output_space_in_use"] = unavailableReason == outputviews.ReasonSpaceInUse
		vars["output_exceeds_space"] = unavailableReason == outputviews.ReasonQuotaExceeded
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
	hasPlainSuffix := strings.HasSuffix(content, spill.initialBanner)
	if !hasPlainSuffix {
		if _, ok := datamark.ReplaceTrailingSuffix(content, spill.initialBanner, spill.initialBanner); !ok {
			return content
		}
	}
	vars := make(map[string]any, len(spill.hintVars)+2)
	for k, v := range spill.hintVars {
		vars[k] = v
	}
	addEvidenceHandleVars(vars, handle)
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
	if len(refreshed)-len(spill.initialBanner) > spill.maxGrowth {
		return content
	}
	if hasPlainSuffix {
		return content[:len(content)-len(spill.initialBanner)] + refreshed
	}
	if updated, ok := datamark.ReplaceTrailingSuffix(content, spill.initialBanner, refreshed); ok {
		return updated
	}
	return content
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
