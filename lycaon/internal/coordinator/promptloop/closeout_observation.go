package promptloop

import (
	"context"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

type closeoutReportObservation struct {
	facts     *oar.GuardContext
	citations guard.CloseoutGroundingVerdict
}

// Order: document fields, image embeds, the run's document checks, then references:
// a refused repair, damaged syntax, every supplied reference, the citation-required
// decision, and last a repeat of the previous closeout.
func (l *turnCloseout) observeCloseoutReport(ctx context.Context, sess *api.Session, history []api.Message, surfaceID string, read guidance.CloseoutRead, deliversRunReport bool, reach toolreach.Request) (closeoutReportObservation, error) {
	observation := closeoutReportObservation{facts: oar.NewGuardContext()}
	gc := observation.facts
	gc.Session.Surface = strings.TrimSpace(surfaceID)
	draft := read.Draft
	if issue, ok := guidance.ReportFenceUnreadable(read.Unread); ok {
		putReportFieldRefusals(gc, []guidance.ReportDocumentIssue{issue})
		return observation, nil
	}
	if embeds := guidance.CloseoutMarkdownArtifactEmbedIDs(draft.Parsed); len(embeds) > 0 {
		gc.Rejection.RejectObservation = guidance.PresentationObservation(policycode.PresentMarkdownEmbed.String())
		gc.PutRejectData(policycode.PresentMarkdownEmbed.String(), guidance.OffenderHintData(embeds))
		return observation, nil
	}
	unobserved, err := l.unobservedImageSources(ctx, sess, history, draft.Parsed)
	if err != nil {
		return observation, err
	}
	if len(unobserved) > 0 {
		gc.Rejection.RejectObservation = guidance.PresentationObservation(policycode.PresentImageUnobserved.String())
		gc.PutRejectData(policycode.PresentImageUnobserved.String(), guidance.OffenderHintData(unobserved))
		return observation, nil
	}
	if deliversRunReport && l.Deps.CheckRunReportDocument != nil {
		issues, err := l.Deps.CheckRunReportDocument(ctx, sess.ID, draft.Report())
		if err != nil {
			return observation, err
		}
		if len(issues) > 0 {
			putReportFieldRefusals(gc, issues)
			return observation, nil
		}
	}
	roots := l.Context.citationRoots(ctx, sess)
	verdict, err := guard.EvaluateCoordinatorCloseoutGrounding(ctx, l.Deps.EvidenceLedger, sess, history, surfaceID, draft, roots)
	if err != nil {
		return observation, err
	}
	observation.citations = verdict
	if len(read.RepairDefects) > 0 {
		putCitationDefect(gc, "citation_repair_invalid", policycode.CitationRepairInvalid.String(), verdict.HintData, guidance.CitationRepairRefusalData(read.RepairDefects))
		return observation, nil
	}
	if len(draft.Issues) > 0 {
		putCitationDefect(gc, "citation_syntax_invalid", policycode.CitationSyntaxInvalid.String(), verdict.HintData, guidance.CitationSyntaxRefusalData(draft.Issues))
		return observation, nil
	}
	if len(verdict.UnobservedHandles) > 0 || verdict.CitationUnverifiable {
		offenders := verdict.RejectedHandles
		if len(offenders) == 0 {
			offenders = verdict.Offenders
		}
		if len(offenders) == 0 {
			offenders = verdict.UnobservedHandles
		}
		verdict.HintData = attachUncreditedCitationFacts(sess.ID, currentUserTurn(sess, history), offenders, reach, roots.VisibleRootIDs(), verdict.HintData)
	}
	guard.PublishCloseoutGrounding(gc, surfaceID, draft, verdict)
	if closeoutHasCitationIssues(gc) {
		return observation, nil
	}
	if hit, offenders := guidance.CloseoutCitationsSubsetOfPrior(history, verdict.Grounding); hit {
		gc.Rejection.RejectObservation = oar.RejectObservationCloseoutNoNewEvidence
		gc.PutRejectData(guidance.CloseoutNoNewEvidenceCode(surfaceID), guidance.OffenderHintData(offenders))
	}
	return observation, nil
}

func currentUserTurn(sess *api.Session, history []api.Message) int {
	if sess != nil && sess.CurrentTurn > 0 {
		return sess.CurrentTurn
	}
	return api.UserTurnOrdinal(history)
}

// attachUncreditedCitationFacts scopes an uncredited record read reason and
// authorized direct query onto rejection hint data when an unambiguous
// association exists.
func attachUncreditedCitationFacts(sessionID string, currentTurn int, offenders []string, reach toolreach.Request, visibleRoots map[string]bool, data map[string]any) map[string]any {
	resolved, ok := evidence.ResolveUncreditedCitation(sessionID, currentTurn, offenders, func(relation, rootID string) bool {
		return reach.RecordRelation(relation, rootID, visibleRoots)
	})
	if !ok {
		return data
	}
	if data == nil {
		data = map[string]any{}
	}
	data["citation_uncredited_reason"] = resolved.Reason
	if resolved.DirectQuery != "" {
		data["citation_uncredited_query"] = resolved.DirectQuery
	}
	return data
}

// putCitationDefect refuses on its own code, with the repair kick's choices.
func putCitationDefect(gc *oar.GuardContext, rejectObservation, code string, hints, refusal map[string]any) {
	gc.Rejection.RejectObservation = rejectObservation
	data := make(map[string]any, len(hints)+len(refusal))
	maps.Copy(data, hints)
	maps.Copy(data, refusal)
	gc.PutRejectData(code, data)
}

// observedURLs is the evidence union's URL check, read only when the body embeds a
// source the union would have to vouch for. Nil vouches for nothing.
func (l *turnCloseout) observedURLs(ctx context.Context, sess *api.Session, history []api.Message, doc citationmd.Document) (func(string) bool, error) {
	if l.Deps.EvidenceLedger == nil || len(guidance.CloseoutUnobservedImageSources(doc, nil)) == 0 {
		return nil, nil
	}
	ev, err := guidance.UnionCloseoutEvidence(ctx, l.Deps.EvidenceLedger, sess.ID, history)
	if err != nil {
		return nil, err
	}
	return ev.URLSeen, nil
}

// unobservedImageSources lists the image sources the body embeds that no artifact
// and no observed URL vouch for.
func (l *turnCloseout) unobservedImageSources(ctx context.Context, sess *api.Session, history []api.Message, doc citationmd.Document) ([]string, error) {
	observed, err := l.observedURLs(ctx, sess, history, doc)
	if err != nil {
		return nil, err
	}
	return guidance.CloseoutUnobservedImageSources(doc, observed), nil
}

// The first defect selects policy; every defect accompanies the repair.
func putReportFieldRefusals(gc *oar.GuardContext, issues []guidance.ReportDocumentIssue) {
	issue := issues[0]
	gc.Rejection.RejectObservation = guidance.ReportDocumentObservation(issue.Code.String())
	data := guidance.OffenderHintData(issue.Offenders)
	// The issue samples its subjects; the refusal counts every one of them.
	if extra := issue.Count - len(issue.Offenders); extra > 0 {
		data["offender_count"] = issue.Count
		data["offenders_omitted"] = data["offenders_omitted"].(int) + extra
	}
	data["rejection_reason"] = issue.Reason
	listed := make([]map[string]any, 0, len(issues))
	for _, each := range issues {
		listed = append(listed, map[string]any{"reason": each.Reason, "offenders": each.Offenders})
	}
	data["document_issues"] = listed
	gc.PutRejectData(issue.Code.String(), data)
}
