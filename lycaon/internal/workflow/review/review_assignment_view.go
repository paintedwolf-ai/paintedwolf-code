package review

import (
	"context"
	"encoding/json"
	"strconv"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

const ReadReviewTool = "read_review"

func rejectReviewView(reason, field string) error {
	return &toolrejection.ToolReject{Code: policycode.ReadReviewInvalid, Data: map[string]any{"reason": reason, "field": field}}
}

// RegisterReadReviewTool registers read_review on reg.
func RegisterReadReviewTool(reg *tools.DefaultRegistry, view func(context.Context, map[string]any, tools.ToolContext) (string, error)) error {
	if reg == nil {
		return nil
	}
	return reg.Register(ReadReviewTool, func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		if view == nil {
			return "", rejectReviewView("review_unavailable", "view")
		}
		return view(ctx, args, tctx)
	})
}

// ReviewSummary is what the active review phase covers and still needs.
type ReviewSummary struct {
	RunID              string            `json:"run_id"`
	Phase              string            `json:"phase"`
	Revision           string            `json:"revision"`
	WorkIDs            map[string]string `json:"work_ids"`
	Questions          json.RawMessage   `json:"questions"`
	ReviewPrerequisite any               `json:"review_prerequisite"`
}

type reviewAssignmentItem struct {
	AssignmentID      string   `json:"assignment_id"`
	WorkID            string   `json:"work_id"`
	Agent             string   `json:"agent"`
	Purpose           string   `json:"purpose"`
	JobStatus         string   `json:"job_status"`
	Revision          string   `json:"revision"`
	PredecessorJobIDs []string `json:"predecessor_job_ids"`
}

type reviewAssignmentsResult struct {
	Assignments []reviewAssignmentItem `json:"assignments"`
	NextCursor  string                 `json:"next_cursor"`
}

type reviewSubjectResult struct {
	AssignmentID     string          `json:"assignment_id"`
	Purpose          string          `json:"purpose"`
	CoverageRequired bool            `json:"coverage_required"`
	Revision         string          `json:"revision"`
	Facts            json.RawMessage `json:"facts"`
	Candidate        json.RawMessage `json:"candidate"`
	NextCursor       string          `json:"next_cursor"`
}

// View exposes bounded workflow review context through read_review.
func (m *Assignments) View(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
	if m == nil || m.Runs == nil || m.WorkerTasks == nil {
		return "", rejectReviewView("review_unavailable", "view")
	}
	for key := range args {
		switch key {
		case "view", "assignment_id", "cursor":
		default:
			if args[key] != nil {
				return "", rejectReviewView("unknown_argument", key)
			}
		}
	}
	sessionID := tctx.Identity.SessionID
	if tctx.Identity.WorkerJobID != "" {
		sessionID = tctx.Identity.ParentSessionID
	}
	run, err := m.Runs.ActiveBySession(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if run == nil {
		return "", rejectReviewView("no_active_review", "view")
	}
	view, _ := args["view"].(string)
	id, _ := args["assignment_id"].(string)
	cursor, _ := args["cursor"].(string)
	if view == "subject" && id == "" || view != "subject" && id != "" {
		return "", rejectReviewView("subject_requires_assignment_id", "assignment_id")
	}
	if view == "summary" && cursor != "" {
		return "", rejectReviewView("summary_has_no_cursor", "cursor")
	}
	var out any
	if tctx.Identity.WorkerJobID != "" {
		if view != "subject" || id == "" {
			return "", rejectReviewView("assigned_subject_only", "assignment_id")
		}
		tasks, err := m.WorkerTasks(ctx, run.ID)
		if err != nil {
			return "", err
		}
		allowed := false
		for _, task := range tasks {
			allowed = allowed || task.ID == id && task.ChildSessionID == tctx.Identity.SessionID
		}
		if !allowed {
			return "", rejectReviewView("assignment_not_bound_to_child", "assignment_id")
		}
	}
	switch view {
	case "summary":
		summary, err := m.Summary(ctx, run)
		if err != nil {
			return "", err
		}
		if summary == nil {
			return "", rejectReviewView("phase_not_review", "view")
		}
		out = summary
	case "assignments":
		bindings, err := m.Records.ReviewBindings(ctx, run.ID, run.CurrentPhase, cursor, 50)
		if err != nil {
			return "", err
		}
		rows := make([]reviewAssignmentItem, 0, len(bindings))
		for _, b := range bindings {
			rows = append(rows, reviewAssignmentItem{
				AssignmentID:      b.ID,
				WorkID:            b.WorkID,
				Agent:             b.Agent,
				Purpose:           string(b.Purpose),
				JobStatus:         b.JobStatus,
				Revision:          b.Subject.Facts.Revision,
				PredecessorJobIDs: b.PredecessorJobs,
			})
		}
		next := ""
		if len(bindings) == 50 {
			next = bindings[len(bindings)-1].ID
		}
		out = reviewAssignmentsResult{Assignments: rows, NextCursor: next}
	case "subject":
		binding, err := m.Records.ReviewBinding(ctx, id)
		if err != nil {
			return "", err
		}
		if binding == nil || binding.RunID != run.ID {
			return "", rejectReviewView("assignment_unavailable", "assignment_id")
		}
		offset := 0
		if cursor != "" {
			offset, err = strconv.Atoi(cursor)
			if err != nil || offset < 0 {
				return "", rejectReviewView("invalid_cursor", "cursor")
			}
		}
		page, next, err := reviewcoverage.Page(binding.Subject, offset, reviewcoverage.SubjectPageSize)
		if err != nil {
			return "", rejectReviewView("invalid_cursor", "cursor")
		}
		facts := page.Facts.Obligations
		facts = append(facts, page.Facts.Gaps...)
		factsRaw, err := json.Marshal(facts)
		if err != nil {
			return "", err
		}
		candidateRaw, err := json.Marshal(page.Candidate)
		if err != nil {
			return "", err
		}
		out = reviewSubjectResult{
			AssignmentID:     id,
			Purpose:          string(binding.Purpose),
			CoverageRequired: binding.CoverageRequired,
			Revision:         binding.Subject.Facts.Revision,
			Facts:            factsRaw,
			Candidate:        candidateRaw,
			NextCursor:       next,
		}
	default:
		return "", rejectReviewView("unknown_view", "view")
	}
	raw, err := json.Marshal(out)
	return string(raw), err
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
