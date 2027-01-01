package promptloop

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/policycode"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/datamark"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/jsonvalue"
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

// toolPresentation keeps host additions out of the tool body until delivery.
type toolPresentation struct {
	note   string
	source string
	mcp    *evidence.MCPContent
	// shownAgain says the visual is a stored one, which keeps its own handle.
	shownAgain bool
}

func (run toolInvocation) presentation(origin api.MessageOrigin, tool string) toolPresentation {
	view := toolPresentation{note: run.facts.HostNote, mcp: run.captures.mcpEvidence}
	if visual := run.captures.visual; visual != nil {
		view.shownAgain = visual.ArtifactID != ""
	}
	if origin.IsExternallyAuthored() {
		view.source = retrievalSourceLabel(tool, run.captures.retrievedFrom)
	}
	return view
}

func (view toolPresentation) frame(msg *api.Message) {
	if msg == nil || view.source == "" || datamark.Framed(msg.Content) {
		return
	}
	msg.Content = datamark.Frame(view.source, msg.Content, time.Now().UTC())
	if msg.ToolResult != nil {
		msg.ToolResult.Content = msg.Content
	}
}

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
		result.ToolArgs = jsonvalue.CloneMap(call.Args)
		projectID := ""
		if sess != nil {
			projectID = sess.ProjectID
		}
		run.content = applyToolResultSidecars(ctx, l.Deps.VisualStore, l.Deps.DesignateProjectCover, projectID, sessiontree.Root(sess), sessionID, call.Name, run.content, result, run.captures)
	}
	content := run.content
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
		ShownEnds:       run.captures.shownEnds,
		Loss:            run.captures.loss,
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
	if effect := captures.turnEffect; effect != nil {
		tr.TurnEffect = &api.TurnEffect{Kind: api.TurnEffectKind(effect.Kind), Operation: effect.Operation, RowID: effect.RowID, JobID: effect.JobID}
	}
	tr.DisplaySubject = captures.displaySubject
	tr.OverlayPromotion = captures.overlayPromotion
	if captures.completion != nil {
		completion := *captures.completion
		tr.Completion = &completion
	}
	tr.FileEdits, tr.FileEditsOmitted, tr.FilesChanged = captures.fileEdits, captures.fileEditsOmitted, new(captures.filesChanged)
	tr.RecordsChanged = captures.recordsWritten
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
		banner := guidance.AppendOutputBanner("", code, msg)
		if budget := maxBytes - len(banner) - 2; maxBytes > 0 && budget > 0 && len(clamp.Output) > budget {
			if smaller, ok := surveyreceipt.ClampSessionToolOutput(durableContent, budget); ok {
				clamp = smaller
				msg = guidance.EnvelopeHintMessage(ctx, l.Closeout.Deps.HintConfig, l.Closeout.Deps.HintNextSteps, code, clamp.Vars)
			}
		}
		body, note := fitTruncatedToolOutputWithBanner(clamp.Output, clamp.Output, code, msg, compactSpillFacts{}, maxBytes)
		if body == "" {
			return toolResultProjection{reject: &toolrejection.ToolReject{
				Code: policycode.ToolResultTooLarge,
				Data: tooloutput.TooLargeRejectData(len(durableContent), maxBytes, "structured_json_cannot_fit_cap"),
			}}
		}
		return toolResultProjection{
			content: body,
			facts:   guidance.ToolResultFacts{HostNote: note},
			limit:   agentpresence.OutputLimit{KeptEntries: clamp.KeptEntries, KeptThroughLine: clamp.KeptThroughLine},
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
		commandReachable: reach.Status("command") == toolreach.Callable && reach.ProgramInvocation(ctx, "sed", "-n", "1,50p", "FILE"),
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
			content: fitted,
			facts:   guidance.ToolResultFacts{HostNote: banner},
			limit:   agentpresence.OutputLimit{Spilled: true},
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
		content: fitted,
		facts:   guidance.ToolResultFacts{HostNote: banner},
		limit:   agentpresence.OutputLimit{Spilled: true},
	}.withCode(hintCode)
}

type compactSpillFacts struct {
	spillPath        string
	spillCapped      bool
	commandReachable bool
}

// Fit the preview beside a complete notice. A structured source can still
// yield valid JSON when the spill preview ends inside a value.
func fitTruncatedToolOutputWithBanner(preview, structuredSource, code, hint string, facts compactSpillFacts, maxBytes int) (content, note string) {
	banner := guidance.AppendOutputBanner("", code, hint)
	if banner != "" {
		note = "\n\n" + banner
	}
	if maxBytes <= 0 || len(preview)+len(note) <= maxBytes {
		return preview, note
	}
	if len(note) >= maxBytes {
		banner = compactOutputBanner(code, facts)
		note = "\n\n" + banner
	}
	bodyBudget := maxBytes - len(note)
	if bodyBudget <= 0 {
		return "", ""
	}
	jsonCandidate := preview
	if !tooloutput.IsStructuredToolJSON(jsonCandidate) && tooloutput.IsStructuredToolJSON(structuredSource) {
		jsonCandidate = structuredSource
	}
	if tooloutput.IsStructuredToolJSON(jsonCandidate) {
		if len(jsonCandidate) <= bodyBudget {
			return jsonCandidate, note
		}
		if fitted, ok := tooloutput.FitWireJSON(jsonCandidate, bodyBudget); ok && len(fitted) <= bodyBudget {
			return fitted, note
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
					return jsonCandidate, true
				}
			}
			if fitted, ok := tooloutput.FitWireJSON(jsonCandidate, budget); ok && len(fitted)+2+len(candidateBanner) <= maxBytes {
				if !requireDeclaredLocator || structuredJSONCarriesSpillLocator(fitted, facts) {
					return fitted, true
				}
			}
			return "", false
		}
		compact := compactOutputBanner(code, facts)
		if out, ok := tryStructuredBanner(compact, false); ok {
			return out, "\n\n" + compact
		}
		if facts.commandReachable && strings.TrimSpace(facts.spillPath) != "" {
			pathOnlyFacts := compactSpillFacts{spillPath: facts.spillPath, spillCapped: facts.spillCapped}
			pathOnly := compactOutputBanner(code, pathOnlyFacts)
			if out, ok := tryStructuredBanner(pathOnly, false); ok {
				return out, "\n\n" + pathOnly
			}
		}
		if codeBanner := "Code: " + strings.TrimSpace(code); strings.TrimSpace(code) != "" {
			if out, ok := tryStructuredBanner(codeBanner, true); ok {
				return out, "\n\n" + codeBanner
			}
		}
		// Never byte-cut known structured JSON; signal caller to emit explicit refusal.
		return "", ""
	}
	cut := runeclamp.CutBytes(preview, bodyBudget)
	if strings.TrimSpace(cut) == "" {
		return "", ""
	}
	return cut, note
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

func (l *toolInvocations) reloadHistoryAfterToolCompaction(ctx context.Context, sessionID string, sess *api.Session, history []api.Message, st *promptLoopTurnState) ([]api.Message, error) {
	if l.Deps.CompactOversizedToolResults != nil {
		if err := l.Deps.CompactOversizedToolResults(ctx, sessionID, sess); err != nil {
			return history, err
		}
	}
	if l.Deps.ReloadHistory == nil {
		return history, nil
	}
	reloaded, err := l.Deps.ReloadHistory(ctx, sessionID, sess)
	if err != nil {
		return history, err
	}
	return st.applySecretStorageOverlays(reloaded), nil
}
