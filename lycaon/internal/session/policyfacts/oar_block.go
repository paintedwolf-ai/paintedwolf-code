package policyfacts

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/session/loopguard"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// tryOARBlock returns policy refusals separately from evaluation errors.
func (m *Service) Block(ctx context.Context, anchor string, sess *api.Session, tool string, args map[string]any, observe func(gc *oar.GuardContext) error) (*guidance.Refusal, bool, error) {
	if m == nil || m.Pipeline == nil || !m.Pipeline.AnchorEnforced(anchor) {
		return nil, false, nil
	}
	gc := oar.NewGuardContext()
	m.FillSessionFacts(ctx, gc, sess, tool, args)
	if m.MCP != nil {
		oar.ObserveMCPStructuralPre(gc, tool, m.MCP)
	}
	if observe != nil {
		if err := observe(gc); err != nil {
			return RejectFromGuardErr(ctx, err), true, nil
		}
	}
	return m.renderBlock(ctx, anchor, gc)
}

// RejectFromGuardErr converts a guard observation error into a refusal.
func RejectFromGuardErr(ctx context.Context, err error) *guidance.Refusal {
	if err == nil {
		return nil
	}
	var nudge *guidance.ErrGroundingNudge
	if errors.As(err, &nudge) && nudge != nil {
		body, renderErr := guidance.RenderPolicyCopy(ctx, nudge.Code, string(oarcore.EffectBlock), nudge.Copy, nudge.Data)
		if renderErr != nil {
			body = nudge.Code
		}
		return guidance.NewRefusal(nudge.Code, body).WithPolicyCopy(nudge.Copy).WithDetails(nudge.Data, nil).WithCause(err)
	}
	return guidance.NewRefusal("", err.Error())
}

// CloseoutBlock runs coordinator.closeout_check after closeout citation facts.
func (m *Service) CloseoutBlock(ctx context.Context, sess *api.Session, gc *oar.GuardContext) (*oar.Decision, error) {
	if m == nil || m.Pipeline == nil || !m.Pipeline.AnchorEnforced(oar.AnchorCoordinatorCloseoutCheck) {
		return nil, fmt.Errorf("closeout citation OAR requires enforced coordinator.closeout_check")
	}
	if gc == nil {
		gc = oar.NewGuardContext()
	}
	m.FillSessionFacts(ctx, gc, sess, "", nil)
	res, err := m.Pipeline.EvaluateBlock(ctx, oar.AnchorCoordinatorCloseoutCheck, gc)
	if err != nil {
		return nil, err
	}
	if res == nil || !res.Enforced {
		return nil, fmt.Errorf("closeout citation OAR EvaluateBlock not enforced")
	}
	if res.Decision == nil {
		return nil, nil
	}
	d := res.Decision
	if d.Effect != oarcore.EffectBlock {
		return nil, nil
	}
	return d, nil
}

// MidTurnNoteFeedback runs coordinator.mid_turn_note. Its rules only warn: the
// pipeline's advisory sink queues the notice for the next model request.
func (m *Service) MidTurnNoteFeedback(ctx context.Context, sess *api.Session, gc *oar.GuardContext) error {
	if m == nil || m.Pipeline == nil || !m.Pipeline.AnchorEnforced(oar.AnchorCoordinatorMidTurnNote) {
		return fmt.Errorf("mid-turn note OAR requires enforced coordinator.mid_turn_note")
	}
	m.FillSessionFacts(ctx, gc, sess, "", nil)
	_, err := m.Pipeline.EvaluateBlock(ctx, oar.AnchorCoordinatorMidTurnNote, gc)
	return err
}

// FinishBlock evaluates the native provisional report checkpoint.
func (m *Service) FinishBlock(ctx context.Context, sess *api.Session, observe func(gc *oar.GuardContext) error) (*guidance.Refusal, bool) {
	if m == nil {
		return nil, false
	}
	gc := oar.NewGuardContext()
	m.FillSessionFacts(ctx, gc, sess, "", nil)
	if observe != nil {
		if err := observe(gc); err != nil {
			return RejectFromGuardErr(ctx, err), true
		}
	}
	if m.Pipeline == nil {
		return nil, false
	}
	anchor := oar.AnchorCoordinatorCloseoutCheck
	if sess != nil && sess.IsWorkerChild() {
		anchor = oar.AnchorWorkerReportCheck
	}
	if !m.Pipeline.AnchorEnforced(anchor) {
		return nil, false
	}
	reject, blocked, err := m.renderBlock(ctx, anchor, gc)
	if err != nil {
		return guidance.NewRefusal("", err.Error()), true
	}
	return reject, blocked
}

