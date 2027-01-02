package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/toolrejection"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	workflowvalidation "github.com/lycaon/lycaon/internal/workflow/validation"
	"github.com/lycaon/lycaon/pkg/api"
)

func (r Assignments) subject(ctx context.Context, run *api.WorkflowRun, manifest workflowdef.Manifest, def workflowdef.ReviewLoopDef) (*reviewcoverage.Assignment, error) {
	m := r
	facts, err := m.Coverage.CoverageFacts(ctx, run, manifest)
	if err != nil {
		return nil, err
	}
	return r.subjectFromFacts(ctx, run, manifest, def, facts)
}

// subjectFromFacts seals the subject an independent reviewer assesses: the
// candidate review over the facts minus gaps other gates own. Reviewer
// assessments must carry its revision.
func (r Assignments) subjectFromFacts(ctx context.Context, run *api.WorkflowRun, manifest workflowdef.Manifest, def workflowdef.ReviewLoopDef, facts reviewcoverage.Facts) (*reviewcoverage.Assignment, error) {
	m := r
	if def.ReconcilesPhase == "" {
		assignment := reviewcoverage.Assign(facts, api.CoverageReview{}, run.CurrentPhase)
		return &assignment, nil
	}
	source, ok := manifest.PhaseByID(def.ReconcilesPhase)
	if !ok || source.ReviewLoop == nil {
		return nil, fmt.Errorf("coverage review source phase %q unavailable", def.ReconcilesPhase)
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	candidate, err := workflowvalidation.ParseVerdictCoverage(*source.ReviewLoop, runstate.ReviewVerdictFromVars(vars, source.ReviewLoop.EvidenceKey))
	if err != nil {
		return nil, err
	}
	if candidate == nil {
		return nil, fmt.Errorf("coverage candidate unavailable for phase %q", source.ID)
	}
	assignment := reviewcoverage.Assign(facts, *candidate, run.CurrentPhase)
	claims, err := questionClaims(*source.ReviewLoop, runstate.ReviewVerdictFromVars(vars, source.ReviewLoop.EvidenceKey))
	if err != nil {
		return nil, err
	}
	assignment.Claims = map[string]string{}
	for _, claim := range claims {
		assignment.Claims[claim.ID] = reviewcoverage.Identity(claim)
	}
	assignment.Facts.Revision = reviewcoverage.Identity(assignment)
	return &assignment, nil
}

// ValidateCoverageCompletion validates historical assignment inputs, not current applicability.
func (m *Assignments) ValidateCoverageCompletion(ctx context.Context, task *api.WorkerTask, review *api.CoverageReview) error {
	binding, err := m.TaskCoverageAssignment(ctx, task)
	if err != nil {
		return err
	}
	if binding == nil {
		if task.WorkflowRunID == "" {
			return nil
		}
		run, err := m.Runs.Get(ctx, task.WorkflowRunID)
		if err != nil {
			return err
		}
		if run == nil {
			return fmt.Errorf("review run unavailable")
		}
		manifest, err := m.Resolver.ForRun(ctx, run)
		if err != nil {
			return err
		}
		phase, ok := manifest.PhaseByID(task.WorkflowPhase)
		if ok && phase.ReviewLoop != nil && slices.Contains(phase.ReviewLoop.CoverageReviewers, task.AgentType) {
			workID := reviewWorkID(task.AgentType)
			return &toolrejection.ToolReject{Code: policycode.CompleteLegReviewAssignmentMissing, Data: map[string]any{"action": "resolve_dependency", "work_id": workID, "workflow_work_id": workID}}
		}
		return nil
	}
	if !binding.CoverageRequired {
		return nil
	}
	detail := "coverage assessment missing"
	if review != nil {
		err = reviewcoverage.Validate(binding.Subject.Facts, *review)
		if err == nil {
			return nil
		}
		detail = err.Error()
		var invalid *reviewcoverage.ValidationError
		if errors.As(err, &invalid) && !invalid.NeedsFacts() {
			return coverageCompletionReject(detail, "")
		}
	} else if task.ChildSessionID != "" && m.WorkerTasks != nil {
		if satisfied, sErr := m.priorRoundCoverageSatisfied(ctx, task, binding); sErr == nil && satisfied {
			return nil
		}
	}
	raw, err := json.Marshal(reviewcoverage.FirstPage(*binding))
	if err != nil {
		return err
	}
	return coverageCompletionReject(detail, string(raw))
}

// coverageCompletionReject carries the assigned facts only when the repair needs them.
func coverageCompletionReject(detail, assignment string) error {
	return &toolrejection.ToolReject{Code: policycode.CompleteLegCoverageInvalid, Data: map[string]any{"detail": detail, "assignment": assignment}}
}

func (m *Assignments) priorRoundCoverageSatisfied(ctx context.Context, task *api.WorkerTask, binding *reviewcoverage.Binding) (bool, error) {
	tasks, err := m.WorkerTasks(ctx, task.WorkflowRunID)
	if err != nil {
		return false, err
	}
	for _, prior := range tasks {
		if prior.ID == task.ID || prior.ChildSessionID != task.ChildSessionID || prior.WorkflowPhase != task.WorkflowPhase {
			continue
		}
		if !api.WorkerReviewSucceeded(prior) || prior.Result == nil || prior.Result.CompletionReport == nil || prior.Result.CompletionReport.CoverageReview == nil {
			continue
		}
		priorBinding, bErr := m.Records.ReviewBinding(ctx, prior.ID)
		if bErr != nil {
			return false, bErr
		}
		if priorBinding == nil || priorBinding.Subject.Facts.Revision != binding.Subject.Facts.Revision {
			continue
		}
		if reviewcoverage.Validate(priorBinding.Subject.Facts, *prior.Result.CompletionReport.CoverageReview) == nil {
			return true, nil
		}
	}
	return false, nil
}
