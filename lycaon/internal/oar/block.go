package oar

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/oarcore"
)

// Catalog anchors used as the Emit/Binding block plane.
const (
	AnchorToolPreInvoke            = "tool.pre_invoke"
	AnchorCoordinatorPreInvoke     = "coordinator.pre_invoke"
	AnchorSessionPreInvoke         = "session.pre_invoke"
	AnchorToolHandler              = "tool.handler"
	AnchorToolRejected             = "tool.rejected"
	AnchorCoordinatorPostTurn      = "coordinator.post_turn"
	AnchorCoordinatorCloseoutCheck = "coordinator.closeout_check"
	AnchorCoordinatorMidTurnNote   = "coordinator.mid_turn_note"
	AnchorWorkerFinalize           = "worker.finalize"
	AnchorWorkerReportCheck        = "worker.report_check"
	AnchorToolPost                 = "tool.post_invoke"
	AnchorCredentialAssignment     = "credential.assignment"
	AnchorReferencePublication     = "credential.reference_publication"
	// Content-safety anchors implementing the three core model-IO anchors.
	AnchorContentInput      = "content.input"
	AnchorContentOutput     = "content.output"
	AnchorContentToolResult = "content.tool_result"
)

// ObserveFileHistory publishes the query for a file's recorded changes, or for a
// whole folder's without a path. Both facts are empty when this reader cannot run it.
func (gc *GuardContext) ObserveFileHistory(rootID, path string) {
	if gc == nil {
		return
	}
	if gc.ObservationData == nil {
		gc.ObservationData = map[string]any{}
	}
	gc.ObservationData["file_history_database"], gc.ObservationData["file_history_query"] = gc.Reach.FileHistory(rootID, path)
}

// PutRejectData stores Decision.Data for code without adding to arg_validation_errors.
func (gc *GuardContext) PutRejectData(code string, data map[string]any) {
	if gc == nil || code == "" {
		return
	}
	if gc.RejectData == nil {
		gc.RejectData = map[string]map[string]any{}
	}
	if data == nil {
		data = map[string]any{}
	}
	gc.RejectData[code] = data
	if gc.ObservationData == nil {
		gc.ObservationData = map[string]any{}
	}
	for key, value := range data {
		gc.ObservationData[key] = value
	}
}

// EnableHostAnchors enables all host runtime anchors on pipeline.
func EnableHostAnchors(pipeline *GuardPipeline) {
	if pipeline == nil {
		return
	}
	pipeline.EnableAnchor(AnchorToolHandler)
	pipeline.EnableAnchor(AnchorToolRejected)
	pipeline.EnableAnchor(AnchorToolPreInvoke)
	pipeline.EnableAnchor(AnchorSessionPreInvoke)
	pipeline.EnableAnchor(AnchorCoordinatorPreInvoke)
	pipeline.EnableAnchor(AnchorCoordinatorPostTurn)
	pipeline.EnableAnchor(AnchorCoordinatorCloseoutCheck)
	pipeline.EnableAnchor(AnchorCoordinatorMidTurnNote)
	pipeline.EnableAnchor(AnchorToolPost)
	pipeline.EnableAnchor(AnchorCredentialAssignment)
	pipeline.EnableAnchor(AnchorReferencePublication)
	pipeline.EnableAnchor(AnchorWorkerFinalize)
	pipeline.EnableAnchor(AnchorWorkerReportCheck)
	pipeline.EnableAnchor(AnchorContentInput)
	pipeline.EnableAnchor(AnchorContentOutput)
	pipeline.EnableAnchor(AnchorContentToolResult)
}

// EnableAnchor turns on authoritative EvaluateBlock for a catalog Anchor.
func (p *GuardPipeline) EnableAnchor(anchor string) {
	if p == nil {
		return
	}
	if p.enforcedAnchors == nil {
		p.enforcedAnchors = map[string]bool{}
	}
	p.enforcedAnchors[strings.TrimSpace(anchor)] = true
}

