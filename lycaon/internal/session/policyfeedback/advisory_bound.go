package policyfeedback

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

// AdvisoryRetentionDeps configures sibling @output/ view and recall
// evidence retention for overflowing optional tool.post_invoke warnings.
type AdvisoryRetentionDeps struct {
	DataDir                string
	OutputViews            *outputviews.Manager
	CommitAdvisoryEvidence func(ctx context.Context, sessionID, projectID, sourceTool, detail string, truncated bool) (string, error)
	ScreenText             func(ctx context.Context, sessionID, text string) (string, error)
	MaxRetentionBytes      int
}

// SetAdvisoryRetention configures overflow retention for optional inline warnings.
func (m *Service) SetAdvisoryRetention(deps AdvisoryRetentionDeps) {
	if m != nil {
		m.retention = deps
	}
}

type advisoryRetentionResult struct {
	outputPath     string
	evidenceHandle string
	complete       bool
	// recallComplete holds when one recall handle read returns the whole
	// retained detail.
	recallComplete    bool
	unavailableReason string
}

type boundedWarnOutcome struct {
	text        string
	details     map[string]any
	subject     *api.FeedbackSubject
	hasOrig     bool
	origSubject *api.FeedbackSubject
	omitted     bool
	overflow    bool
	retention   advisoryRetentionResult
}

func (m *Service) boundOptionalPostInvokeWarn(
	ctx context.Context,
	decision *oar.Decision,
	initialBody string,
	needsSep bool,
	meta guidance.AdvisoryDeliveryMeta,
) boundedWarnOutcome {
	rawDetails := Details(decision.Rule, decision.Data)
	// Keep selected raised occurrence identity (including nil Subject) completely
	// independent from the display Subject derived for screened output.
	hasOrig := meta.HasRaisedFeedback
	var origSubject *api.FeedbackSubject
	if hasOrig {
		origSubject = meta.RaisedSubject
	}
	displaySubject := meta.RaisedSubject
	if displaySubject == nil {
		displaySubject = Subject("", decision.Data)
	}
	itemCap := guidance.OptionalPostInvokeCeiling(decision.Emit)
	ceiling := meta.Budget.RemainingFor(itemCap, needsSep)

	// Fail closed on ALL optional paths (within-budget AND overflowing) whenever
	// screening is absent or returns an error: never allow unscreened producer
	// content to escape in inline text, feedback details, subject, or storage.
	if m == nil || m.retention.ScreenText == nil {
		return m.failClosedScreeningOutcome(ctx, decision, hasOrig, origSubject, ceiling, needsSep, meta)
	}
	screenInline := func(text string) (string, error) {
		return m.retention.ScreenText(ctx, meta.SessionID, text)
	}
	screenedInitial, err := screenInline(initialBody)
	if err != nil {
		slog.WarnContext(ctx, "advisory inline screening failed closed", "code", decision.Code, "session_id", meta.SessionID, "error", err)
		return m.failClosedScreeningOutcome(ctx, decision, hasOrig, origSubject, ceiling, needsSep, meta)
	}
	screenedDetails, err := screenDetailsMap(rawDetails, screenInline)
	if err != nil {
		slog.WarnContext(ctx, "advisory details screening failed closed", "code", decision.Code, "session_id", meta.SessionID, "error", err)
		return m.failClosedScreeningOutcome(ctx, decision, hasOrig, origSubject, ceiling, needsSep, meta)
	}
	screenedSubject, err := screenFeedbackSubject(displaySubject, screenInline)
	if err != nil {
		slog.WarnContext(ctx, "advisory subject screening failed closed", "code", decision.Code, "session_id", meta.SessionID, "error", err)
		return m.failClosedScreeningOutcome(ctx, decision, hasOrig, origSubject, ceiling, needsSep, meta)
	}

	if ceiling > 0 && len(screenedInitial) <= ceiling && utf8.ValidString(screenedInitial) {
		if meta.Budget != nil {
			meta.Budget.Record(screenedInitial, needsSep)
		}
		return boundedWarnOutcome{text: screenedInitial, details: screenedDetails, subject: screenedSubject, hasOrig: hasOrig, origSubject: origSubject}
	}

	// Retain authorized detail even when remaining inline budget is zero so
	// omitted warnings do not drop full diagnostic custody.
	ret := m.retainAdvisoryOverflow(ctx, decision, initialBody, meta)
	if ret.unavailableReason == "screening_unavailable" {
		return m.failClosedScreeningOutcome(ctx, decision, hasOrig, origSubject, ceiling, needsSep, meta)
	}
	details := attachAdvisoryRetentionDetails(screenedDetails, ret)
	if ceiling <= 0 {
		return boundedWarnOutcome{details: details, subject: screenedSubject, hasOrig: hasOrig, origSubject: origSubject, omitted: true, overflow: true, retention: ret}
	}
	rendered, ok := renderBoundedAdvisory(ctx, decision, ceiling, toolreach.FromContext(ctx), ret, screenInline)
	if !ok {
		return boundedWarnOutcome{details: details, subject: screenedSubject, hasOrig: hasOrig, origSubject: origSubject, omitted: true, overflow: true, retention: ret}
	}
	if meta.Budget != nil {
		meta.Budget.Record(rendered, needsSep)
	}
	return boundedWarnOutcome{text: rendered, details: details, subject: screenedSubject, hasOrig: hasOrig, origSubject: origSubject, overflow: true, retention: ret}
}

