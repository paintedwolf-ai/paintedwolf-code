package workerroster

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// ResultFacts reads only the live disposition and acknowledgement state for
// jobID without building changed path lists or loading unapplied instructions.
// ok is false for a job that runs no worker round.
func (s Source) ResultFacts(ctx context.Context, jobID string) (disposition string, acknowledged bool, ok bool, err error) {
	round, found, err := s.Reader.Records.RoundByJob(ctx, jobID)
	if err != nil || !found || s.Reader.Jobs == nil {
		return "", false, false, err
	}
	job, hasJob := s.Reader.Jobs.Get(jobID)
	if !hasJob || job == nil {
		return "", false, false, nil
	}
	actor := workerrecords.Actor{SessionID: job.ParentSessionID, Role: workerrecords.RoleCoordinator, PrincipalID: job.ParentSessionID}
	names, _, err := s.Reader.Records.NamesByJob(ctx, jobID)
	if err != nil {
		return "", false, false, err
	}
	disp, changeState, _, err := s.loadResultDisposition(ctx, actor, round, names)
	if err != nil {
		return "", false, false, err
	}
	return resultNoticeDisposition(changeState, round.CheckpointID, job), strings.TrimSpace(disp.AccountedAt) != "", true, nil
}

// ResultNotice describes a settled round for its coordinator's notice: the
// worker, its result handle, the report status, live disposition and
// acknowledgement state, the changed paths, and unreceived instructions.
// A job with no round has no notice. Its attempt is not part of the rendered data.
func (s Source) ResultNotice(ctx context.Context, jobID string) (map[string]any, int, error) {
	round, ok, err := s.Reader.Records.RoundByJob(ctx, jobID)
	if err != nil || !ok {
		return nil, 0, err
	}
	if s.Reader.Jobs == nil {
		return nil, 0, fmt.Errorf("worker job reader unavailable")
	}
	job, found := s.Reader.Jobs.Get(jobID)
	if !found || job == nil {
		return nil, 0, fmt.Errorf("worker round job %s unavailable", jobID)
	}
	actor := workerrecords.Actor{SessionID: job.ParentSessionID, Role: workerrecords.RoleCoordinator, PrincipalID: job.ParentSessionID}
	w, err := s.Reader.Records.Worker(ctx, actor, round.WorkerID)
	if err != nil {
		return nil, 0, err
	}
	names, _, err := s.Reader.Records.NamesByJob(ctx, jobID)
	if err != nil {
		return nil, 0, err
	}
	disp, changeState, resultID, err := s.loadResultDisposition(ctx, actor, round, names)
	if err != nil {
		return nil, 0, err
	}
	notice := map[string]any{
		"worker":       w.Name,
		"leg_status":   api.WorkerTaskLegStatus(*job),
		"disposition":  resultNoticeDisposition(changeState, round.CheckpointID, job),
		"acknowledged": strings.TrimSpace(disp.AccountedAt) != "",
	}
	if resultID != "" {
		notice["result_handle"] = resultID
		notice["acknowledge_call"] = AcknowledgeCall(resultID)
	}
	summary := s.resultChangedSummary(job)
	notice["changed"], notice["changed_omitted"] = summary.Sample, summary.Omitted
	missed, err := s.Reader.Records.NotApplied(ctx, actor, w.ID, round.Ordinal)
	if err != nil {
		return nil, 0, err
	}
	var bodies []string
	for _, m := range missed {
		bodies = append(bodies, clip(m.Body))
	}
	notice["not_applied"] = bodies
	return notice, job.Attempt, nil
}

func (s Source) loadResultDisposition(
	ctx context.Context,
	actor workerrecords.Actor,
	round workerrecords.Round,
	names workerrecords.JobNames,
) (workerrecords.Disposition, string, string, error) {
	disps, err := s.Reader.Records.Dispositions(ctx, actor, round.WorkerID)
	if err != nil {
		return workerrecords.Disposition{}, "", "", err
	}
	resultID := strings.TrimSpace(names.Handle)
	if resultID == "" {
		resultID = strings.TrimSpace(round.ResultID)
	}
	var disp workerrecords.Disposition
	for _, d := range disps {
		if resultID != "" && d.ResultID == resultID {
			disp = d
			break
		}
	}
	changeState := strings.TrimSpace(disp.ChangeState)
	if changeState == "" {
		changeState = strings.TrimSpace(names.Change)
	}
	return disp, changeState, resultID, nil
}

func resultNoticeDisposition(changeState, checkpointID string, job *api.WorkerTask) string {
	switch strings.TrimSpace(changeState) {
	case workerrecords.ChangeLanded:
		return "landed"
	case workerrecords.ChangeRejected:
		return "rejected"
	case workerrecords.ChangeShelved:
		return "shelved"
	}
	if strings.TrimSpace(checkpointID) != "" {
		return "pending"
	}
	if job != nil && job.EffectiveScope().IsWrite() && strings.TrimSpace(job.WorkspaceRoot) != "" && job.MergeStatus == api.WorkerMergeStatusPending {
		return "pending"
	}
	return "none"
}

// AcknowledgeCall is the update_progress call that accounts for a settled
// worker result.
func AcknowledgeCall(resultID string) hostsyntax.ToolCall {
	return hostsyntax.NewToolCall("update_progress", map[string]any{"acknowledge_results": []string{resultID}}, false)
}
