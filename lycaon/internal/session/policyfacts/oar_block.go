package policyfacts

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/ingestion"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/loopguard"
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
		body, renderErr := guidance.RenderPolicyCopy(ctx, nudge.Code.String(), string(oarcore.EffectBlock), nudge.Copy, nudge.Data)
		if renderErr != nil {
			body = nudge.Code.String()
		}
		return guidance.NewRefusal(nudge.Code, body).WithPolicyCopy(nudge.Copy).WithDetails(nudge.Data, nil).WithCause(err)
	}
	return guidance.NewRefusal(policycode.Code{}, err.Error())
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
		return guidance.NewRefusal(policycode.Code{}, err.Error()), true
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
		loopguard.ObserveDoomLoopRepeat(gc, count, tool, repeatedCode)
		return nil
	})
	if err != nil {
		return guidance.NewRefusal(policycode.Code{}, err.Error()), nil
	}
	if blocked {
		return reject, nil
	}
	return nil, nil
}

// EscalateRepeatedCode preserves the original rejection when no escalation matches.
func (m *Service) EscalateRepeatedCode(ctx context.Context, sessionID, tool string, original *guidance.Refusal, total int) *guidance.Refusal {
	if m == nil || total <= 0 || original == nil || original.Code().IsZero() {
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
		sameSuccess := m.doomLoop != nil && m.doomLoop.CodeRejectSameResponseSuccess(sessionID, tool, code.String())
		loopguard.ObserveDoomLoopCodeRepeat(gc, total, tool, code.String(), instead, sameSuccess)
		return nil
	})
	if err != nil {
		return guidance.NewRefusal(policycode.Code{}, err.Error())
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

// AfterToolMessage applies post-tool policy and returns the delivered body with any host note appended.
func (m *Service) AfterToolMessage(ctx context.Context, sess *api.Session, tool string, args map[string]any, output string, doomCompletionCountAfter int, raised guidance.ToolResultFacts) string {
	delivered, facts := m.AfterTool(ctx, sess, tool, args, output, doomCompletionCountAfter, raised)
	return delivered + facts.HostNote
}

// AfterTool returns rendered guidance and structured result facts.
func (m *Service) AfterTool(ctx context.Context, sess *api.Session, tool string, args map[string]any, output string, doomCompletionCountAfter int, raised guidance.ToolResultFacts) (delivered string, facts guidance.ToolResultFacts) {
	defer raised.IndexWatch.Release()
	defer func() {
		if m != nil && sess != nil && raised.Succeeded() && facts.Succeeded() {
			var candidateFacts guidance.ToolResultFacts
			delivered, candidateFacts = m.evaluateCredentialCandidates(ctx, sess, tool, args, output, delivered)
			facts = facts.Then(candidateFacts)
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
	gc.SetContentSegments(toolSegments(tool, output))
	if ingestion.IsMCPToolName(tool) && m.MCP != nil {
		oar.ObserveMCPStructuralPost(gc, tool, m.MCP, raised.Succeeded(), raised.ProviderErrorCode, output)
	}
	gc.Execution.CheckUnverifiable = raised.HasCode(policycode.VerifyUnverifiable)
	ObserveConfine(gc, raised.Confine)
	if ref := raised.SystemRefusal; ref != nil {
		gc.PutRejectData(policycode.SystemPathRefused.String(), ref.Facts())
	}
	if paths := m.optionalReads.observe(sess.ID, raised); len(paths) > 0 {
		gc.Refusals.OptionalReadPaths = paths
		gc.PutRejectData(policycode.OptionalProtectedReadWithheld.String(), map[string]any{"paths": paths})
		defer func() {
			if !facts.HasCode(policycode.OptionalProtectedReadWithheld) {
				m.optionalReads.release(sess.ID, paths)
			}
		}()
	}
	m.observeSocketResources(ctx, gc, sess.ProjectID)
	m.observeApprovedSockets(gc, sess)
	RegisterWorktreeFacts(ctx, gc, raised.IndexWatch)
	ObserveEditorConfigMismatch(gc, raised)
	ObserveGitNoRepositoryOnWriteLeg(gc, raised)
	ObserveGrepStoppedFiles(gc, raised)
	ObserveLeftOut(gc, raised)
	ObservePageNavigationPending(gc, raised)
	ObserveRelatedCheck(gc, raised)
	ObserveDatabaseLimitedFiles(gc, raised)
	ObserveCommandEndedWithTurn(gc, raised)
	ObserveGitStashUnfinished(gc, raised)
	ObserveUnlistedValue(gc, raised)
	ObserveRowSecrets(gc, raised.RowSecrets)
	var publication pythonPublication
	if len(raised.PythonUnresolvedPlaces) > 0 {
		publication.places, publication.display, publication.total = projectPythonReferencePlaces(raised.PythonUnresolvedPlaces)
		publication.observe(gc)
	}
	ObservePythonOutsidePaths(ctx, gc, raised.PythonOutsidePaths)
	ObserveLostVersion(gc, raised.LostVersion)
	ObserveHTTPRequestWebPage(gc, raised)
	ObserveHTTPRequestLoopbackOtherSession(gc, raised)
	ObserveGitChangeUnrecorded(gc, raised)
	ObserveSourceParsingFeedback(gc, raised)
	m.ObserveDeferredUnactivated(ctx, gc, sess.ID)
	loopguard.ObserveDoomLoopWarn(gc, doomCompletionCountAfter, loopguard.DoomLoopMaxAttempts, tool)
	if run, pattern := m.fruitlessSearchRun(sess, tool, args); run > 0 {
		loopguard.ObserveFruitlessSearch(gc, run, tool, pattern)
	}
	if raised.Succeeded() {
		m.ObserveMintedCredential(ctx, sess, tool, args, output)
	}
	delivered, facts = m.deliverToolPolicy(ctx, oar.AnchorToolPost, gc, output)
	delivered, facts = m.deliverOwnAdvisories(ctx, sess, tool, args, raised, delivered, facts)
	if !raised.ContentReplaced && !facts.ContentReplaced {
		if unlisted := UnlistedValueObservations(raised); len(unlisted) > 1 && facts.HasCode(policycode.RecordsValueUnknown) {
			delivered, facts = m.deliverAdditionalWarns(ctx, sess, tool, args, output, delivered, facts, policycode.RecordsValueUnknown, unlisted[1:], nil)
		}
		if pages := WebPageObservations(raised); len(pages) > 1 && facts.HasCode(policycode.HttpRequestWebPage) {
			delivered, facts = m.deliverAdditionalWarns(ctx, sess, tool, args, output, delivered, facts, policycode.HttpRequestWebPage, pages[1:], func(extraGC *oar.GuardContext) {
				extraGC.Invocation.HTTPRequestWebPage = true
			})
		}
	}
	if publication.total == 0 || raised.ContentReplaced || facts.ContentReplaced || !m.Pipeline.AnchorEnforced(oar.AnchorReferencePublication) {
		return delivered, facts
	}
	// A stopped tool can still publish files or stream bytes.
	ref := oar.NewGuardContext()
	m.FillSessionFacts(ctx, ref, sess, tool, args)
	ref.SetContentSegments(toolSegments(tool, output))
	publication.observe(ref)
	delivered, contribution := m.deliverToolPolicy(ctx, oar.AnchorReferencePublication, ref, delivered)
	return delivered, facts.Then(contribution)
}

// deliverOwnAdvisories evaluates a review answer and a running snapshot program apart
// from the call's other observations. One evaluation delivers one advisory, so
// a refusal in the same call could otherwise hide them.
func (m *Service) deliverOwnAdvisories(ctx context.Context, sess *api.Session, tool string, args map[string]any, raised guidance.ToolResultFacts, delivered string, facts guidance.ToolResultFacts) (string, guidance.ToolResultFacts) {
	var observations []func(*oar.GuardContext)
	if reviews := raised.Confine.Reviews; len(reviews) > 0 {
		observations = append(observations, func(gc *oar.GuardContext) { observeAccessReviews(gc, reviews) })
	}
	if raised.HasCode(policycode.SnapshotProgramRunning) {
		observations = append(observations, func(gc *oar.GuardContext) { ObserveSnapshotProgramRunning(gc, raised) })
	}
	for _, observe := range observations {
		if facts.ContentReplaced {
			break
		}
		gc := oar.NewGuardContext()
		m.FillSessionFacts(ctx, gc, sess, tool, args)
		observe(gc)
		var contribution guidance.ToolResultFacts
		delivered, contribution = m.deliverToolPolicy(ctx, oar.AnchorToolPost, gc, delivered)
		facts = facts.Then(contribution)
	}
	return delivered, facts
}

func (m *Service) deliverAdditionalWarns(
	ctx context.Context,
	sess *api.Session,
	tool string,
	args map[string]any,
	output string,
	delivered string,
	facts guidance.ToolResultFacts,
	code policycode.Code,
	observations []map[string]any,
	prepare func(*oar.GuardContext),
) (string, guidance.ToolResultFacts) {
	for _, details := range observations {
		extraGC := oar.NewGuardContext()
		m.FillSessionFacts(ctx, extraGC, sess, tool, args)
		extraGC.SetContentSegments(toolSegments(tool, output))
		if prepare != nil {
			prepare(extraGC)
		}
		extraGC.PutRejectData(code.String(), details)
		res, err := m.Pipeline.EvaluateAdditionalWarn(ctx, oar.AnchorToolPost, extraGC, code.String())
		if err != nil {
			continue
		}
		var contribution guidance.ToolResultFacts
		delivered, contribution = m.feedback.DeliverPostToolResult(ctx, oar.AnchorToolPost, delivered, res)
		facts = facts.Then(contribution)
	}
	return delivered, facts
}

func toolSegments(tool, output string) []oar.ContentSegment {
	return []oar.ContentSegment{{Content: output, Role: "tool", Origin: "tool", Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted, Source: tool}}
}

func (m *Service) deliverToolPolicy(ctx context.Context, anchor string, gc *oar.GuardContext, output string) (string, guidance.ToolResultFacts) {
	res, err := m.Pipeline.EvaluateBlock(ctx, anchor, gc)
	if err != nil {
		return "", guidance.ToolResultFacts{ContentReplaced: true, Outcome: api.ToolResultOutcomeError}
	}
	return m.feedback.DeliverPostToolResult(ctx, anchor, output, res)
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