func (m *Service) failClosedScreeningOutcome(
	ctx context.Context,
	decision *oar.Decision,
	hasOrig bool,
	origSubject *api.FeedbackSubject,
	ceiling int,
	needsSep bool,
	meta guidance.AdvisoryDeliveryMeta,
) boundedWarnOutcome {
	ret := advisoryRetentionResult{complete: false, unavailableReason: "screening_unavailable"}
	safeDetails := map[string]any{
		"advisory_detail_complete":           false,
		"advisory_detail_unavailable_reason": "screening_unavailable",
	}
	if decision.Rule != "" {
		safeDetails[oar.PolicyRuleDetailKey] = decision.Rule
	}
	// Only the authored message is free of observed content.
	message := guidance.StaticPolicyMessage(decision.Code.String())
	if ceiling <= 0 || message == "" {
		return boundedWarnOutcome{details: safeDetails, hasOrig: hasOrig, origSubject: origSubject, omitted: true, overflow: true, retention: ret}
	}
	fixed, err := guidance.RenderPolicyCopy(ctx, decision.Code.String(), string(decision.Effect), map[string]string{
		"what": message,
	}, nil)
	if err != nil || fixed == "" || len(fixed) > ceiling || !utf8.ValidString(fixed) {
		return boundedWarnOutcome{details: safeDetails, hasOrig: hasOrig, origSubject: origSubject, omitted: true, overflow: true, retention: ret}
	}
	if meta.Budget != nil {
		meta.Budget.Record(fixed, needsSep)
	}
	return boundedWarnOutcome{text: fixed, details: safeDetails, hasOrig: hasOrig, origSubject: origSubject, overflow: true, retention: ret}
}

func screenFeedbackSubject(sub *api.FeedbackSubject, screen func(string) (string, error)) (*api.FeedbackSubject, error) {
	if sub == nil {
		return nil, nil
	}
	kind, err := screen(sub.Kind)
	if err != nil {
		return nil, err
	}
	id, err := screen(sub.ID)
	if err != nil {
		return nil, err
	}
	return &api.FeedbackSubject{Kind: kind, ID: id}, nil
}

func screenDetailsMap(details map[string]any, screen func(string) (string, error)) (map[string]any, error) {
	if details == nil {
		return nil, nil
	}
	out := make(map[string]any, len(details))
	for k, v := range details {
		sv, err := screenAnyValue(v, screen)
		if err != nil {
			return nil, err
		}
		out[k] = sv
	}
	return out, nil
}

func screenAnyValue(v any, screen func(string) (string, error)) (any, error) {
	switch x := v.(type) {
	case string:
		return screen(x)
	case []string:
		out := make([]string, len(x))
		for i, s := range x {
			ss, err := screen(s)
			if err != nil {
				return nil, err
			}
			out[i] = ss
		}
		return out, nil
	case []map[string]any:
		out := make([]map[string]any, len(x))
		for i, row := range x {
			sr, err := screenDetailsMap(row, screen)
			if err != nil {
				return nil, err
			}
			out[i] = sr
		}
		return out, nil
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			si, err := screenAnyValue(item, screen)
			if err != nil {
				return nil, err
			}
			out[i] = si
		}
		return out, nil
	case map[string]any:
		return screenDetailsMap(x, screen)
	default:
		return v, nil
	}
}