// AnchorEnforced reports whether EvaluateBlock is authoritative for anchor.
func (p *GuardPipeline) AnchorEnforced(anchor string) bool {
	if p == nil || p.enforcedAnchors == nil {
		return false
	}
	return p.enforcedAnchors[strings.TrimSpace(anchor)]
}

// EvaluateBlock runs OAR rules bound to a catalog Anchor and is authoritative
// when EnableAnchor was called for that id.
func (p *GuardPipeline) EvaluateBlock(ctx context.Context, anchor string, gc *GuardContext) (*PipelineResult, error) {
	return p.evaluateBlockMode(ctx, anchor, gc, false)
}

// EvaluateBlockAll runs every matching OAR rule on anchor and collects all
// blocking decisions into res.Decisions so a single refusal can report every
// fault on a row at once.
func (p *GuardPipeline) EvaluateBlockAll(ctx context.Context, anchor string, gc *GuardContext) (*PipelineResult, error) {
	return p.evaluateBlockMode(ctx, anchor, gc, true)
}

func (p *GuardPipeline) evaluateBlockMode(ctx context.Context, anchor string, gc *GuardContext, collectAllBlocks bool) (*PipelineResult, error) {
	res := &PipelineResult{}
	if p == nil {
		return res, nil
	}
	anchor = strings.TrimSpace(anchor)
	if anchor == "" {
		return res, fmt.Errorf("oar: empty block anchor")
	}
	res.Enforced = p.AnchorEnforced(anchor)
	if !res.Enforced {
		return res, nil
	}
	if gc == nil {
		gc = NewGuardContext()
	}
	unlock := p.counters.beginOccurrence(gc.Session.SessionID)
	defer unlock()
	rules := p.effectiveRules(ctx, gc.Session.SessionID)
	if rules == nil {
		return res, nil
	}
	p.registerFactProviders(gc)
	p.observeActivity(gc)
	gc.DeriveToolClassFacts()
	decl := p.declaration()
	holder := newEvalHolderWithDecl(gc, rules, p.counters, decl)
	publishOccurrenceAnchor(gc, anchor, decl)
	p.counters.applyRunCounts(gc, anchor)

	matched, selectionErrors := p.selectRulesForAnchor(holder, rules, anchor, gc)
	if err := p.evaluateMatchedMode(ctx, holder, gc, matched, selectionErrors, StageFromAnchor(anchor), res, collectAllBlocks); err != nil {
		return res, err
	}
	p.counters.recordOccurrence(gc, anchor, res.Decision)
	if err := p.deliverAdvisories(ctx, anchor, gc, res); err != nil {
		return res, err
	}
	if gc.Anchor == CoreAnchorToolPreInvoke && gc.Invocation.Tool != "" && (res.Decision == nil || res.Decision.Effect != oarcore.EffectBlock) {
		p.AdmitTool(gc.Session.SessionID, gc.Invocation.Tool)
	}
	return res, nil
}

// EvaluateAdditionalWarn evaluates only rules matching code on anchor for an
// additional observation from the same tool invocation, without recording a
// second occurrence in counters or re-admitting the tool.
func (p *GuardPipeline) EvaluateAdditionalWarn(ctx context.Context, anchor string, gc *GuardContext, code string) (*PipelineResult, error) {
	res := &PipelineResult{}
	if p == nil {
		return res, nil
	}
	anchor = strings.TrimSpace(anchor)
	code = strings.TrimSpace(code)
	if anchor == "" || code == "" {
		return res, nil
	}
	res.Enforced = p.AnchorEnforced(anchor)
	if !res.Enforced {
		return res, nil
	}
	if gc == nil {
		gc = NewGuardContext()
	}
	rules := p.effectiveRules(ctx, gc.Session.SessionID)
	if rules == nil {
		return res, nil
	}
	p.registerFactProviders(gc)
	p.observeActivity(gc)
	gc.DeriveToolClassFacts()
	decl := p.declaration()
	holder := newEvalHolderWithDecl(gc, rules, p.counters, decl)
	publishOccurrenceAnchor(gc, anchor, decl)
	p.counters.applyRunCounts(gc, anchor)

	matched, selectionErrors := p.selectRulesForAnchor(holder, rules, anchor, gc)
	var filtered []*Rule
	for _, r := range matched {
		if r.ID == code {
			filtered = append(filtered, r)
		}
	}
	if len(filtered) == 0 {
		return res, nil
	}
	if err := p.evaluateMatched(ctx, holder, gc, filtered, selectionErrors, StageFromAnchor(anchor), res); err != nil {
		return res, err
	}
	return res, nil
}

