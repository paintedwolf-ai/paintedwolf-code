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
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// AdvisoryRetentionDeps configures sibling @output/ view and CT09 recall
// evidence retention for overflowing optional tool.post_invoke warnings.
type AdvisoryRetentionDeps struct {
	DataDir                string
	OutputViews            *outputviews.Manager
	CommitAdvisoryEvidence func(ctx context.Context, sessionID, projectID, sourceTool, detail string, truncated bool) (string, error)
	ScreenText             func(ctx context.Context, sessionID, text string) (string, error)
	MaxRetentionBytes      int
}

// AdvisoryDeliveryMeta aliases guidance.AdvisoryDeliveryMeta for policyfeedback callers.
type AdvisoryDeliveryMeta = guidance.AdvisoryDeliveryMeta

// WithAdvisoryDeliveryMeta attaches per-invocation advisory delivery metadata.
func WithAdvisoryDeliveryMeta(ctx context.Context, meta AdvisoryDeliveryMeta) context.Context {
	return guidance.WithAdvisoryDeliveryMeta(ctx, meta)
}

// AdvisoryDeliveryMetaFromContext extracts advisory delivery metadata from ctx.
func AdvisoryDeliveryMetaFromContext(ctx context.Context) AdvisoryDeliveryMeta {
	return guidance.AdvisoryDeliveryMetaFromContext(ctx)
}

// SetAdvisoryRetention configures overflow retention for optional inline warnings.
func (m *Service) SetAdvisoryRetention(deps AdvisoryRetentionDeps) {
	if m != nil {
		m.retention = deps
	}
}

type advisoryRetentionResult struct {
	outputPath        string
	evidenceHandle    string
	complete          bool
	unavailableReason string
}

type boundedWarnOutcome struct {
	text      string
	details   map[string]any
	omitted   bool
	overflow  bool
	retention advisoryRetentionResult
}

func (m *Service) boundOptionalPostInvokeWarn(
	ctx context.Context,
	decision *oar.Decision,
	initialBody string,
	needsSep bool,
	meta AdvisoryDeliveryMeta,
) boundedWarnOutcome {
	details := Details(decision.Rule, decision.Data)
	itemCap := guidance.OptionalPostInvokeCeiling(decision.Code)
	ceiling := meta.Budget.RemainingFor(itemCap, needsSep)
	if ceiling > 0 && len(initialBody) <= ceiling && utf8.ValidString(initialBody) {
		if meta.Budget != nil {
			meta.Budget.Record(initialBody, needsSep)
		}
		return boundedWarnOutcome{text: initialBody, details: details}
	}

	// Retain authorized detail even when remaining inline budget is zero so
	// omitted warnings do not drop full diagnostic custody.
	ret := m.retainAdvisoryOverflow(ctx, decision, initialBody, meta)
	details = attachAdvisoryRetentionDetails(details, ret)
	if ceiling <= 0 {
		return boundedWarnOutcome{details: details, omitted: true, overflow: true, retention: ret}
	}
	var screenInline func(string) (string, error)
	if m != nil && m.retention.ScreenText != nil {
		screenInline = func(text string) (string, error) {
			return m.retention.ScreenText(ctx, meta.SessionID, text)
		}
	}
	rendered, ok := renderBoundedAdvisory(ctx, decision, ceiling, toolreach.FromContext(ctx), ret, screenInline)
	if !ok {
		return boundedWarnOutcome{details: details, omitted: true, overflow: true, retention: ret}
	}
	if meta.Budget != nil {
		meta.Budget.Record(rendered, needsSep)
	}
	return boundedWarnOutcome{text: rendered, details: details, overflow: true, retention: ret}
}

