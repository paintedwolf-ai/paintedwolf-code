package review

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/toolrejection"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/toolguard"
	workflowvalidation "github.com/lycaon/lycaon/internal/workflow/validation"
	"github.com/lycaon/lycaon/pkg/api"
)

func checkQuestionClosure(def workflowdef.ReviewLoopDef, claims []workflowvalidation.VerdictClaim, questions []reviewQuestionWork, tasks []api.WorkerTask, phase string, review *api.CoverageReview) error {
	if review == nil {
		return rejectReviewQuestion("coverage_required", "")
	}
	for _, q := range questions {
		index := slices.IndexFunc(claims, func(c workflowvalidation.VerdictClaim) bool { return c.ID == q.ClaimID })
		if index < 0 {
			return rejectReviewQuestion("claim_outcome_required", q.ID)
		}
		completed, active := questionAttempts(tasks, phase, q.ID)
		_, reviewing := questionAttempts(tasks, phase, questionReviewWorkID(q.ID))
		if active || reviewing {
			rejected := toolrejection.AsToolReject(rejectReviewQuestion("work_active", q.ID))
			var jobs []string
			for _, task := range tasks {
				if task.WorkflowPhase == phase && (task.WorkflowWorkID == q.ID || task.WorkflowWorkID == questionReviewWorkID(q.ID)) && !task.Status.IsTerminal() {
					jobs = append(jobs, task.ID)
				}
			}
			rejected.Data["job_ids"] = jobs
			return rejected
		}
		open := def.ClassOf(claims[index].Status) == workflowdef.ClaimOpen
		var disposition string
		if open {
			a := slices.IndexFunc(review.Assessments, func(a api.CoverageAssessment) bool { return a.ID == q.ID })
			if a < 0 {
				return rejectReviewQuestion("assessment_required", q.ID)
			}
			disposition = review.Assessments[a].Disposition
			if disposition == reviewcoverage.Covered {
				return rejectReviewQuestion("open_question_covered", q.ID)
			}
			if disposition == reviewcoverage.EssentialOpen && questionBlocked(tasks, phase, q.ID) {
				continue
			}
		}
		if completed > 0 && !questionReviewed(tasks, phase, q.ID, def.RequiredAgents) {
			return rejectReviewQuestion("current_review_required", q.ID)
		}
		if !open {
			continue
		}
		if disposition == reviewcoverage.Immaterial {
			continue
		}
		if completed < def.FollowupAttempts {
			return rejectReviewQuestion("investigation_required", q.ID)
		}
	}
	return nil
}

func questionLineageTasks(tasks []api.WorkerTask, phase, id string) []api.WorkerTask {
	var order []string
	latest := map[string]api.WorkerTask{}
	for idx, task := range tasks {
		if task.WorkflowPhase != phase || task.WorkflowWorkID != id {
			continue
		}
		key := fmt.Sprintf("idx:%d", idx)
		if child := strings.TrimSpace(task.ChildSessionID); child != "" {
			key = "session:" + child
		}
		prior, exists := latest[key]
		if !exists {
			order = append(order, key)
			latest[key] = task
			continue
		}
		if !task.CreatedAt.Before(prior.CreatedAt) {
			latest[key] = task
		}
	}
	out := make([]api.WorkerTask, 0, len(order))
	for _, key := range order {
		out = append(out, latest[key])
	}
	return out
}

func questionAttempts(tasks []api.WorkerTask, phase, id string) (int, bool) {
	completed, active := 0, false
	for _, task := range questionLineageTasks(tasks, phase, id) {
		switch task.Status {
		case api.WorkerStatusComplete:
			completed++
		case api.WorkerStatusFailed, api.WorkerStatusCanceled:
		case api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusWaiting, api.WorkerStatusHeld:
			active = true
		default:
			active = true
		}
	}
	return completed, active
}