func (m *Service) retainAdvisoryOverflow(
	ctx context.Context,
	decision *oar.Decision,
	fullRender string,
	meta guidance.AdvisoryDeliveryMeta,
) advisoryRetentionResult {
	if m == nil || m.retention.ScreenText == nil {
		return advisoryRetentionResult{complete: false, unavailableReason: "screening_unavailable"}
	}
	list := extractAdvisoryList(decision.Code, decision.Data)
	fullDetail, renderErr := guidance.RenderAdvisoryDocument(ctx, guidance.AdvisoryDocument{
		Code: decision.Code.String(), Tool: meta.ToolName, Revision: meta.Revision, Occurrence: meta.OccurrenceKey,
		Body: fullRender, Items: list,
	})
	if renderErr != nil {
		slog.WarnContext(ctx, "advisory document render failed", "code", decision.Code, "session_id", meta.SessionID, "error", renderErr)
		return advisoryRetentionResult{complete: false, unavailableReason: "unavailable"}
	}
	screened, screenErr := m.retention.ScreenText(ctx, meta.SessionID, fullDetail)
	if screenErr != nil {
		slog.WarnContext(ctx, "advisory overflow screening failed closed", "code", decision.Code, "session_id", meta.SessionID, "error", screenErr)
		return advisoryRetentionResult{complete: false, unavailableReason: "screening_unavailable"}
	}
	maxBytes := guidance.MaxAdvisoryDetailRetentionBytes
	if m.retention.MaxRetentionBytes > 0 {
		maxBytes = m.retention.MaxRetentionBytes
	}
	retained, withinLimit := guidance.BoundRetentionDetail(screened, maxBytes)
	if retained == "" {
		return advisoryRetentionResult{complete: false, unavailableReason: "unavailable"}
	}
	complete := list.Complete && withinLimit

	res := advisoryRetentionResult{complete: complete}
	if m.retention.OutputViews != nil && strings.TrimSpace(m.retention.DataDir) != "" &&
		strings.TrimSpace(meta.SessionID) != "" && strings.TrimSpace(meta.ProjectID) != "" &&
		strings.TrimSpace(meta.SessionOutputDir) != "" {
		hostDataDir := project.HostDataDir(m.retention.DataDir, meta.ProjectID)
		if hostDataDir != "" {
			_, _ = project.EnsureHostDataDir(m.retention.DataDir, meta.ProjectID)
		}
		relPath, sha, err := tooloutput.WriteAdvisoryDetailBlob(ctx, hostDataDir, tooloutput.Screened(retained))
		if err != nil {
			res.unavailableReason = "unavailable"
			slog.WarnContext(ctx, "advisory overflow blob write failed", "code", decision.Code, "session_id", meta.SessionID, "error", err)
		} else {
			view, pubErr := m.retention.OutputViews.Publish(ctx, outputviews.PublishRequest{
				SessionID:      meta.SessionID,
				ProjectID:      meta.ProjectID,
				OccurrenceKey:  advisoryOccurrenceKey(meta, decision.Code.String()),
				ToolName:       meta.ToolName,
				ToolCallID:     meta.ToolCallID,
				BlobRelPath:    relPath,
				BlobSHA256:     sha,
				Representation: outputviews.RepresentationText,
				Complete:       complete,
				RetainedBytes:  int64(len(retained)),
				OriginalBytes:  int64(len(screened)),
				Origin:         "advisory",
				OutputDir:      meta.SessionOutputDir,
			})
			if pubErr != nil {
				res.unavailableReason = "unavailable"
				if errors.Is(pubErr, outputviews.ErrQuotaExceeded) {
					res.unavailableReason = "quota_exceeded"
				}
				slog.WarnContext(ctx, "advisory sibling output view unavailable",
					"code", decision.Code, "session_id", meta.SessionID, "reason", res.unavailableReason, "error", pubErr)
			} else {
				res.outputPath = view.OutputPath
			}
		}
	}
	if m.retention.CommitAdvisoryEvidence != nil && strings.TrimSpace(meta.SessionID) != "" {
		handle, err := m.retention.CommitAdvisoryEvidence(ctx, meta.SessionID, meta.ProjectID, meta.ToolName, retained, !complete)
		if err != nil {
			if res.outputPath == "" && res.unavailableReason == "" {
				res.unavailableReason = "unavailable"
			}
			slog.WarnContext(ctx, "advisory evidence commit failed", "code", decision.Code, "session_id", meta.SessionID, "error", err)
		} else {
			res.evidenceHandle = strings.TrimSpace(handle)
			res.recallComplete = complete && strings.Count(strings.TrimRight(retained, "\n"), "\n") < recall.BodyMaxLines
		}
	}
	if res.outputPath == "" && res.evidenceHandle == "" {
		res.complete = false
		if res.unavailableReason == "" {
			res.unavailableReason = "unavailable"
		}
	}
	return res
}

