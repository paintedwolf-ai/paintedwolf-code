package kick

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/prompts"
)

// Only the current worker attempt may contribute cached proof.
func (m kickMeta) forObservation(live CoordinatorKickRenderContext) kickMeta {
	obs := live.ObservedWorker
	if obs == nil {
		return m
	}
	if obs.Attempt == 0 || obs.Attempt != m.workerAttempt || live.DecisionPending != (len(m.workerDecisionRequest) > 0) {
		m.workerDigest = ""
		m.completedAt = nil
	}
	m.workerDecisionRequest = nil
	if live.DecisionPending {
		worker, _ := live.CompletedResult["worker"].(string)
		WithWorkerDecisionRequest(obs.Decision, worker)(&m)
	}
	return m
}

func buildKickRenderData(ctx context.Context, meta kickMeta, live CoordinatorKickRenderContext, now time.Time) map[string]any {
	meta = meta.forObservation(live)
	data := map[string]any{}
	if live.WorkflowID != "" {
		data["workflow_id"] = live.WorkflowID
	}
	if live.CurrentPhase != "" {
		data["current_phase"] = live.CurrentPhase
	}
	if meta.completedAt != nil {
		if rel := FormatKickRelativeAgo(now, *meta.completedAt); rel != "" {
			data["completed_ago"] = rel
		}
	}
	if meta.workerDigest != "" {
		data["worker_digest"] = meta.workerDigest
	}
	if len(meta.workerDecisionRequest) > 0 {
		data["last_worker_decision_request"] = meta.workerDecisionRequest
	}
	if meta.evidenceDigest != "" {
		data["evidence_digest"] = meta.evidenceDigest
	}
	if meta.commandCompletion != "" {
		data["command_completion"] = meta.commandCompletion
	}
	if meta.commandRefusal != nil {
		if rendered := strings.TrimSpace(meta.commandRefusal(ctx)); rendered != "" {
			data["command_refusal"] = rendered
		}
	}
	if meta.topologyOutput != "" {
		data["topology_output"] = meta.topologyOutput
	}
	if meta.designForkCriterion != "" {
		data["options_criterion"] = meta.designForkCriterion
	}
	if meta.fanoutPlanText != "" {
		data["fanout_plan"] = meta.fanoutPlanText
	}
	if meta.maxFanoutLegs > 0 {
		data["max_fanout_legs"] = meta.maxFanoutLegs
	}
	if live.BatchPhase != "" {
		data["batch_phase"] = live.BatchPhase
	}
	if live.PendingOverlays > 0 {
		data["pending_overlays"] = live.PendingOverlays
	}
	if live.PartialWorkers > 0 {
		data["partial_workers"] = live.PartialWorkers
	}
	if len(live.PartialWorkerNames) > 0 {
		data["partial_worker_names"] = append([]string(nil), live.PartialWorkerNames...)
	}
	if len(meta.promotedPaths) > 0 {
		data["promoted_paths"] = append([]string(nil), meta.promotedPaths...)
	}
	if live.AdvanceWhenGateMet != "" {
		data["advance_when_gate_met"] = live.AdvanceWhenGateMet
	}
	if live.ProgressClosureArmed && live.ProgressOpenItems > 0 {
		data["progress_closure_armed"] = true
		data["progress_open_items"] = live.ProgressOpenItems
	}
	if len(live.FailedLeaves) > 0 {
		data["failed_leaves"] = append([]string(nil), live.FailedLeaves...)
	}
	if len(live.GateObligations) > 0 {
		data["gate_obligations"] = prompts.GateObligationRows(live.GateObligations)
	}
	if meta.scanID != "" {
		data["scan_id"] = meta.scanID
		data["scan_status"] = meta.scanStatus
		data["scan_categories"] = meta.scanCategories
		data["scan_findings_count"] = meta.scanFindingsCount
	}
	if meta.workerRoundNotice != nil {
		meta.workerRoundNotice.renderData(data)
	}
	for k, v := range meta.vars {
		data[k] = v
	}
	if len(live.CompletedResult) > 0 {
		data["worker_result"] = live.CompletedResult
	}
	data["siblings_in_flight"] = live.WorkersInFlight
	data["results_pending"] = live.PendingOverlays
	if live.DecisionPending || len(meta.workerDecisionRequest) > 0 {
		data["decision_pending"] = true
	}
	if live.DirectWorkReturns {
		data["direct_work_returns"] = true
	}
	if live.CanResumeWait {
		data["can_resume_wait"] = true
	}
	if live.SuppressGroupAction {
		data["suppress_group_action"] = true
	}
	if live.splitPartsDelim != "" {
		data["split_parts"] = live.splitPartsDelim
	}
	return data
}

