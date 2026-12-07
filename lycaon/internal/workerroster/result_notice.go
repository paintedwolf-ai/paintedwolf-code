package workerroster

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// ResultNotice describes a settled round for its coordinator's notice: the
// worker, its result handle, the report status, live disposition and
// acknowledgement state, the changed paths, and the instructions the round
// never received. ok is false for a job that runs no worker round.
func (s Source) ResultNotice(ctx context.Context, jobID string) (map[string]any, bool, error) {
	round, ok, err := s.Reader.Records.RoundByJob(ctx, jobID)
	if err != nil || !ok || s.Reader.Jobs == nil {
		return nil, false, err
	}
	job, found := s.Reader.Jobs.Get(jobID)
	if !found || job == nil {
		return nil, false, nil
	}
	actor := workerrecords.Actor{SessionID: job.ParentSessionID, Role: workerrecords.RoleCoordinator, PrincipalID: job.ParentSessionID}
	w, err := s.Reader.Records.Worker(ctx, actor, round.WorkerID)
	if err != nil {
		return nil, false, err
	}
	names, _, err := s.Reader.Records.NamesByJob(ctx, jobID)
	if err != nil {
		return nil, false, err
	}
	disps, err := s.Reader.Records.Dispositions(ctx, actor, round.WorkerID)
	if err != nil {
		return nil, false, err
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
	notice := map[string]any{
		"worker":       w.Name,
		"leg_status":   api.WorkerTaskLegStatus(*job),
		"disposition":  resultNoticeDisposition(changeState, round.CheckpointID, job),
		"acknowledged": strings.TrimSpace(disp.AccountedAt) != "",
	}
	if resultID != "" {
		notice["result_handle"] = resultID
	}
	summary := s.resultChangedSummary(job)
	notice["changed"], notice["changed_omitted"] = summary.Sample, summary.Omitted
	missed, err := s.Reader.Records.NotApplied(ctx, actor, w.ID, round.Ordinal)
	if err != nil {
		return nil, false, err
	}
	var bodies []string
	for _, m := range missed {
		bodies = append(bodies, clip(m.Body))
	}
	notice["not_applied"] = bodies
	return notice, true, nil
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
