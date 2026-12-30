package guidance

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/guidance/feedback"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

type ToolOutputEnricher struct {
	hints        *HintConfig
	gateFeedback *feedback.GateFeedbackCatalog
	nextSteps    NextStepsResolver

	mu                      sync.Mutex
	lastProgressState       map[string]string
	lastWorkflowProgressKey map[string]string
}

type EnrichInput struct {
	SessionID string
	Session   *api.Session

	Tool   string
	Args   map[string]any
	Output string
	// Facts prevents duplicate enrichment.
	Facts ToolResultFacts

	PlanProgress PlanProgress
	PlanContent  string
	// BlueprintPath is relative to the session root.
	BlueprintPath string
	Workflow      feedback.WorkflowEvaluationContext

	BatchPhase string
}

type EnrichResult struct {
	Output string
	// Facts records raised codes in order.
	Facts                     ToolResultFacts
	ToolSpecificBannerApplied bool
}

func NewToolOutputEnricher(hints *HintConfig, gateFeedback *feedback.GateFeedbackCatalog, nextSteps NextStepsResolver) *ToolOutputEnricher {
	return &ToolOutputEnricher{
		hints:                   hints,
		gateFeedback:            gateFeedback,
		nextSteps:               nextSteps,
		lastProgressState:       make(map[string]string),
		lastWorkflowProgressKey: make(map[string]string),
	}
}

// ForgetSession drops per-session enricher maps.
func (e *ToolOutputEnricher) ForgetSession(sessionID string) {
	if e == nil {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}
	e.mu.Lock()
	delete(e.lastProgressState, sessionID)
	delete(e.lastWorkflowProgressKey, sessionID)
	e.mu.Unlock()
}

func (e *ToolOutputEnricher) Enrich(ctx context.Context, in EnrichInput) EnrichResult {
	if strings.TrimSpace(in.Output) == "" || in.Session == nil {
		return EnrichResult{Output: in.Output, Facts: in.Facts}
	}

	acc := newEnrichAccumulator(in.Output, in.Facts)
	var toolSpecific bool
	toolSpecific = e.appendRaisedBanners(ctx, in, acc) || toolSpecific
	toolSpecific = e.renderRecordOutcomeNotices(in, acc) || toolSpecific
	toolSpecific = e.renderSecretReceiptIfPresent(ctx, in, acc) || toolSpecific
	toolSpecific = e.renderPeriodHintIfPresent(ctx, acc) || toolSpecific
	toolSpecific = e.appendTUINotDrivenIfNeeded(ctx, in, acc) || toolSpecific
	if strings.TrimSpace(in.Session.ParentSessionID) == "" {
		toolSpecific = e.appendToolSpecificBanners(ctx, in, acc) || toolSpecific
		e.appendPendingFeedbackLine(in, acc)
		toolSpecific = e.appendWorkflowGateBanner(ctx, in, acc) || toolSpecific
		toolSpecific = e.appendWorkflowPhaseExitRequired(ctx, in, acc) || toolSpecific
		e.appendWorkflowProgressLine(in, acc)
		e.appendSpecProgressBannerIfNeeded(ctx, in, acc, toolSpecific)
	}
	return EnrichResult{
		Output:                    acc.body,
		Facts:                     acc.facts,
		ToolSpecificBannerApplied: toolSpecific,
	}
}

func (e *ToolOutputEnricher) renderRecordOutcomeNotices(in EnrichInput, acc *enrichAccumulator) bool {
	lines := RenderRecordOutcomeNotices(in.Facts.RecordOutcomeNotices)
	if unknownLine := RenderRecordOutcomeUnknown(in.Facts.RecordOutcomeNoticesUnknown, in.Facts.RecordOutcomeUnknownRelations); unknownLine != "" {
		lines = append(lines, unknownLine)
	}
	for _, line := range lines {
		acc.appendLine(line)
	}
	return len(lines) > 0
}

func (e *ToolOutputEnricher) appendRaisedBanners(ctx context.Context, in EnrichInput, acc *enrichAccumulator) bool {
	if e == nil || e.hints == nil {
		return false
	}
	appended := false
	for _, code := range in.Facts.Codes {
		entry, ok := e.hints.HintCodes[code.String()]
		if !ok || strings.TrimSpace(entry.Emit) != EmitBanner || acc.facts.RenderedCode(code) {
			continue
		}
		message := e.bannerMessage(ctx, code.String(), in.Facts.FeedbackFor(code).Details)
		if message == "" {
			continue
		}
		acc.render(code, message)
		appended = true
	}
	return appended
}

