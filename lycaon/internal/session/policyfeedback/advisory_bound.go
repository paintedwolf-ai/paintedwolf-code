package policyfeedback

import (
	"context"
	"errors"
	"fmt"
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

const screeningUnavailableSummary = "Advisory details withheld while secret screening is unavailable."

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
	if ceiling <= 0 {
		return boundedWarnOutcome{details: safeDetails, hasOrig: hasOrig, origSubject: origSubject, omitted: true, overflow: true, retention: ret}
	}
	fixed, err := guidance.RenderPolicyCopy(ctx, decision.Code.String(), string(decision.Effect), map[string]string{
		"what": screeningUnavailableSummary,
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
	fullDetail, producerComplete := buildAdvisoryDetailDocument(decision, fullRender, meta)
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
	complete := producerComplete && withinLimit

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
				Representation: "text",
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

func buildAdvisoryDetailDocument(decision *oar.Decision, fullRender string, meta guidance.AdvisoryDeliveryMeta) (string, bool) {
	var b strings.Builder
	fmt.Fprintf(&b, "Advisory: %s\n", decision.Code)
	if meta.ToolName != "" {
		fmt.Fprintf(&b, "Tool: %s\n", meta.ToolName)
	}
	if meta.Revision != "" {
		fmt.Fprintf(&b, "Revision: %s\n", meta.Revision)
	}
	if meta.OccurrenceKey != "" {
		fmt.Fprintf(&b, "Occurrence: %s\n", meta.OccurrenceKey)
	}
	b.WriteString("\n")
	b.WriteString(strings.TrimSpace(fullRender))

	list, complete := extractAdvisoryList(decision.Code.String(), decision.Data)
	if len(list.items) > 0 {
		b.WriteString("\n\nItems:\n")
		for _, item := range list.items {
			b.WriteString("- ")
			b.WriteString(guidance.SanitizeInlineDisplayToken(item))
			b.WriteByte('\n')
		}
		if !complete {
			b.WriteString("(incomplete coverage: producer hit collection bound)\n")
		} else if list.total > len(list.items) {
			fmt.Fprintf(&b, "(%d total items; %d retained)\n", list.total, len(list.items))
		}
	}
	return strings.TrimRight(b.String(), "\n"), complete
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

type advisoryListInfo struct {
	items []string
	total int
}

// extractAdvisoryList decodes producer-specific list items, totals, and
// completeness flags from Decision.Data. It cannot be derived from the OAR
// policy catalog because each producer uses a distinct fact shape (string
// slices, semicolon-delimited strings, or place maps with separate total and
// omitted keys) that requires_facts does not describe.
func extractAdvisoryList(code string, data map[string]any) (advisoryListInfo, bool) {
	if data == nil {
		return advisoryListInfo{}, true
	}
	switch code {
	case policycode.GrepStoppedFiles.String():
		items := stringSliceFromAny(data["grep_stopped_inputs"])
		total := intFromAny(data["grep_stopped_count"], len(items))
		complete := boolFromAny(data["grep_stopped_inputs_complete"]) && len(items) >= total
		return advisoryListInfo{items: items, total: total}, complete
	case "OPTIONAL_PROTECTED_READ_WITHHELD":
		items := stringSliceFromAny(data["paths"])
		complete := boolFromAny(data["optional_read_paths_complete"])
		return advisoryListInfo{items: items, total: len(items)}, complete
	case "SYNTAX_CHECK_OVERRIDDEN":
		items := stringSliceFromAny(data["paths"])
		total := intFromAny(data["paths_total"], len(items))
		complete := boolFromAny(data["paths_complete"]) && len(items) >= total
		return advisoryListInfo{items: items, total: total}, complete
	case policycode.SourceAnalysisUnavailable.String():
		items := stringSliceFromAny(data["parse_paths"])
		total := intFromAny(data["parse_failure_count"], len(items))
		complete := len(items) >= total
		return advisoryListInfo{items: items, total: total}, complete
	case policycode.EditorconfigMismatch.String():
		if _, hasStructured := data["editorconfig_entries"]; hasStructured {
			items := stringSliceFromAny(data["editorconfig_entries"])
			total := intFromAny(data["editorconfig_entries_total"], len(items))
			complete := boolFromAny(data["editorconfig_entries_complete"]) && len(items) >= total
			return advisoryListInfo{items: items, total: total}, complete
		}
		// Legacy display-only editorconfig_lines carries joined prose without
		// item boundaries; treat it as opaque rather than splitting on "; ".
		if raw, _ := data["editorconfig_lines"].(string); raw != "" {
			return advisoryListInfo{}, false
		}
		return advisoryListInfo{}, true
	case policycode.SecretReferenceNotResolved.String():
		items := pythonPlaceLabels(data["secret_unresolved_places"])
		total := intFromAny(data["secret_unresolved_places_total"], len(items))
		omitted := intFromAny(data["secret_unresolved_places_omitted"], 0)
		complete := omitted == 0 && len(items) >= total
		return advisoryListInfo{items: items, total: total}, complete
	default:
		return advisoryListInfo{}, true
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
	longPtr, shortPtr := buildAdvisoryPointers(reach, ret)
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
	list, complete := extractAdvisoryList(decision.Code.String(), decision.Data)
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
		if len(list.items) > 0 {
			for _, k := range []int{8, 4, 2, 1, 0} {
				if k > len(list.items) {
					continue
				}
				candidate := map[string]string{"what": boundedListSummaryWhat(decision, list, complete, k)}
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

func buildAdvisoryPointers(reach toolreach.Request, ret advisoryRetentionResult) (longPtr, shortPtr string) {
	canReadFile := reach.CanReadOutputFile()
	canRecall := canRecallHandle(reach)

	prefix := "Full detail"
	if !ret.complete {
		prefix = "Partial detail"
	}
	hasFile := canReadFile && ret.outputPath != ""
	hasRecall := canRecall && ret.evidenceHandle != ""

	switch {
	case hasFile && hasRecall && ret.recallComplete:
		longPtr = fmt.Sprintf("%s: %s (or recall handle:%s).", prefix, ret.outputPath, ret.evidenceHandle)
		shortPtr = fmt.Sprintf("%s: %s.", prefix, ret.outputPath)
	case hasFile:
		longPtr = fmt.Sprintf("%s: %s.", prefix, ret.outputPath)
		shortPtr = longPtr
	case hasRecall:
		recallPrefix := "Full detail"
		if !ret.recallComplete {
			recallPrefix = "Partial detail"
		}
		longPtr = fmt.Sprintf(`%s: recall(query="handle:%s").`, recallPrefix, ret.evidenceHandle)
		shortPtr = fmt.Sprintf("%s: recall handle:%s.", recallPrefix, ret.evidenceHandle)
	case ret.unavailableReason == "quota_exceeded":
		longPtr = "Full detail unavailable (session output quota exceeded)."
		shortPtr = "Detail unavailable (quota)."
	case ret.unavailableReason != "":
		longPtr = "Full detail unavailable."
		shortPtr = longPtr
	}
	return longPtr, shortPtr
}

func boundedListSummaryWhat(decision *oar.Decision, list advisoryListInfo, complete bool, maxShown int) string {
	formatted := guidance.FormatBoundedList(list.items, list.total, complete, maxShown)
	msg := conciseSummaryWhat(decision)
	return fmt.Sprintf("%s: %s.", strings.TrimRight(msg, ". "), formatted)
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

func pythonPlaceLabels(raw any) []string {
	rows, ok := raw.([]map[string]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		kind, _ := row["kind"].(string)
		count := intFromAny(row["count"], 0)
		if kind == "file" {
			path, _ := row["path"].(string)
			out = append(out, fmt.Sprintf("%s (%d)", path, count))
		} else if kind != "" {
			out = append(out, fmt.Sprintf("%s (%d)", kind, count))
		}
	}
	return out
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