func advisoryOccurrenceKey(meta guidance.AdvisoryDeliveryMeta, code string) string {
	base := strings.TrimSpace(meta.OccurrenceKey)
	if base == "" {
		base = strings.TrimSpace(meta.ToolCallID)
	}
	rev := strings.TrimSpace(meta.Revision)
	if base == "" {
		return ""
	}
	if rev != "" {
		return "advisory:" + base + ":" + rev + ":" + strings.TrimSpace(code)
	}
	return "advisory:" + base + ":" + strings.TrimSpace(code)
}

func attachAdvisoryRetentionDetails(details map[string]any, ret advisoryRetentionResult) map[string]any {
	out := maps.Clone(details)
	if out == nil {
		out = map[string]any{}
	}
	if ret.outputPath != "" {
		out["advisory_output_path"] = ret.outputPath
	}
	if ret.evidenceHandle != "" {
		out["advisory_evidence_handle"] = ret.evidenceHandle
	}
	out["advisory_detail_complete"] = ret.complete
	if ret.unavailableReason != "" {
		out["advisory_detail_unavailable_reason"] = ret.unavailableReason
	}
	return out
}

// extractAdvisoryList decodes producer-specific list items, totals, and
// completeness flags from Decision.Data. It cannot be derived from the OAR
// policy catalog because each producer names its list, total and
// completeness facts differently, which requires_facts does not describe.
func extractAdvisoryList(code policycode.Code, data map[string]any) guidance.AdvisoryItems {
	if data == nil {
		return guidance.AdvisoryItems{Complete: true}
	}
	switch code {
	case policycode.GrepStoppedFiles:
		items := stringSliceFromAny(data["grep_stopped_inputs"])
		total := intFromAny(data["grep_stopped_count"], len(items))
		complete := boolFromAny(data["grep_stopped_inputs_complete"]) && len(items) >= total
		return guidance.AdvisoryItems{Names: items, Total: total, Complete: complete}
	case policycode.OptionalProtectedReadWithheld:
		items := stringSliceFromAny(data["paths"])
		complete := boolFromAny(data["optional_read_paths_complete"])
		return guidance.AdvisoryItems{Names: items, Total: len(items), Complete: complete}
	case policycode.SyntaxCheckOverridden:
		items := stringSliceFromAny(data["paths"])
		total := intFromAny(data["paths_total"], len(items))
		complete := boolFromAny(data["paths_complete"]) && len(items) >= total
		return guidance.AdvisoryItems{Names: items, Total: total, Complete: complete}
	case policycode.EditorconfigMismatch:
		items := stringSliceFromAny(data["editorconfig_entries"])
		total := intFromAny(data["editorconfig_entries_total"], len(items))
		complete := boolFromAny(data["editorconfig_entries_complete"]) && len(items) >= total
		return guidance.AdvisoryItems{Names: items, Total: total, Complete: complete}
	default:
		return guidance.AdvisoryItems{Complete: true}
	}
}