func (e *ToolOutputEnricher) appendTUINotDrivenIfNeeded(ctx context.Context, in EnrichInput, acc *enrichAccumulator) bool {
	if !toolcontract.ProgramResultTool(strings.TrimSpace(in.Tool)) {
		return false
	}
	if acc.facts.HasCode(policycode.TuiNotDriven) {
		return true
	}
	if !outputLooksLikePipedTUI(acc.body) {
		return false
	}
	return acc.raise(policycode.TuiNotDriven, e.bannerMessage(ctx, policycode.TuiNotDriven.String(), map[string]any{"tool": in.Tool}))
}

func (e *ToolOutputEnricher) appendSpecProgressBannerIfNeeded(ctx context.Context, in EnrichInput, acc *enrichAccumulator, toolSpecificApplied bool) {
	if toolSpecificApplied {
		return
	}
	if in.Workflow.RunActive && strings.TrimSpace(in.Workflow.WorkflowID) != "" && len(in.Workflow.FailedLeaves) > 0 {
		return
	}
	if in.Session == nil || in.Session.Posture != api.SessionPostureSpec {
		return
	}
	if strings.TrimSpace(in.PlanProgress.ChecklistHash) == "" || strings.TrimSpace(in.SessionID) == "" {
		return
	}
	state, err := json.Marshal(in.PlanProgress)
	if err != nil {
		return
	}
	key := string(state)
	e.mu.Lock()
	last := e.lastProgressState[in.SessionID]
	if last == key {
		e.mu.Unlock()
		return
	}
	e.lastProgressState[in.SessionID] = key
	e.mu.Unlock()

	compact := formatProgressCompact(in.PlanProgress, fmt.Sprintf("%d", in.PlanProgress.PhaseInferred))
	acc.raise(policycode.SpecPostureProgress, e.bannerMessage(ctx, policycode.SpecPostureProgress.String(), map[string]any{
		"phase":       in.PlanProgress.PhaseInferred,
		"phase_name":  in.PlanProgress.PhaseInferredName,
		"next_action": in.PlanProgress.NextAction,
		"progress":    compact,
	}))
}

func (e *ToolOutputEnricher) appendWorkflowGateBanner(ctx context.Context, in EnrichInput, acc *enrichAccumulator) bool {
	leaves := feedback.ActionableFailedLeaves(in.Tool, in.Workflow.FailedLeaves)
	if e == nil || len(leaves) == 0 {
		return false
	}
	msg, ok := e.gateFeedbackMessage(ctx, in, leaves)
	if !ok {
		msg = e.bannerMessage(ctx, policycode.WorkflowGateBlocked.String(), map[string]any{
			"tool":    in.Tool,
			"phase":   in.Workflow.CurrentPhase,
			"blocked": strings.Join(leaves, ","),
		})
	}
	// A blocked workflow_advance is a rejection; on other tools the gate is a banner.
	if feedback.IsWorkflowAdvance(in.Tool) {
		return acc.raiseRejection(policycode.WorkflowGateBlocked, msg)
	}
	return acc.raise(policycode.WorkflowGateBlocked, msg)
}

func (e *ToolOutputEnricher) appendWorkflowPhaseExitRequired(ctx context.Context, in EnrichInput, acc *enrichAccumulator) bool {
	if e == nil || !in.Workflow.CoordinatorPhaseExitRequired() {
		return false
	}
	return acc.raise(policycode.WorkflowPhaseExitRequired, e.bannerMessage(ctx, policycode.WorkflowPhaseExitRequired.String(), map[string]any{
		"workflow_id": in.Workflow.WorkflowID,
		"phase":       in.Workflow.CurrentPhase,
	}))
}

func (e *ToolOutputEnricher) gateFeedbackMessage(ctx context.Context, in EnrichInput, leaves []string) (string, bool) {
	if e == nil || e.gateFeedback == nil || len(leaves) == 0 {
		return "", false
	}
	extras := feedback.PlanStubGateExtras(in.PlanContent)
	feedbackCtx := feedback.GateFeedbackContext(in.Workflow, extras)
	for _, leaf := range leaves {
		leaf = strings.TrimSpace(leaf)
		if leaf == "" || !e.gateFeedback.Has(leaf) {
			continue
		}
		msg, err := e.gateFeedback.RenderGateFeedback(ctx, leaf, feedbackCtx)
		if err != nil || strings.TrimSpace(msg) == "" {
			continue
		}
		return msg, true
	}
	return "", false
}

func (e *ToolOutputEnricher) appendWorkflowProgressLine(in EnrichInput, acc *enrichAccumulator) {
	wf := in.Workflow
	leaves := feedback.ActionableFailedLeaves(in.Tool, wf.FailedLeaves)
	if !wf.RunActive || strings.TrimSpace(wf.CurrentPhase) == "" || len(leaves) == 0 {
		return
	}
	filtered := wf
	filtered.FailedLeaves = leaves
	key := feedback.ProgressDedupKey(filtered)
	if key == "" || strings.TrimSpace(in.SessionID) == "" {
		return
	}
	e.mu.Lock()
	last := e.lastWorkflowProgressKey[in.SessionID]
	if last == key {
		e.mu.Unlock()
		return
	}
	e.lastWorkflowProgressKey[in.SessionID] = key
	e.mu.Unlock()

	acc.appendLine("Progress: " + feedback.FormatWorkflowProgress(wf.CurrentPhase, leaves, ""))
}

