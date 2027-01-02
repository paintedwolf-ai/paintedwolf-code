package review

import (
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowvalidation "github.com/lycaon/lycaon/internal/workflow/validation"
	"github.com/lycaon/lycaon/pkg/api"
)

// Reasons of SUBMIT_VERDICT_REVIEW_REQUIRED.
const (
	reviewNotStarted = "review_not_started"
	reviewRunning    = "review_running"
)

func rejectReviewQuestion(reason, id string) error {
	switch reason {
	case "current_review_required":
		return &toolrejection.ToolReject{Code: policycode.SubmitVerdictReviewRequired, Data: map[string]any{"reason": reviewNotStarted, "workflow_work_id": questionReviewWorkID(id), "question_id": id}}
	case "investigation_required":
		return &toolrejection.ToolReject{Code: policycode.SubmitVerdictReviewRequired, Data: map[string]any{"reason": reviewNotStarted, "workflow_work_id": id, "question_id": id}}
	case "review_active":
		return &toolrejection.ToolReject{Code: policycode.SubmitVerdictReviewRequired, Data: map[string]any{"reason": reviewRunning, "workflow_work_id": questionReviewWorkID(id), "question_id": id}}
	case "investigation_active":
		return &toolrejection.ToolReject{Code: policycode.SubmitVerdictReviewRequired, Data: map[string]any{"reason": reviewRunning, "workflow_work_id": id, "question_id": id}}
	}
	var subjects []string
	if id != "" {
		subjects = []string{id}
	}
	data := guidance.OffenderHintData(subjects)
	data["reason"] = reason
	data["question_id"] = id
	return &toolrejection.ToolReject{Code: policycode.SubmitVerdictQuestionInvalid, Data: data}
}

// Follow-up requires an available investigation or review.
func checkQuestionContinuation(def workflowdef.ReviewLoopDef, claims []workflowvalidation.VerdictClaim, questions []reviewQuestionWork, tasks []api.WorkerTask, phase string) error {
	for _, claim := range claims {
		if def.ClassOf(claim.Status) != workflowdef.ClaimOpen {
			continue
		}
		for _, q := range questions {
			if q.ClaimID != claim.ID {
				continue
			}
			completed, active := questionAttempts(tasks, phase, q.ID)
			_, reviewing := questionAttempts(tasks, phase, questionReviewWorkID(q.ID))
			if active || reviewing || completed < def.FollowupAttempts || !questionReviewed(tasks, phase, q.ID, def.RequiredAgents) {
				return nil
			}
		}
	}
	return rejectReviewQuestion("investigations_exhausted", "")
}
