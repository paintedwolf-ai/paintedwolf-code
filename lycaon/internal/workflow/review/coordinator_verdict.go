package review

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/argdiag"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	workflowvalidation "github.com/lycaon/lycaon/internal/workflow/validation"
	"github.com/lycaon/lycaon/internal/workflow/verdictcall"
	"github.com/lycaon/lycaon/pkg/api"
)

// CoordinatorVerdict is the verdict that a coordinator gives for the review of
// its run's current phase.
type CoordinatorVerdict struct {
	SessionID string
	// RunID and Phase are the review the coordinator judged. The verdict is refused
	// once the run is anywhere else.
	RunID string
	Phase string
	// OperationID identifies the verdict in the run's records.
	OperationID string
	// AttemptID identifies this writing of it. A repaired verdict keeps its
	// operation and has an attempt for each repair.
	AttemptID string
	// Repairs is the open verdict that this one corrects, if any.
	Repairs string
	// ResponseID is the call the verdict came with. Refused verdicts of one call
	// are one attempt to repair.
	ResponseID string
	// Submission has the members verdict, cited_evidence and cited_urls.
	Submission map[string]any
}

// RefusedVerdict is a verdict that was not accepted and can be repaired.
type RefusedVerdict struct {
	RunID      string
	Phase      string
	ResponseID string
	AttemptID  string
	Submission map[string]any
	Feedback   api.ToolFeedback
}

// VerdictResult is what an accepted verdict did.
type VerdictResult struct {
	Verdict          string               `json:"verdict"`
	Terminal         bool                 `json:"terminal"`
	Attempt          int                  `json:"attempt,omitempty"`
	IterationCap     int                  `json:"iteration_cap,omitempty"`
	EvidenceKey      string               `json:"evidence_key,omitempty"`
	Phase            string               `json:"phase"`
	Questions        []reviewQuestionWork `json:"questions,omitempty"`
	FollowupAttempts int                  `json:"followup_attempts,omitempty"`
	// Grounding is the citation audit of a terminal verdict.
	Grounding *api.CitationGrounding `json:"grounding,omitempty"`
}

// DecideCoordinatorVerdict judges q without committing it. The caller commits or
// drops the decision, and releases it either way. A refusal is a
// toolrejection.ToolReject.
func (m *Verdicts) DecideCoordinatorVerdict(ctx context.Context, q CoordinatorVerdict) (*VerdictDecision, error) {
	unlock := m.Vars.LockOnce(q.RunID)
	decided, err := m.decideCoordinatorVerdict(ctx, q)
	if err == nil {
		decided.release = unlock
		return decided, nil
	}
	unlock()
	rejection := toolrejection.AsToolReject(err)
	if rejection == nil {
		return nil, err
	}
	if rejection.Code == policycode.SubmitVerdictIterationCap {
		m.notifyReviewLoopHeld(ctx, q.SessionID, true)
	}
	if m.OnVerdictRefused != nil && runstate.RepairableVerdictCodes([]string{rejection.Code.String()}) {
		refused := RefusedVerdict{
			RunID: q.RunID, Phase: q.Phase, ResponseID: q.ResponseID, AttemptID: q.AttemptID, Submission: q.Submission,
			Feedback: api.ToolFeedback{Code: rejection.Code.String(), Details: rejection.Data},
		}
		open, err := m.OnVerdictRefused(ctx, refused)
		if err != nil {
			return nil, err
		}
		if open != "" {
			rejection.Data["open_verdict"] = open
		}
	}
	return nil, rejection
}

