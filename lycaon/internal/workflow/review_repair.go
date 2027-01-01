package workflow

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/jsonvalue"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpresentation "github.com/lycaon/lycaon/internal/workflow/presentation"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// ReviewRepairs accounts for refused verdicts and pauses a review whose repair
// cannot converge, retaining the evidence an incomplete report needs.
type ReviewRepairs struct {
	Runs        runstate.RunsRepository
	Vars        *runstate.Variables
	Resolver    *workflowcatalog.Resolver
	Coverage    *workflowreview.Coverage
	Verdicts    *workflowreview.Verdicts
	Journal     *runstate.Journal
	Publication reviewPublication
}

type reviewPublication interface {
	PublishSession(context.Context, *api.WorkflowRun)
}

// RecordRefused counts a verdict that was not accepted. It pauses the run once
// the repair of its review does not converge. It returns the id under which the
// verdict stays open.
func (m *ReviewRepairs) RecordRefused(ctx context.Context, refused workflowreview.RefusedVerdict) (string, error) {
	if refused.ResponseID == "" || refused.AttemptID == "" {
		return "", fmt.Errorf("review repair requires durable attempt and response identities")
	}
	unlock := m.Vars.Lock(refused.RunID)
	defer unlock()
	run, err := m.Runs.Get(ctx, refused.RunID)
	if err != nil {
		return "", err
	}
	if run.Status != api.WorkflowRunStatusRunning || run.CurrentPhase != refused.Phase {
		return "", nil
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return "", err
	}
	phase, err := manifest.CurrentPhase(run)
	if err != nil {
		return "", err
	}
	if phase.ReviewLoop == nil {
		return "", nil
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return "", err
	}
	rows, err := runstate.ReadReviewRepairs(vars)
	if err != nil {
		return "", err
	}
	response, feedback := refused.ResponseID, []api.ToolFeedback{refused.Feedback}
	for _, prior := range rows {
		if slices.ContainsFunc(prior.Responses, func(r runstate.ReviewRepairResponse) bool { return r.ID == response }) && (prior.Phase != run.CurrentPhase || prior.State != runstate.ReviewRepairRepairing) {
			return "", nil
		}
	}
	now := time.Now().UTC()
	if len(rows) == 0 || rows[len(rows)-1].Phase != run.CurrentPhase || rows[len(rows)-1].State != runstate.ReviewRepairRepairing {
		rows = append(rows, runstate.ReviewRepair{ID: uuid.NewString(), Phase: run.CurrentPhase, State: runstate.ReviewRepairRepairing, CreatedAt: now})
	}
	episode := &rows[len(rows)-1]
	if !episode.ObserveResponse(response, refused.AttemptID, runstate.ReviewIssueFingerprint(feedback)) {
		return episode.OpenVerdict(), nil
	}
	episode.CandidateMessageID, episode.Candidate = "", repairable(*phase.ReviewLoop, refused.Submission)
	episode.Diagnostics = feedback
	episode.UpdatedAt = now
	blocked := episode.Repeated >= runstate.ReviewRepairMaxRepeated || len(episode.Responses) >= runstate.ReviewRepairMaxAttempts
	var boundary *api.Message
	if blocked {
		episode.State = "blocked"
		snapshot := m.CaptureSnapshot(ctx, run, manifest, vars, refused.Submission)
		episode.Snapshot = &snapshot
		if phase.ReviewLoop.CarriesCoverage() && len(snapshot.Unavailable) == 0 {
			facts := workflowreview.BuildCoverageFacts(manifest, vars, snapshot.Workers, snapshot.Scans)
			episode.CoverageFacts = &facts
		}

		run.Status = api.WorkflowRunStatusPaused
		run.PauseReason = runstate.ReviewBlockedReason
		run.PausedAt = &now
		b := runstate.NewCommandBoundary(run, run.Revision, "paused", run.CurrentPhase, runstate.ReviewBlockedReason)
		boundary = &b
	}
	run.UpdatedAt = now
	vars = maps.Clone(vars)
	vars[runstate.ReviewRepairsKey] = rows
	if err := m.Journal.Commit(ctx, run, "review_repair", struct{ AttemptID string }{refused.AttemptID}, vars, boundary, "", runstate.WorkerMutation{HoldPending: blocked}, nil); err != nil {
		return "", err
	}
	m.Publication.PublishSession(ctx, run)
	return episode.OpenVerdict(), nil
}

