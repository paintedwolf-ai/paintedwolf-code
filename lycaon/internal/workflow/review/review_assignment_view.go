package review

import (
	"context"
	"encoding/json"

	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// ReviewSummary is what the active review phase covers and still needs.
type ReviewSummary struct {
	RunID              string            `json:"run_id"`
	Phase              string            `json:"phase"`
	Revision           string            `json:"revision"`
	WorkIDs            map[string]string `json:"work_ids"`
	Questions          json.RawMessage   `json:"questions"`
	ReviewPrerequisite any               `json:"review_prerequisite"`
}

// Summary returns run's review summary, or nil when its phase holds no review.
func (m *Assignments) Summary(ctx context.Context, run *api.WorkflowRun) (*ReviewSummary, error) {
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return nil, err
	}
	phase, ok := manifest.PhaseByID(run.CurrentPhase)
	if !ok || phase.ReviewLoop == nil {
		return nil, nil
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	facts, err := m.Coverage.CoverageFacts(ctx, run, manifest)
	if err != nil {
		return nil, err
	}
	agents, _ := runstate.EffectiveReviewAgents(run.CurrentPhase, *phase.ReviewLoop, vars)
	work := make(map[string]string, len(agents))
	for _, agent := range agents {
		work[agent] = reviewWorkID(agent)
	}
	questions, err := reviewQuestions(vars, run.CurrentPhase)
	if err != nil {
		return nil, err
	}
	for i := range questions {
		questions[i].ReviewWorkID = questionReviewWorkID(questions[i].ID)
	}
	questionsRaw, err := json.Marshal(questions)
	if err != nil {
		return nil, err
	}
	tasks, err := m.WorkerTasks(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	subject, err := m.subjectFromFacts(ctx, run, manifest, *phase.ReviewLoop, facts)
	if err != nil {
		return nil, err
	}
	prerequisite, err := m.validate(ctx, run, *phase.ReviewLoop, *subject, tasks)
	if err != nil {
		return nil, err
	}
	summary := &ReviewSummary{
		RunID: run.ID, Phase: run.CurrentPhase, Revision: facts.Revision, WorkIDs: work, Questions: questionsRaw,
	}
	if prerequisite != nil {
		summary.ReviewPrerequisite = prerequisite.Data
	}
	return summary, nil
}