func (m *Verdicts) decideCoordinatorVerdict(ctx context.Context, q CoordinatorVerdict) (*VerdictDecision, error) {
	run, err := m.Runs.Get(ctx, q.RunID)
	if err != nil {
		return nil, err
	}
	refuse := func(code policycode.Code, details map[string]any) error { return refuseVerdict(run, code, details) }
	if run.SessionID != q.SessionID || run.Status != api.WorkflowRunStatusRunning {
		return nil, refuse(policycode.SubmitVerdictUnavailable, map[string]any{"reason": "no_active_workflow_run"})
	}
	if run.CurrentPhase != q.Phase {
		return nil, refuse(policycode.SubmitVerdictReviewContextChanged, map[string]any{"action": "refresh_context"})
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return nil, err
	}
	def, err := manifest.CurrentPhase(run)
	if err != nil {
		return nil, err
	}
	if def.ReviewLoop == nil {
		return nil, refuse(policycode.SubmitVerdictUnavailable, map[string]any{"reason": "phase_has_no_review_loop"})
	}
	if q.Repairs != "" {
		open, err := m.stillOpen(ctx, run, q.Repairs)
		if err != nil {
			return nil, err
		}
		if !open {
			return nil, refuse(policycode.SubmitVerdictUnavailable, map[string]any{"reason": "verdict_not_open"})
		}
	}
	rl := *def.ReviewLoop
	schema := verdictSchema(rl, manifest.ReportBrief())
	outline := verdictOutline(rl, schema)
	invalid := func(err error) error {
		return refuse(policycode.SubmitVerdictInvalid, verdictInvalidDetails(outline, writingDefect(schema, q.Submission, err)))
	}
	verdict, cited, citedURLs, err := ParseSubmission(rl, q.Submission)
	if err != nil {
		return nil, invalid(err)
	}
	rules, err := m.VerdictRulesFor(ctx, run)
	if err != nil {
		return nil, err
	}
	if err := workflowvalidation.ValidateReviewLoopVerdict(rl, verdict, rules); err != nil {
		return nil, invalid(err)
	}
	groups, err := CheckScanGroups(ctx, m.Coverage.Inventory, run.ID, VerdictScanGroups(rl, verdict))
	if err != nil {
		return nil, err
	}
	setAsides, _ := workflowvalidation.ParseVerdictSetAsides(rl, verdict)
	empty, err := EmptySetAsides(ctx, m.Coverage.Inventory, run.ID, setAsides)
	if err != nil {
		return nil, err
	}
	if !groups.OK() || len(empty) > 0 {
		details := scanGroupRejectDetails(groups)
		details["empty_set_asides"] = empty
		return nil, refuse(policycode.SubmitVerdictScanGroupUnknown, details)
	}
	target := verdictTarget{Run: run, Loop: rl, Key: strings.TrimSpace(rl.EvidenceKey)}
	if target.Key == "" {
		return nil, refuse(policycode.SubmitVerdictUnavailable, map[string]any{"reason": "phase_has_no_review_loop"})
	}
	decided, err := m.decideVerdict(ctx, target, q.OperationID, runstate.VerdictSubmission{
		SessionID: run.SessionID, Verdict: verdict, Cited: cited, CitedURLs: citedURLs,
	})
	if err != nil {
		if rejection := toolrejection.AsToolReject(err); rejection != nil {
			return nil, refuse(rejection.Code, rejection.Data)
		}
		return nil, err
	}
	decided.decision = strings.TrimSpace(verdict[workflowdef.VerdictDecisionKey])
	outcome := decided.Outcome
	if repairs := verdictRepairs(outline, outcome); len(repairs) > 0 {
		details := maps.Clone(repairs[0].Details)
		details["repairs"] = repairs
		return nil, refuse(repairs[0].Code, details)
	}
	if outcome.IterationCapExceeded {
		return nil, refuse(policycode.SubmitVerdictIterationCap, map[string]any{
			"attempt":        outcome.Attempt,
			"iteration_cap":  reviewLoopIterationCap(rl),
			"terminal_value": rl.Decisions()[0],
			"expected_call":  outline,
		})
	}
	return decided, nil
}

// stillOpen reports whether the run still has this refused verdict to repair.
func (m *Verdicts) stillOpen(ctx context.Context, run *api.WorkflowRun, id string) (bool, error) {
	vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return false, err
	}
	repair, err := runstate.CurrentReviewRepair(vars, run.CurrentPhase)
	return repair.OpenVerdict() == id, err
}

// Result states what the verdict did.
func (d *VerdictDecision) Result() (VerdictResult, error) {
	out := VerdictResult{
		Verdict: d.decision, Terminal: d.Outcome.Terminal, Attempt: d.Outcome.Attempt, IterationCap: reviewLoopIterationCap(d.Loop),
		EvidenceKey: d.Outcome.EvidenceKey, Phase: d.Run.CurrentPhase, Grounding: d.Outcome.Grounding,
	}
	if d.Loop.FollowupAttempts == 0 {
		return out, nil
	}
	out.FollowupAttempts = d.Loop.FollowupAttempts
	var err error
	out.Questions, err = reviewQuestions(d.vars, d.Run.CurrentPhase)
	return out, err
}

// refuseVerdict makes a decision about a verdict a refusal that the verdict
// policies can read.
func refuseVerdict(run *api.WorkflowRun, code policycode.Code, details map[string]any) error {
	review, err := projectReviewDetails(details)
	if err != nil {
		return err
	}
	data := map[string]any{}
	maps.Copy(data, details)
	data["phase"], data["workflow_phase"] = run.CurrentPhase, run.CurrentPhase
	return &toolrejection.ToolReject{Code: code, Data: data, ReviewDetails: review}
}

// verdictSchema is the schema of the column `verdict` in a phase, or nil when it
// cannot be composed.
func verdictSchema(rl workflowdef.ReviewLoopDef, brief *workflowdef.Brief) map[string]any {
	catalog, err := verdictcall.Shipped()
	if err != nil {
		return nil
	}
	schema, err := catalog.Compose(rl, brief)
	if err != nil {
		return nil
	}
	return schema
}

// verdictOutline is the short form of what the column `verdict` takes.
func verdictOutline(rl workflowdef.ReviewLoopDef, schema map[string]any) string {
	if schema == nil {
		return "{verdict: " + strings.Join(rl.Decisions(), "|") + "}"
	}
	return verdictcall.Outline(schema)
}

// writingDefect is the mistake in how a refused verdict was written that
// explains err: text that is no JSON, or members under the wrong object. Without
// one it is err.
func writingDefect(schema, submission map[string]any, err error) error {
	if toolrejection.AsToolReject(err) != nil {
		return err
	}
	columns := map[string]any{"type": "object", "properties": map[string]any{workflowdef.VerdictDecisionKey: schema}}
	found := argdiag.Diagnose(columns, submission, func(_, _ map[string]any) error { return err })
	if found.JSONText == nil && len(found.Misplaced) == 0 {
		return err
	}
	reason := found.Reason(err, submission)
	if found.JSONText != nil {
		for _, m := range found.JSONText.Misplaced {
			reason += fmt.Sprintf("; close %s before %s, since %s belong under %s",
				m.FoundUnder, m.CloseBefore, strings.Join(m.Fields, ", "), m.BelongsUnder)
		}
	}
	return errors.New(reason)
}