func (k *KickEngine) resolveHintTarget(ctx context.Context, sessionID, kickID string, target kickRenderTarget) (string, bool, error) {
	switch target.kind {
	case renderTargetHint:
		code := strings.TrimSpace(target.hintCode)
		if code == "" {
			return "", true, fmt.Errorf("kick %q: empty hint code", kickID)
		}
		if target.resolveHint == nil {
			return code, true, nil
		}
		text, _ := target.resolveHint(code)
		if strings.TrimSpace(text) == "" {
			return code, true, nil
		}
		return strings.TrimSpace(text), true, nil
	case renderTargetTemplate:
		return "", false, nil
	default:
		fn := k.stemHints.Load()
		if fn == nil || *fn == nil {
			fn = defaultStemHints.Load()
		}
		if fn != nil && *fn != nil {
			if text, isHint, _ := (*fn)(ctx, sessionID, strings.TrimSpace(kickID)); isHint {
				return strings.TrimSpace(text), true, nil
			}
		}
		return "", false, nil
	}
}

// RenderNow renders a template for the turn opening being written, without
// queueing it.
func (k *KickEngine) RenderNow(ctx context.Context, sessionID, templateID string, live CoordinatorKickRenderContext, opts ...KickOption) (RenderedKick, error) {
	templateID = strings.TrimSpace(templateID)
	var meta kickMeta
	for _, opt := range opts {
		if opt != nil {
			opt(&meta)
		}
	}
	return renderKickParts(templateID, meta, live, func(live CoordinatorKickRenderContext) (string, error) {
		return k.renderCoordinatorKick(ctx, sessionID, templateID, meta, live)
	})
}

func (k *KickEngine) renderCoordinatorKick(ctx context.Context, sessionID, kickID string, meta kickMeta, live CoordinatorKickRenderContext) (string, error) {
	if text, handled, err := k.resolveHintTarget(ctx, sessionID, kickID, meta.renderTarget); handled {
		return text, err
	}
	cfg := k.config()
	if cfg.engine == nil {
		return "", fmt.Errorf("kick %q: prompt engine not configured", kickID)
	}
	if !live.Reader.Valid() {
		return unreadKick(ctx, kickID), nil
	}
	data := buildKickRenderData(ctx, meta, live, time.Now().UTC())
	if err := prompts.MergeCoordinatorKickVarsForTools(data, live.Reader); err != nil {
		return "", fmt.Errorf("kick policy vars: %w", err)
	}
	k.refreshRootRows(ctx, sessionID, meta, live.Reader, data)
	return cfg.engine.RenderKick(ctx, live.Reader, strings.TrimSpace(kickID), data)
}

// RenderSaved renders a kick that is written into a chat instead of queued.
func (k *KickEngine) RenderSaved(ctx context.Context, sessionID, kickID string, reader prompts.Reader, opts ...KickOption) (RenderedKick, error) {
	if !reader.Valid() {
		return RenderedKick{}, fmt.Errorf("kick %q has no reader", kickID)
	}
	var meta kickMeta
	for _, opt := range opts {
		opt(&meta)
	}
	live := CoordinatorKickRenderContext{Reader: reader}
	if meta.renderTarget.parts == PartsInstructionThenWorkerData {
		live.splitPartsDelim = kickPartBoundary
	}
	raw, err := k.renderCoordinatorKick(ctx, sessionID, kickID, meta, live)
	if err != nil {
		return RenderedKick{}, err
	}
	return kickParts(kickID, raw, meta.renderTarget.parts)
}

// unreadKick carries the kick's signal as its host marker when the model call
// it precedes has no Reader to render its copy against.
func unreadKick(ctx context.Context, kickID string) string {
	kickID = strings.TrimSpace(kickID)
	slog.WarnContext(ctx, "kick has no reader for the model call; delivering its marker", "kick", kickID)
	return "[host:" + kickID + "]"
}