// repairable is the verdict as its open row shows it. The list of set-asides is
// there even when the verdict had none, so that one statement adds to it.
func repairable(rl workflowdef.ReviewLoopDef, submission map[string]any) map[string]any {
	verdict, ok := submission["verdict"].(map[string]any)
	if !ok {
		return submission
	}
	verdict = maps.Clone(verdict)
	for field, kind := range rl.VerdictSchema {
		if _, given := verdict[field]; !given && strings.TrimSpace(kind) == workflowdef.VerdictSetAsidesType {
			verdict[field] = []any{}
		}
	}
	out := maps.Clone(submission)
	out["verdict"] = verdict
	return out
}

// CaptureSnapshot retains the inputs shared by review assignments and refusal accounting.
func (m *ReviewRepairs) CaptureSnapshot(ctx context.Context, run *api.WorkflowRun, manifest workflowdef.Manifest, vars map[string]any, candidate map[string]any) runstate.ReviewSnapshot {
	snapshot := runstate.ReviewSnapshot{Vars: map[string]any{}, Candidate: jsonvalue.CloneMap(candidate)}
	// Only report inputs are copied, excluding repair episodes themselves.
	for _, key := range []string{"fanout_plans"} {
		if value, ok := vars[key]; ok {
			snapshot.Vars[key] = value
		}
	}
	if m.Coverage != nil && m.Coverage.WorkerTasks != nil {
		workers, err := m.Coverage.WorkerTasks(ctx, run.ID)
		if err != nil {
			snapshot.Unavailable = append(snapshot.Unavailable, "worker ledger")
		} else {
			snapshot.Workers = workers
		}
	} else {
		snapshot.Unavailable = append(snapshot.Unavailable, "worker ledger")
	}
	if m.Coverage != nil && m.Coverage.Inventory != nil {
		inventory, err := workflowreview.LoadRunInventory(ctx, m.Coverage.Inventory, run.ID)
		if err != nil {
			snapshot.Unavailable = append(snapshot.Unavailable, "scan ledger")
		} else {
			snapshot.Scans = inventory.Scans
		}
	} else {
		snapshot.Unavailable = append(snapshot.Unavailable, "scan ledger")
	}
	verdicts, err := workflowpresentation.ReviewVerdicts(ctx, m.Verdicts, run, manifest)
	snapshot.Verdicts = verdicts
	if err != nil {
		snapshot.Unavailable = append(snapshot.Unavailable, "review evidence ledger")
	}
	return snapshot
}

const reviewContractInvalidCode = "WORKFLOW_REVIEW_CONTRACT_INVALID"

// BlockContract pauses a review whose offered contract cannot accept the
// host's own facts, before any model attempt is spent.
func (m *ReviewRepairs) BlockContract(ctx context.Context, runID string, cause error) error {
	unlock := m.Vars.Lock(runID)
	defer unlock()
	run, err := m.Runs.Get(ctx, runID)
	if err != nil {
		return err
	}
	if run.Status != api.WorkflowRunStatusRunning {
		return nil
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, runID)
	if err != nil {
		return err
	}
	repairs, err := runstate.ReadReviewRepairs(vars)
	if err != nil {
		return err
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return err
	}
	snapshot := m.CaptureSnapshot(ctx, run, manifest, vars, nil)
	now := time.Now().UTC()
	repair := runstate.ReviewRepair{Snapshot: &snapshot, ID: uuid.NewString(), Phase: run.CurrentPhase, State: runstate.ReviewRepairBlocked, CreatedAt: now, UpdatedAt: now, Diagnostics: []api.ToolFeedback{{Code: reviewContractInvalidCode, Details: map[string]any{"reason": cause.Error()}}}}
	if len(snapshot.Unavailable) == 0 {
		facts := workflowreview.BuildCoverageFacts(manifest, vars, snapshot.Workers, snapshot.Scans)
		repair.CoverageFacts = &facts
	}
	repairs = append(repairs, repair)

	vars = maps.Clone(vars)
	vars[runstate.ReviewRepairsKey] = repairs
	run.Status = api.WorkflowRunStatusPaused
	run.PauseReason = runstate.ReviewBlockedReason
	run.PausedAt = &now
	run.UpdatedAt = now
	boundary := runstate.NewCommandBoundary(run, run.Revision, "paused", run.CurrentPhase, runstate.ReviewBlockedReason)
	if err := m.Journal.Commit(ctx, run, "review_contract_blocked", struct{ Code string }{reviewContractInvalidCode}, vars, &boundary, "", runstate.WorkerMutation{HoldPending: true}, nil); err != nil {
		return err
	}
	m.Publication.PublishSession(ctx, run)
	return nil
}