// renderOARBlock evaluates an anchor and renders its Decision.
func (m *Service) renderBlock(ctx context.Context, anchor string, gc *oar.GuardContext) (*guidance.Refusal, bool, error) {
	res, err := m.Pipeline.EvaluateBlock(ctx, anchor, gc)
	if err != nil {
		return nil, false, err
	}
	return m.feedback.RenderResult(ctx, anchor, res)
}

// FormatDoomLoopReject evaluates tool.rejected for DOOM_LOOP_REPEAT.
func (m *Service) FormatDoomLoopReject(ctx context.Context, sessionID, tool string, args map[string]any, count int, repeatedCode string) (*guidance.Refusal, error) {
	if m == nil {
		return nil, nil
	}
	var sess *api.Session
	if (m.sessionStore != nil && m.evidenceStore != nil) && sessionID != "" {
		if s, err := m.sessionStore.Get(ctx, sessionID); err == nil {
			sess = s
		}
	}
	if sess == nil {
		sess = &api.Session{ID: sessionID}
	}
	if m.Pipeline == nil || !m.Pipeline.AnchorEnforced(oar.AnchorToolRejected) {
		return nil, nil
	}
	reject, blocked, err := m.Block(ctx, oar.AnchorToolRejected, sess, tool, args, func(gc *oar.GuardContext) error {
		m.ObserveDeferredUnactivated(ctx, gc, sess.ID)
		loopguard.ObserveDoomLoopRepeat(gc, count, tool, repeatedCode, args)
		return nil
	})
	if err != nil {
		return guidance.NewRefusal("", err.Error()), nil
	}
	if blocked {
		return reject, nil
	}
	return nil, nil
}

// EscalateRepeatedCode preserves the original rejection when no escalation matches.
func (m *Service) EscalateRepeatedCode(ctx context.Context, sessionID, tool string, original *guidance.Refusal, total int) *guidance.Refusal {
	if m == nil || total <= 0 || original == nil || original.Code() == "" {
		return nil
	}
	var sess *api.Session
	if (m.sessionStore != nil && m.evidenceStore != nil) && sessionID != "" {
		if s, err := m.sessionStore.Get(ctx, sessionID); err == nil {
			sess = s
		}
	}
	if sess == nil {
		sess = &api.Session{ID: sessionID}
	}
	code := original.Code()
	instead := strings.TrimSpace(original.Copy["instead"])
	reject, blocked, err := m.Block(ctx, oar.AnchorToolRejected, sess, tool, nil, func(gc *oar.GuardContext) error {
		loopguard.ObserveDoomLoopCodeRepeat(gc, total, tool, code, instead)
		return nil
	})
	if err != nil {
		return guidance.NewRefusal("", err.Error())
	}
	if !blocked {
		return nil
	}
	return reject
}

// CodeRejectResponses counts rejected responses up to the escalation threshold.
func (m *Service) CodeRejectResponses(sessionID, tool, code string) int {
	if m == nil || m.doomLoop == nil {
		return 0
	}
	return m.doomLoop.CodeRejectResponses(sessionID, tool, code)
}

