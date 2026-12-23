package review

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/toolrejection"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	workflowvalidation "github.com/lycaon/lycaon/internal/workflow/validation"
	"github.com/lycaon/lycaon/pkg/api"
)

func (r Assignments) retainAccepted(ctx context.Context, active *api.WorkflowRun, rl workflowdef.ReviewLoopDef, verdict map[string]string, validated reviewValidation) (reviewValidation, error) {
	manifest, err := r.Resolver.ForRun(ctx, active)
	if err != nil {
		return reviewValidation{}, err
	}
	inputRevision, err := r.Records.ReviewInputRevision(ctx, active.ID)
	if err != nil {
		return reviewValidation{}, err
	}
	if r.Snapshot == nil {
		return reviewValidation{}, fmt.Errorf("accepted review snapshot owner unavailable")
	}
	snapshot := r.Snapshot(ctx, active, manifest, validated.Vars)
	if len(snapshot.Unavailable) > 0 {
		return reviewValidation{}, fmt.Errorf("accepted review inputs unavailable: %v", snapshot.Unavailable)
	}
	facts := BuildCoverageFacts(manifest, validated.Vars, snapshot.Workers, snapshot.Scans)
	facts.InputRevision = inputRevision
	review, err := workflowvalidation.ParseVerdictCoverage(rl, verdict)
	if err != nil {
		return reviewValidation{}, err
	}
	if review == nil || review.Revision != facts.Revision {
		validated.Outcome.Valid = false
		validated.Outcome.CoverageIssue = &toolrejection.ToolReject{Code: policycode.SubmitVerdictReviewContextChanged, Data: map[string]any{"action": "refresh_context", "revision": facts.Revision}}
	} else {
		accepted := runstate.AcceptedReviewInputs{Facts: facts, Snapshot: snapshot}
		for _, task := range snapshot.Workers {
			if task.WorkflowPhase != active.CurrentPhase || !api.WorkerReviewSucceeded(task) {
				continue
			}
			binding, err := r.Records.ReviewBinding(ctx, task.ID)
			if err != nil {
				return reviewValidation{}, err
			}
			if binding != nil {
				accepted.ResultJobs = append(accepted.ResultJobs, task.ID)
			}
		}
		raw, err := json.Marshal(accepted)
		if err != nil {
			return reviewValidation{}, err
		}
		validated.Vars = runstate.SetHostVar(validated.Vars, "accepted_review_subjects."+active.CurrentPhase, string(raw))
		validated.Outcome.AcceptedWorkerJobs = acceptedCoverageWorkerJobs(facts, snapshot.Workers, accepted.ResultJobs)
	}
	return validated, nil
}

// Coverage can bind earlier work as well as the current reviewers.
func acceptedCoverageWorkerJobs(facts reviewcoverage.Facts, workers []api.WorkerTask, reviewResultJobs []string) []string {
	completedByID := make(map[string]struct{}, len(workers))
	for _, task := range workers {
		if task.Status == api.WorkerStatusComplete && api.WorkerTaskLegStatus(task) == workercompletion.LegStatusComplete {
			completedByID[strings.TrimSpace(task.ID)] = struct{}{}
		}
	}
	var out []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	for _, id := range reviewResultJobs {
		add(id)
	}
	for _, fact := range facts.Obligations {
		for _, id := range fact.Tasks {
			if _, ok := completedByID[strings.TrimSpace(id)]; ok {
				add(id)
			}
		}
	}
	slices.Sort(out)
	return out
}