func (m *Service) retainAdvisoryOverflow(
	ctx context.Context,
	decision *oar.Decision,
	fullRender string,
	meta AdvisoryDeliveryMeta,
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
				OccurrenceKey:  advisoryOccurrenceKey(meta, decision.Code),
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

func advisoryOccurrenceKey(meta AdvisoryDeliveryMeta, code string) string {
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

func buildAdvisoryDetailDocument(decision *oar.Decision, fullRender string, meta AdvisoryDeliveryMeta) (string, bool) {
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

	list, complete := extractAdvisoryList(decision.Code, decision.Data)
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

func extractAdvisoryList(code string, data map[string]any) (advisoryListInfo, bool) {
	if data == nil {
		return advisoryListInfo{}, true
	}
	switch code {
	case toolrejection.GrepStoppedFilesCode:
		items := stringSliceFromAny(data["grep_stopped_inputs"])
		total := intFromAny(data["grep_stopped_count"], len(items))
		complete := boolFromAny(data["grep_stopped_inputs_complete"], true) && len(items) >= total
		return advisoryListInfo{items: items, total: total}, complete
	case "OPTIONAL_PROTECTED_READ_WITHHELD":
		items := stringSliceFromAny(data["paths"])
		complete := boolFromAny(data["optional_read_paths_complete"], true)
		return advisoryListInfo{items: items, total: len(items)}, complete
	case "SYNTAX_CHECK_OVERRIDDEN":
		items := stringSliceFromAny(data["paths"])
		total := intFromAny(data["paths_total"], len(items))
		complete := boolFromAny(data["paths_complete"], true) && len(items) >= total
		return advisoryListInfo{items: items, total: total}, complete
	case toolrejection.SourceAnalysisUnavailableCode:
		items := stringSliceFromAny(data["parse_paths"])
		total := intFromAny(data["parse_failure_count"], len(items))
		complete := len(items) >= total
		return advisoryListInfo{items: items, total: total}, complete
	case toolrejection.EditorConfigMismatchCode:
		raw, _ := data["editorconfig_lines"].(string)
		var items []string
		if raw != "" {
			for _, part := range strings.Split(raw, "; ") {
				if p := strings.TrimSpace(part); p != "" {
					items = append(items, p)
				}
			}
		}
		total := intFromAny(data["editorconfig_files_total"], len(items))
		complete := boolFromAny(data["editorconfig_lines_complete"], true)
		return advisoryListInfo{items: items, total: total}, complete
	case toolrejection.SecretReferenceNotResolvedCode:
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
	longPtr, shortPtr := buildAdvisoryPointers(reach, ret)
	renderCopy := func(copyMap map[string]string) (string, bool) {
		rendered, err := guidance.RenderPolicyCopy(ctx, decision.Code, string(decision.Effect), copyMap, decision.Data)
		if err != nil || rendered == "" {
			return "", false
		}
		if screenInline != nil {
			screened, screenErr := screenInline(rendered)
			if screenErr != nil {
				return "", false
			}
			rendered = screened
		}
		if len(rendered) > ceiling || !utf8.ValidString(rendered) {
			return "", false
		}
		return rendered, true
	}

	// Stage 1: Deterministic field shrink (drop instead -> why -> fix -> cause)
	// while keeping the full what and attaching the actionable pointer.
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
	ptrCandidates := append(uniqueNonEmpty(longPtr, shortPtr), "")
	for _, ptr := range ptrCandidates {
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
	}

	// Stage 2: Bounded producer list shrink (whole sanitized names only, never
	// splitting a name, never fabricating a total) + full template re-render.
	list, complete := extractAdvisoryList(decision.Code, decision.Data)
	if len(list.items) > 0 {
		for _, ptr := range ptrCandidates {
			for _, k := range []int{8, 4, 2, 1, 0} {
				if k > len(list.items) {
					continue
				}
				what := boundedListSummaryWhat(decision, list, complete, k)
				candidate := map[string]string{"what": what}
				if ptr != "" {
					candidate["instead"] = ptr
				}
				if rendered, ok := renderCopy(candidate); ok {
					return rendered, true
				}
			}
		}
	}

	// Stage 3: Shorter complete summary template (concise message + actionable pointer).
	shortWhat := conciseSummaryWhat(decision)
	for _, ptr := range uniqueNonEmpty(longPtr, shortPtr) {
		if rendered, ok := renderCopy(map[string]string{"what": shortWhat, "instead": ptr}); ok {
			return rendered, true
		}
	}

	// Stage 4: Self-contained bounded summary without pointer (last resort before omission).
	if rendered, ok := renderCopy(map[string]string{"what": shortWhat}); ok {
		return rendered, true
	}
	// If screening failed on every richer template, still emit a minimal
	// self-contained code summary (no raw user/producer strings) if it fits.
	if rendered, err := guidance.RenderPolicyCopy(ctx, decision.Code, string(decision.Effect), map[string]string{"what": shortWhat}, nil); err == nil &&
		rendered != "" && len(rendered) <= ceiling && utf8.ValidString(rendered) && screenInline == nil {
		return rendered, true
	}
	return "", false
}

func canReadOutputFile(reach toolreach.Request) bool {
	if !reach.Known() {
		return false
	}
	if reach.Status("read") == toolreach.Callable || reach.Status("python") == toolreach.Callable {
		return true
	}
	if reach.Status("command") == toolreach.Callable {
		for _, prog := range []string{"cat", "head", "tail", "sed", "grep", "read", "python"} {
			if reach.Program(prog) {
				return true
			}
		}
	}
	return false
}

func canRecallWindow(reach toolreach.Request) bool {
	if !reach.Known() || reach.Status("recall") != toolreach.Callable {
		return false
	}
	return reach.AcceptsField("recall", "query") && reach.AcceptsField("recall", "window")
}

func buildAdvisoryPointers(reach toolreach.Request, ret advisoryRetentionResult) (longPtr, shortPtr string) {
	canReadFile := canReadOutputFile(reach)
	canRecall := canRecallWindow(reach)

	prefix := "Full detail"
	if !ret.complete {
		prefix = "Partial detail"
	}
	hasFile := canReadFile && ret.outputPath != ""
	hasRecall := canRecall && ret.evidenceHandle != ""

	switch {
	case hasFile && hasRecall:
		longPtr = fmt.Sprintf("%s: %s (or recall handle:%s).", prefix, ret.outputPath, ret.evidenceHandle)
		shortPtr = fmt.Sprintf("%s: %s.", prefix, ret.outputPath)
	case hasFile:
		longPtr = fmt.Sprintf("%s: %s.", prefix, ret.outputPath)
		shortPtr = longPtr
	case hasRecall:
		longPtr = fmt.Sprintf(`%s: recall(query="handle:%s", window={start_line:1}).`, prefix, ret.evidenceHandle)
		shortPtr = fmt.Sprintf("%s: recall handle:%s.", prefix, ret.evidenceHandle)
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
	return decision.Code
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

func boolFromAny(raw any, fallback bool) bool {
	if v, ok := raw.(bool); ok {
		return v
	}
	return fallback
}