// AfterTool returns rendered guidance and structured result facts.
func (m *Service) AfterTool(ctx context.Context, sess *api.Session, tool string, args map[string]any, output string, doomCompletionCountAfter int, raised guidance.ToolResultFacts) (delivered string, facts guidance.ToolResultFacts) {
	defer raised.IndexWatch.Release()
	defer func() {
		if m != nil && sess != nil && raised.Succeeded() && facts.Succeeded() {
			var candidateFacts guidance.ToolResultFacts
			delivered, candidateFacts = m.evaluateCredentialCandidates(ctx, sess, tool, args, delivered)
			facts = facts.Merge(candidateFacts)
		}
	}()
	if m == nil || sess == nil {
		return output, facts
	}
	if m.Pipeline == nil || !m.Pipeline.AnchorEnforced(oar.AnchorToolPost) {
		return output, facts
	}
	gc := oar.NewGuardContext()
	m.FillSessionFacts(ctx, gc, sess, tool, args)
	if tool == "recall" {
		if view := authorizedPostInvokeRecallView(ctx, args); view != "" {
			if gc.ObservationData == nil {
				gc.ObservationData = map[string]any{}
			}
			gc.ObservationData["tool_recall_view"] = view
		}
	}
	gc.SetContentSegments([]oar.ContentSegment{{Content: output, Role: "tool", Origin: "tool", Authority: "none", TrustTier: "untrusted", Source: tool}})
	if strings.HasPrefix(tool, "mcp_") && m.MCP != nil {
		oar.ObserveMCPStructuralPost(gc, tool, m.MCP, raised.Succeeded(), raised.ProviderErrorCode, output)
	}
	ObserveConfine(gc, raised.Confine)
	if paths, complete := m.optionalReads.observe(sess.ID, raised); len(paths) > 0 {
		gc.Refusals.OptionalReadPaths = paths
		data := map[string]any{"paths": paths}
		if !complete {
			data["optional_read_paths_complete"] = false
		}
		gc.PutRejectData(optionalReadNoticeCode, data)
		defer func() {
			if !facts.HasCode(optionalReadNoticeCode) {
				m.optionalReads.release(sess.ID, paths)
			}
		}()
	}
	m.observeSocketResources(ctx, gc, sess.ProjectID)
	RegisterWorktreeFacts(ctx, gc, raised.IndexWatch)
	ObserveEditorConfigMismatch(gc, raised)
	ObserveGitNoRepositoryOnWriteLeg(gc, raised)
	ObserveGrepStoppedFiles(gc, raised)
	if len(raised.PythonUnresolvedPlaces) > 0 {
		places, display, total := projectPythonReferencePlaces(raised.PythonUnresolvedPlaces)
		gc.PutRejectData(toolrejection.SecretReferenceNotResolvedCode, map[string]any{"secret_unresolved_places": places, "secret_unresolved_places_total": total, "secret_unresolved_places_omitted": total - len(places)})
		gc.ObservationData["secret_unresolved_places_display"] = display
	}
	ObserveHTTPRequestWebPage(gc, raised)
	ObserveHTTPRequestLoopbackOtherSession(gc, raised)
	ObserveSourceParsingFeedback(gc, raised)
	if pendingNav, hasNav := m.observeSourceNavigation(ctx, gc, sess, tool, raised); hasNav {
		defer func() {
			m.settleSourceNavigation(pendingNav, facts, delivered)
		}()
	}
	m.ObserveDeferredUnactivated(ctx, gc, sess.ID)
	loopguard.ObserveDoomLoopWarn(gc, doomCompletionCountAfter, loopguard.DoomLoopMaxAttempts, tool, args)
	if run, pattern := m.fruitlessSearchRun(sess, tool, args); run > 0 {
		loopguard.ObserveFruitlessSearch(gc, run, tool, pattern)
	}
	if raised.Succeeded() {
		m.ObserveMintedCredential(ctx, sess, tool, args, output)
	}
	res, err := m.Pipeline.EvaluateBlock(ctx, oar.AnchorToolPost, gc)
	if err != nil {
		facts.ContentReplaced = true
		return "", facts.WithOutcome(api.ToolResultOutcomeError)
	}
	deliverCtx := ctx
	if res != nil && res.Decision != nil && raised.HasCode(res.Decision.Code) {
		meta := guidance.AdvisoryDeliveryMetaFromContext(ctx)
		meta.HasRaisedFeedback = true
		meta.RaisedSubject = raised.FeedbackFor(res.Decision.Code).Subject
		deliverCtx = guidance.WithAdvisoryDeliveryMeta(ctx, meta)
	}
	delivered, facts = m.feedback.DeliverPostToolResult(deliverCtx, oar.AnchorToolPost, output, res)
	return delivered, facts
}

// fruitlessSearchRun reads question-specific counts without recording an attempt.
func (m *Service) fruitlessSearchRun(sess *api.Session, tool string, args map[string]any) (int, string) {
	if m == nil || sess == nil || m.doomLoop == nil {
		return 0, ""
	}
	pattern, _ := args["pattern"].(string)
	return m.doomLoop.FruitlessSearchRun(sess.ID, tool, args), pattern
}

// ContentBlock returns the rendered refusal when a content anchor blocks.
func (m *Service) ContentBlock(ctx context.Context, sess *api.Session, anchor string, observation oar.ContentObservation, tool string, args map[string]any) (*guidance.Refusal, bool, error) {
	if m == nil || m.Pipeline == nil || !m.Pipeline.AnchorEnforced(anchor) {
		return nil, false, nil
	}
	gc := oar.NewGuardContext()
	m.FillSessionFacts(ctx, gc, sess, tool, args)
	gc.SetContentObservation(observation)
	res, err := m.Pipeline.EvaluateBlock(ctx, anchor, gc)
	if err != nil {
		return nil, false, err
	}
	if res == nil || !res.Enforced || res.Decision == nil || res.Decision.Effect != oarcore.EffectBlock {
		return nil, false, nil
	}
	return m.feedback.RenderResult(ctx, anchor, res)
}

func authorizedPostInvokeRecallView(ctx context.Context, args map[string]any) string {
	req, err := recall.ParseAndValidateRecordArgs(args)
	if err != nil || req == nil || strings.TrimSpace(req.View) == "" {
		return ""
	}
	view := strings.TrimSpace(req.View)
	reach := toolreach.FromContext(ctx)
	if !reach.Known() || reach.Status("recall") != toolreach.Callable || !reach.RecallViewAllowed(view) {
		return ""
	}
	return view
}
