package coordinationrecords

import (
	"cmp"
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

// readFanoutLegs returns the legs that the session's latest run has planned.
func (d Deps) readFanoutLegs(ctx context.Context, _ recordrelations.Request) ([]recordrelations.FanoutLegsRow, []recordrelations.Incomplete, error) {
	run, err := d.WorkflowRuns.Latest(ctx, d.effectiveRootSession())
	if err != nil || run == nil {
		return nil, nil, err
	}
	plans, err := d.WorkflowRuns.Plans(ctx, run.ID)
	if err != nil {
		return nil, nil, err
	}
	var out []recordrelations.FanoutLegsRow
	for _, plan := range plans {
		for _, leg := range plan.Legs {
			out = append(out, recordrelations.FanoutLegsRow{
				Id: cmp.Or(leg.RowID, plan.Phase+"/"+leg.ID), RunId: run.ID, PhaseId: plan.Phase, WorkflowWorkId: leg.ID,
				AgentType: leg.AgentType, Subject: leg.Subject, Prompt: leg.Prompt, DoneWhen: jsonPtr(leg.DoneWhen), Scope: jsonPtr(leg.Scope),
				Rationale: strPtr(plan.Rationale), ThreatModel: strPtr(plan.ThreatModel), RowUntrusted: true,
			})
		}
	}
	return out, nil, nil
}

// readVerdicts returns the verdicts of the session's latest run, and the one that
// was refused and waits for its repair.
func (d Deps) readVerdicts(ctx context.Context, _ recordrelations.Request) ([]recordrelations.VerdictsRow, []recordrelations.Incomplete, error) {
	run, err := d.WorkflowRuns.Latest(ctx, d.effectiveRootSession())
	if err != nil || run == nil {
		return nil, nil, err
	}
	receipts, err := d.WorkflowRuns.Verdicts(ctx, run.ID)
	if err != nil {
		return nil, nil, err
	}
	out := make([]recordrelations.VerdictsRow, len(receipts))
	for i, r := range receipts {
		out[i] = recordrelations.VerdictsRow{
			Id: r.ToolCallID, RunId: r.RunID, PhaseId: r.Phase, Verdict: cmp.Or(deref(jsonPtr(r.Submission.Verdict)), "{}"),
			CitedEvidence: jsonPtr(r.Submission.Cited), CitedUrls: jsonPtr(r.Submission.CitedURLs),
			Outcome: strPtr(verdictOutcome(r)), Attempt: int64Ptr(int64(r.Outcome.Attempt)), RowUntrusted: true,
		}
	}
	refused, err := d.WorkflowRuns.Refused(ctx, run)
	if err != nil {
		return nil, nil, err
	}
	if id := refused.OpenVerdict(); id != "" {
		// A missing list reads as an empty one, so that a repair can add to it.
		cited, urls := cmp.Or(deref(jsonPtr(refused.Candidate["cited_evidence"])), "[]"), cmp.Or(deref(jsonPtr(refused.Candidate["cited_urls"])), "[]")
		out = append(out, recordrelations.VerdictsRow{
			Id: id, RunId: run.ID, PhaseId: refused.Phase, Verdict: cmp.Or(deref(jsonPtr(refused.Candidate["verdict"])), "{}"),
			CitedEvidence: &cited, CitedUrls: &urls,
			Outcome: strPtr("open"), RowUntrusted: true,
		})
	}
	return out, nil, nil
}

// verdictOutcome is accepted once the review ended with the verdict, and continues
// while it goes on.
func verdictOutcome(r runstate.VerdictReceipt) string {
	switch {
	case r.Status != string(runstate.VerdictOperationCommitted):
		return strings.ToLower(r.Status)
	case !r.Outcome.Valid:
		return "not_accepted"
	case r.Outcome.Terminal:
		return "accepted"
	default:
		return "continues"
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