func (e *ToolOutputEnricher) appendPendingFeedbackLine(in EnrichInput, acc *enrichAccumulator) {
	if in.Session == nil || in.Args == nil {
		return
	}
	line, _ := in.Args["_pending_feedback_line"].(string)
	acc.appendLine(line)
}

// appendToolSpecificBanners raises the mid-batch ask banner: ask_user returns
// only after its question is pending, and the batch phase is a session fact.
func (e *ToolOutputEnricher) appendToolSpecificBanners(ctx context.Context, in EnrichInput, acc *enrichAccumulator) bool {
	if in.Tool != toolcontract.ToolAskUser || !askUserMidBatch(in) {
		return false
	}
	return acc.raise(policycode.AskUserMidBatch,
		e.bannerMessage(ctx, policycode.AskUserMidBatch.String(), map[string]any{"tool": in.Tool, "batch_phase": in.BatchPhase}))
}

func askUserMidBatch(in EnrichInput) bool {
	phase := strings.TrimSpace(in.BatchPhase)
	if phase == "" {
		return false
	}
	return phase != batch.PhasePreDispatch
}

// AppendOutputBanner adds a >>> Tool feedback block with a registered hint code.
func AppendOutputBanner(out, code, msg string) string {
	code = strings.TrimSpace(code)
	if code == "" {
		return out
	}
	msg = strings.TrimSpace(msg)
	if msg == "" {
		msg = code
	}
	block := fmt.Sprintf("%s\n%s\n%s %s", markerToolFeedback, msg, codeLinePrefix, code)
	if strings.TrimSpace(out) == "" {
		return block
	}
	return out + "\n\n" + block
}

// renderSecretReceiptIfPresent expands a host receipt marker.
func (e *ToolOutputEnricher) renderSecretReceiptIfPresent(ctx context.Context, in EnrichInput, acc *enrichAccumulator) bool {
	if e == nil || e.hints == nil || !strings.Contains(acc.body, MarkerSecretReceipt) {
		return false
	}

	entry, ok := e.hints.HintCodes[policycode.SecretRedactedReceipt.String()]
	if !ok {
		return false
	}
	lines := strings.Split(acc.body, "\n")
	rendered := false
	for i, line := range lines {
		token, count, parsed := ParseSecretReceiptMarker(line)
		if !parsed {
			continue
		}
		data := map[string]any{"receipt_token": token, "tool": in.Tool}
		what, _, fix := RenderHintFields(ctx, policycode.SecretRedactedReceipt.String(), entry, data, e.nextSteps)
		lines[i] = strings.TrimSpace(what+" "+fix) +
			"\nredacted: " + strconv.Itoa(count) + " · unredact: " + strconv.Quote(token) +
			"\nCode: " + policycode.SecretRedactedReceipt.String()
		rendered = true
	}
	if !rendered {
		return false
	}
	acc.body = strings.Join(lines, "\n")
	acc.facts = acc.facts.WithRendered(policycode.SecretRedactedReceipt)
	return true
}

// renderPeriodHintIfPresent expands a host period marker.
func (e *ToolOutputEnricher) renderPeriodHintIfPresent(ctx context.Context, acc *enrichAccumulator) bool {
	if e == nil || e.hints == nil || !strings.Contains(acc.body, MarkerPeriodHint) {
		return false
	}

	entry, ok := e.hints.HintCodes[policycode.WebSearchYearInQuery.String()]
	if !ok {
		return false
	}
	lines := strings.Split(acc.body, "\n")
	rendered := false
	for i, line := range lines {
		year, parsed := ParsePeriodHintMarker(line)
		if !parsed {
			continue
		}
		what, _, fix := RenderHintFields(ctx, policycode.WebSearchYearInQuery.String(), entry, map[string]any{"year": year}, e.nextSteps)
		lines[i] = strings.TrimSpace(what+" "+fix) + "\nCode: " + policycode.WebSearchYearInQuery.String()
		rendered = true
	}
	if !rendered {
		return false
	}
	acc.body = strings.Join(lines, "\n")
	acc.facts = acc.facts.WithRendered(policycode.WebSearchYearInQuery)
	return true
}

func (e *ToolOutputEnricher) bannerMessage(ctx context.Context, code string, data map[string]any) string {
	if e == nil || e.hints == nil {
		return ""
	}
	entry, ok := e.hints.HintCodes[code]
	if !ok {
		return ""
	}
	return renderHintMessage(ctx, code, entry, data, e.nextSteps)
}