// RenderObservedRule renders a declared block rule matching gc.ObservedRejectCode
// when that rule is bound to a different anchor than anchor (for example, a
// pre-invoke rule such as SESSION_ASK_MODE_ACTIVE raised as a ToolReject during
// execution). Rules bound to anchor itself are not bypassed: if they did not
// match EvaluateBlock, their own selector or condition declined them.
func (p *GuardPipeline) RenderObservedRule(ctx context.Context, anchor string, gc *GuardContext) (*PipelineResult, error) {
	res := &PipelineResult{}
	if p == nil || gc == nil || gc.ObservedRejectCode.IsZero() {
		return res, nil
	}
	anchor = strings.TrimSpace(anchor)
	if anchor == "" {
		return res, fmt.Errorf("oar: empty block anchor")
	}
	res.Enforced = p.AnchorEnforced(anchor)
	if !res.Enforced {
		return res, nil
	}
	rules := p.effectiveRules(ctx, gc.Session.SessionID)
	if rules == nil {
		return res, nil
	}
	r, ok := rules.Get(gc.ObservedRejectCode.String())
	if !ok || r == nil || r.Effect != oarcore.EffectBlock || r.Anchor == anchor || enforcementOff(r) {
		return res, nil
	}
	p.registerFactProviders(gc)
	p.observeActivity(gc)
	gc.DeriveToolClassFacts()
	decl := p.declaration()
	holder := newEvalHolderWithDecl(gc, rules, p.counters, decl)
	publishOccurrenceAnchor(gc, anchor, decl)
	p.counters.applyRunCounts(gc, anchor)

	d, err := decisionFromRule(ctx, holder, r, gc, nil)
	if err != nil {
		return res, err
	}
	res.Decision = &d
	return res, nil
}

func rejectDataFor(gc *GuardContext, code string) map[string]any {
	if gc == nil {
		return nil
	}
	var d map[string]any
	if gc.RejectData != nil {
		d = gc.RejectData[code]
	}
	out := maps.Clone(gc.FeedbackData)
	if out == nil {
		out = map[string]any{}
	}
	maps.Copy(out, d)
	if _, ok := out["tool"]; !ok && gc.Invocation.Tool != "" {
		out["tool"] = gc.Invocation.Tool
	}
	if role := gc.SessionRole(); role != "" {
		if _, ok := out["profile"]; !ok {
			out["profile"] = role
		}
	}
	out["worker_leg"] = gc.Session.WorkerLeg
	return out
}

func (p *GuardPipeline) selectRulesForAnchor(holder *evalHolder, rules *RuleSet, anchor string, gc *GuardContext) ([]*Rule, map[*Rule]error) {
	if rules == nil {
		return nil, nil
	}
	var out []*Rule
	errs := map[*Rule]error{}
	for _, r := range rules.OnAnchor(anchor) {
		if enforcementOff(r) {
			continue
		}
		matches, err := holder.matchesSelector(r, gc)
		if err != nil {
			out = append(out, r)
			errs[r] = err
			continue
		}
		if !matches {
			continue
		}
		out = append(out, r)
	}
	return out, errs
}
