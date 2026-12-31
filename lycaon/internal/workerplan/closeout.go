package workerplan

import (
	"context"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// Gap names what a closeout check found unsettled.
type Gap string

const (
	// GapUnstarted: a planned worker has not run.
	GapUnstarted Gap = "unstarted"
	// GapRoundActive: the worker's latest round has not settled.
	GapRoundActive Gap = "round_active"
	// GapRoundIncomplete: the worker's latest round ended without completing.
	GapRoundIncomplete Gap = "round_incomplete"
	// GapCriteriaUnmet: the latest result fails typed criteria; Unmet lists them.
	GapCriteriaUnmet Gap = "criteria_unmet"
	// GapChangesPending: the latest result's changes are neither landed nor shelved.
	GapChangesPending Gap = "changes_pending"
	// GapChangesShelved: the plan requires file changes that were shelved.
	GapChangesShelved Gap = "changes_shelved"
	// GapChangesRejected: the plan requires file changes that were rejected or
	// undone by a rewind.
	GapChangesRejected Gap = "changes_rejected"
	// GapScanPending: the landed change's scan obligation is still running.
	GapScanPending Gap = "scan_pending"
	// GapScanFailed: the landed change's scan obligation did not clear.
	GapScanFailed Gap = "scan_failed"
)

// CloseoutVerdict reports whether a session's planned workers are settled.
// A verdict that is not OK names one gap and the worker it concerns.
type CloseoutVerdict struct {
	OK     bool
	Code   string
	Gap    Gap
	LegID  string
	Worker string
	// WorkID is the worker's plan work identity, empty for a worker with
	// criteria but no plan.
	WorkID   string
	ResultID string
	// Unmet lists the criteria that did not pass, in plan order.
	Unmet    []string
	Outcomes []workerrecords.CriterionOutcome
	// ScanID names the scan behind a scan gap.
	ScanID string
}

func settled() CloseoutVerdict { return CloseoutVerdict{OK: true} }

func unsettled(w workerrecords.Worker, gap Gap) CloseoutVerdict {
	return CloseoutVerdict{Code: policycode.CoordinatorCriteriaUnmet.String(), Gap: gap, LegID: legIdentifier(w), Worker: w.Name, WorkID: w.WorkflowWorkID}
}

// CheckSessionCloseout reports the first gap among the session's open planned
// or criteria-bearing workers, then the scan gate of its latest landed change.
// workspacePath is where file criteria read diffs.
func (s *Service) CheckSessionCloseout(ctx context.Context, sessionID, workspacePath string) (CloseoutVerdict, error) {
	actor := coordinator(sessionID)
	planned, err := s.plannedWorkers(ctx, actor)
	if err != nil {
		return CloseoutVerdict{}, err
	}
	if len(planned) == 0 {
		return settled(), nil
	}
	for _, w := range planned {
		verdict, err := s.checkWorkerCloseout(ctx, actor, w, workspacePath)
		if err != nil || !verdict.OK {
			return verdict, err
		}
	}
	hostDir, err := s.hostDataDir(ctx, planned[0].ProjectID)
	if err != nil {
		return CloseoutVerdict{}, err
	}
	err = s.security.CheckSession(ctx, sessionID, hostDir)
	if pending, ok := scan.AsGatePending(err); ok {
		verdict := unsettled(planned[0], GapScanPending)
		verdict.ScanID = pending.ScanID
		return verdict, nil
	}
	if failed, ok := scan.AsGateFailed(err); ok {
		verdict := unsettled(planned[0], GapScanFailed)
		verdict.ScanID = failed.ScanID
		return verdict, nil
	}
	if err != nil {
		return CloseoutVerdict{}, err
	}
	return settled(), nil
}

// plannedWorkers lists the session's open workers that closeout answers for.
func (s *Service) plannedWorkers(ctx context.Context, actor workerrecords.Actor) ([]workerrecords.Worker, error) {
	workers, err := s.records.Workers(ctx, actor)
	if err != nil {
		return nil, err
	}
	var planned []workerrecords.Worker
	for _, w := range workers {
		if w.ClosedAt == "" && w.Damage != nil {
			return nil, w.Damage
		}
		if w.ClosedAt == "" && (w.BlueprintPath != "" || len(w.Criteria) > 0) {
			planned = append(planned, w)
		}
	}
	return planned, nil
}

func (s *Service) checkWorkerCloseout(ctx context.Context, actor workerrecords.Actor, w workerrecords.Worker, workspacePath string) (CloseoutVerdict, error) {
	rounds, err := s.records.Rounds(ctx, actor, w.ID)
	if err != nil {
		return CloseoutVerdict{}, err
	}
	if len(rounds) == 0 {
		return unsettled(w, GapUnstarted), nil
	}
	last := rounds[len(rounds)-1]
	if last.SettledAt == "" {
		return unsettled(w, GapRoundActive), nil
	}
	verdict := unsettled(w, "")
	verdict.ResultID = last.ResultID
	job, ok, err := s.jobs.ReadTask(ctx, last.JobID)
	if err != nil {
		return CloseoutVerdict{}, err
	}
	if !ok || job == nil || job.Status != api.WorkerStatusComplete {
		verdict.Code, verdict.Gap = policycode.CoordinatorUngroundedClaim.String(), GapRoundIncomplete
		return verdict, nil
	}
	disp, err := s.resultDisposition(ctx, actor, w.ID, last.ResultID)
	if err != nil {
		return CloseoutVerdict{}, err
	}
	// Keep the delivered file and summary outcomes. A saved test verdict
	// alone cannot tie the check to this job or the version it delivered.
	in := DeliveryInput{
		Worker: w, Job: job, ProjectDir: workspacePath,
		JobComplete: true, Recorded: disp.CriteriaOutcomes,
	}
	if job.Result != nil {
		in.Summary = job.Result.Summary
		in.ChangeReport = job.Result.ChangeReport
	}
	outcomes, err := s.EvaluateCriteria(ctx, in)
	if err != nil {
		return CloseoutVerdict{}, err
	}
	verdict.Outcomes = outcomes
	if unmet := unmetCriteria(w.Criteria, outcomes); len(unmet) > 0 {
		verdict.Gap, verdict.Unmet = GapCriteriaUnmet, unmet
		if slices.Contains(unmet, criterionJobComplete) || slices.Contains(unmet, criterionSummaryPresent) {
			verdict.Code = policycode.CoordinatorUngroundedClaim.String()
		}
		return verdict, nil
	}
	if api.WorkerTaskOverlayOpen(job) && disp.ChangeState != workerrecords.ChangeShelved {
		verdict.Gap = GapChangesPending
		return verdict, nil
	}
	if requiresFileChanges(w.Criteria) {
		switch disp.Current() {
		case workerrecords.ChangeShelved:
			verdict.Gap = GapChangesShelved
			return verdict, nil
		case workerrecords.ChangeRejected, workerrecords.ChangeUndone:
			verdict.Gap = GapChangesRejected
			return verdict, nil
		}
	}
	return settled(), nil
}

func (s *Service) resultDisposition(ctx context.Context, actor workerrecords.Actor, workerID, resultID string) (workerrecords.Disposition, error) {
	if resultID == "" {
		return workerrecords.Disposition{}, nil
	}
	dispositions, err := s.records.Dispositions(ctx, actor, workerID)
	if err != nil {
		return workerrecords.Disposition{}, err
	}
	for _, d := range dispositions {
		if d.ResultID == resultID {
			return d, nil
		}
	}
	return workerrecords.Disposition{}, nil
}

// SettledWorkflowRunID returns the workflow run of the session's planned
// workers once all of them are settled, and "" until then.
func (s *Service) SettledWorkflowRunID(ctx context.Context, sessionID string) (string, error) {
	verdict, err := s.CheckSessionCloseout(ctx, sessionID, "")
	if err != nil || !verdict.OK {
		return "", err
	}
	planned, err := s.plannedWorkers(ctx, coordinator(sessionID))
	if err != nil {
		return "", err
	}
	for _, w := range planned {
		if w.WorkflowRunID != "" {
			return w.WorkflowRunID, nil
		}
	}
	return "", nil
}

// CloseoutComplete reports whether the session's planned workers are settled.
// A session with none is complete.
func (s *Service) CloseoutComplete(ctx context.Context, sessionID string) (bool, error) {
	verdict, err := s.CheckSessionCloseout(ctx, sessionID, "")
	return verdict.OK, err
}

// SessionWorkIDs returns the work identities of the session's open workers
// that belong to a plan, a workflow or carry criteria, and have started.
func (s *Service) SessionWorkIDs(ctx context.Context, sessionID string) ([]string, error) {
	actor := coordinator(sessionID)
	workers, err := s.records.Workers(ctx, actor)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, w := range workers {
		if w.ClosedAt == "" && w.Damage != nil {
			return nil, w.Damage
		}
		if w.ClosedAt != "" || (w.BlueprintPath == "" && len(w.Criteria) == 0 && w.WorkflowWorkID == "") {
			continue
		}
		rounds, err := s.records.Rounds(ctx, actor, w.ID)
		if err != nil {
			return nil, err
		}
		if len(rounds) > 0 {
			out = append(out, legIdentifier(w))
		}
	}
	return out, nil
}

func legIdentifier(w workerrecords.Worker) string {
	if w.WorkflowWorkID != "" {
		return w.WorkflowWorkID
	}
	return w.Name
}

// unmetCriteria lists the criteria with no passing outcome, in plan order.
func unmetCriteria(criteria []string, outcomes []workerrecords.CriterionOutcome) []string {
	passed := make(map[string]bool, len(outcomes))
	for _, o := range outcomes {
		passed[o.Criterion] = o.Passed
	}
	var unmet []string
	for _, c := range criteria {
		if !passed[c] {
			unmet = append(unmet, c)
		}
	}
	return unmet
}

func requiresFileChanges(criteria []string) bool {
	for _, c := range criteria {
		if strings.HasPrefix(c, criterionFileModified) {
			return true
		}
	}
	return false
}