func (m *Questions) AssertTask(ctx context.Context, run *api.WorkflowRun, def workflowdef.ReviewLoopDef, vars map[string]any, task *api.WorkerTask) error {
	if task.EffectiveScope().Mode != api.TaskScopeModeRead {
		return toolguard.RejectFanoutTask("review_question_requires_read_scope", task)
	}
	questions, err := reviewQuestions(vars, run.CurrentPhase)
	if err != nil {
		return err
	}
	questionID, review, ok := questionWorkFor(questions, task.WorkflowWorkID)
	if !ok {
		return toolguard.RejectFanoutTask("unknown_review_question", task)
	}
	if m.WorkerTasks == nil {
		return fmt.Errorf("review worker ledger unavailable")
	}
	tasks, err := m.WorkerTasks(ctx, run.ID)
	if err != nil {
		return err
	}
	isContinuation := false
	for _, prior := range tasks {
		if prior.SourceToolCallID != "" && prior.SourceToolCallID == task.SourceToolCallID && prior.ParentSessionID == task.ParentSessionID {
			return nil
		}
		if task.ChildSessionID != "" && prior.ChildSessionID == task.ChildSessionID {
			if prior.WorkflowWorkID != task.WorkflowWorkID {
				return toolguard.RejectFanoutTask("recovery_child_belongs_to_another_question", task)
			}
			if prior.WorkflowPhase == run.CurrentPhase {
				isContinuation = true
			}
		}
	}
	if review {
		if task.ChildSessionID != "" || task.EffectiveScope().BaseOverlayID != "" {
			return &toolrejection.ToolReject{Code: policycode.TaskReviewFreshWorkspaceRequired, Data: map[string]any{"workflow_work_id": task.WorkflowWorkID}}
		}
		if !slices.Contains(def.RequiredAgents, task.AgentType) {
			return toolguard.RejectFanoutTask("review_question_requires_declared_reviewer", task)
		}
		completed, active := questionAttempts(tasks, run.CurrentPhase, questionID)
		if active {
			return toolguard.RejectFanoutTask("review_question_investigation_active", task)
		}
		if completed == 0 || !slices.ContainsFunc(tasks, func(prior api.WorkerTask) bool {
			return prior.WorkflowPhase == run.CurrentPhase && prior.WorkflowWorkID == questionID && api.WorkerReviewSucceeded(prior)
		}) {
			return toolguard.RejectFanoutTask("review_question_investigation_required", task)
		}
		reviewed := questionReviewed(tasks, run.CurrentPhase, questionID, []string{task.AgentType})
		if reviewed && slices.Contains(def.CoverageReviewers, task.AgentType) {
			reviewed, err = m.Assignments.questionCurrent(ctx, run, def, tasks, questionID, task.AgentType)
			if err != nil {
				return err
			}
		}
		if reviewed {
			return toolguard.RejectFanoutTask("review_question_already_reviewed", task)
		}
	}
	if review {
		tasks = slices.DeleteFunc(slices.Clone(tasks), func(prior api.WorkerTask) bool { return prior.AgentType != task.AgentType })
	}
	completed, active := questionAttempts(tasks, run.CurrentPhase, task.WorkflowWorkID)
	if active {
		return toolguard.RejectFanoutTask("review_question_already_active", task)
	}
	if !review && !isContinuation && completed >= def.FollowupAttempts {
		return toolguard.RejectFanoutTask("review_question_attempts_exhausted", task)
	}
	return nil
}

// questionWorkFor resolves a work ID against the registered questions: a
// question's own ID is its investigation, and its review work ID is its review.
func questionWorkFor(questions []reviewQuestionWork, workID string) (questionID string, review, ok bool) {
	if i := slices.IndexFunc(questions, func(q reviewQuestionWork) bool { return q.ID == workID }); i >= 0 {
		return questions[i].ID, false, true
	}
	if i := slices.IndexFunc(questions, func(q reviewQuestionWork) bool { return questionReviewWorkID(q.ID) == workID }); i >= 0 {
		return questions[i].ID, true, true
	}
	return "", false, false
}

func questionReviewed(tasks []api.WorkerTask, phase, id string, agents []string) bool {
	var investigations []string
	for _, task := range questionLineageTasks(tasks, phase, id) {
		if api.WorkerReviewSucceeded(task) {
			investigations = append(investigations, task.ID)
		}
	}

	for _, agent := range agents {
		found := false
		for _, task := range tasks {
			if task.WorkflowPhase == phase && task.WorkflowWorkID == questionReviewWorkID(id) && task.AgentType == agent && api.WorkerReviewSucceeded(task) && len(investigations) > 0 && !slices.ContainsFunc(investigations, func(job string) bool { return !slices.Contains(task.AfterWorkers, job) }) {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func questionBlocked(tasks []api.WorkerTask, phase, id string) bool {
	latest := map[string]api.WorkerTask{}
	for _, task := range tasks {
		if task.WorkflowPhase != phase || (task.WorkflowWorkID != id && task.WorkflowWorkID != questionReviewWorkID(id)) {
			continue
		}
		key := task.WorkflowWorkID
		if key == questionReviewWorkID(id) {
			key += "/" + task.AgentType
		}
		prior, exists := latest[key]
		if !exists || !task.CreatedAt.Before(prior.CreatedAt) {
			latest[key] = task
		}
	}
	for _, task := range latest {
		if task.Status == api.WorkerStatusFailed || task.Status == api.WorkerStatusCanceled || (task.Status == api.WorkerStatusComplete && !api.WorkerReviewSucceeded(task)) {
			return true
		}
	}
	return false
}

func questionCoverageFact(q reviewQuestionWork, tasks []api.WorkerTask, phase workflowdef.PhaseDef) reviewcoverage.Fact {
	completed, active := questionAttempts(tasks, phase.ID, q.ID)
	fact := reviewcoverage.Fact{ID: q.ID, Kind: reviewcoverage.FactReviewQuestion, Subject: q.ClaimID, Question: q.MissingFact, Obligations: q.Obligations, InvestigationAttempts: completed, FollowupLimit: phase.ReviewLoop.FollowupAttempts, InvestigationActive: active, ReviewRequired: completed > 0 && !questionReviewed(tasks, phase.ID, q.ID, phase.ReviewLoop.RequiredAgents)}
	for _, task := range tasks {
		if task.WorkflowPhase == phase.ID && (task.WorkflowWorkID == q.ID || task.WorkflowWorkID == questionReviewWorkID(q.ID)) {
			fact.Tasks = append(fact.Tasks, task.ID)
		}
	}
	slices.Sort(fact.Tasks)
	return fact
}