func renderBoundedAdvisory(
	ctx context.Context,
	decision *oar.Decision,
	ceiling int,
	reach toolreach.Request,
	ret advisoryRetentionResult,
	screenInline func(string) (string, error),
) (string, bool) {
	if screenInline == nil {
		return "", false
	}
	longPtr, shortPtr := renderAdvisoryPointers(ctx, reach, ret)
	renderCopy := func(copyMap map[string]string) (string, bool) {
		renderCtx := ctx
		if len(decision.EmittedCopyValues) > 0 {
			kept := make(map[string][]pongoplain.EmittedValue, len(decision.EmittedCopyValues))
			for k, spans := range decision.EmittedCopyValues {
				if copyMap[k] == decision.Copy[k] {
					kept[k] = spans
				}
			}
			if len(kept) > 0 {
				renderCtx = guidance.WithEmittedCopyFields(renderCtx, kept)
			}
		}
		if len(decision.EmittedCopyDynamicSpans) > 0 {
			keptDyn := make(map[string][]pongoplain.ByteSpan, len(decision.EmittedCopyDynamicSpans))
			for k, spans := range decision.EmittedCopyDynamicSpans {
				if copyMap[k] == decision.Copy[k] {
					keptDyn[k] = spans
				}
			}
			if len(keptDyn) > 0 {
				renderCtx = guidance.WithEmittedCopyDynamicSpans(renderCtx, keptDyn)
			}
		}
		rendered, err := guidance.RenderPolicyCopy(renderCtx, decision.Code.String(), string(decision.Effect), copyMap, decision.Data)
		if err != nil || rendered == "" {
			return "", false
		}
		screened, screenErr := screenInline(rendered)
		if screenErr != nil {
			return "", false
		}
		if len(screened) > ceiling || !utf8.ValidString(screened) {
			return "", false
		}
		return screened, true
	}

	base := maps.Clone(decision.Copy)
	if base == nil {
		base = map[string]string{}
	}
	dropOrder := [][]string{
		{"instead"},
		{"instead", "why"},
		{"instead", "why", "fix"},
		{"instead", "why", "fix", "cause"},
	}
	list := extractAdvisoryList(decision.Code, decision.Data)
	shortWhat := conciseSummaryWhat(decision)

	tryWithPointer := func(ptr string) (string, bool) {
		// Stage 1: Deterministic field shrink (drop instead -> why -> fix -> cause).
		for _, drops := range dropOrder {
			candidate := maps.Clone(base)
			for _, k := range drops {
				delete(candidate, k)
			}
			if ptr != "" {
				candidate["instead"] = ptr
			}
			if rendered, ok := renderCopy(candidate); ok {
				return rendered, true
			}
		}
		// Stage 2: Bounded producer list shrink (whole sanitized names only).
		if len(list.Names) > 0 {
			for _, k := range []int{8, 4, 2, 1, 0} {
				if k > len(list.Names) {
					continue
				}
				what, err := guidance.RenderAdvisoryItems(ctx, strings.TrimRight(shortWhat, ". "), list, k)
				if err != nil {
					return "", false
				}
				candidate := map[string]string{"what": what}
				if ptr != "" {
					candidate["instead"] = ptr
				}
				if rendered, ok := renderCopy(candidate); ok {
					return rendered, true
				}
			}
		}
		// Stage 3: Concise summary template with pointer (or Stage 4 without pointer).
		candidate := map[string]string{"what": shortWhat}
		if ptr != "" {
			candidate["instead"] = ptr
		}
		return renderCopy(candidate)
	}

	// Pass 1: When a usable actionable pointer is reachable, prefer a fitting
	// template WITH that pointer across Stages 1, 2, and 3 before falling back
	// to any pointerless template.
	for _, ptr := range uniqueNonEmpty(longPtr, shortPtr) {
		if rendered, ok := tryWithPointer(ptr); ok {
			return rendered, true
		}
	}

	// Pass 2: No reachable pointer (or no template fits with a pointer); keep
	// self-contained bounded summaries including no-reader list summaries.
	return tryWithPointer("")
}

func canRecallHandle(reach toolreach.Request) bool {
	return reach.Known() && reach.Status("recall") == toolreach.Callable && reach.AcceptsField("recall", "query")
}

// renderAdvisoryPointers names the location the reader can open for the whole
// advisory, in a long and a short form; both are empty when there is none.
func renderAdvisoryPointers(ctx context.Context, reach toolreach.Request, ret advisoryRetentionResult) (longPtr, shortPtr string) {
	hasFile := reach.CanReadOutputFile() && ret.outputPath != ""
	hasRecall := canRecallHandle(reach) && ret.evidenceHandle != ""
	facts := map[string]any{}
	switch {
	case hasFile:
		facts["path"], facts["complete"] = ret.outputPath, ret.complete
	case hasRecall:
		facts["handle"], facts["complete"] = ret.evidenceHandle, ret.recallComplete
	default:
		return "", ""
	}
	render := func() string {
		text, err := guidance.RenderGuidanceWithReach(ctx, reach, "advisory/detail", facts)
		if err != nil {
			slog.WarnContext(ctx, "advisory location render failed", "error", err)
			return ""
		}
		return text
	}
	facts["short"] = true
	shortPtr = render()
	facts["short"] = false
	if hasFile && hasRecall && ret.recallComplete {
		facts["handle"] = ret.evidenceHandle
	}
	return render(), shortPtr
}

func conciseSummaryWhat(decision *oar.Decision) string {
	if msg := strings.TrimSpace(decision.Copy["message"]); msg != "" {
		return guidance.SanitizeInlineDisplayToken(msg)
	}
	return decision.Code.String()
}

func uniqueNonEmpty(values ...string) []string {
	var out []string
	for _, v := range values {
		if v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

func stringSliceFromAny(raw any) []string {
	switch v := raw.(type) {
	case []string:
		return append([]string(nil), v...)
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func intFromAny(raw any, fallback int) int {
	switch v := raw.(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		return fallback
	}
}

func boolFromAny(raw any) bool {
	if v, ok := raw.(bool); ok {
		return v
	}
	return true
}
