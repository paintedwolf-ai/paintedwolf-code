package workerroster

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// ResultFacts reads only the live disposition and acknowledgement state for
// jobID without building changed path lists.
// ok is false for a job that runs no worker round.
func (s Source) ResultFacts(ctx context.Context, jobID string) (disposition string, acknowledged bool, ok bool, err error) {
	round, found, err := s.Reader.Records.RoundByJob(ctx, jobID)
	if err != nil || !found {
		return "", false, false, err
	}
	job, err := s.roundJob(ctx, jobID)
	if err != nil {
		return "", false, false, err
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
	disp.ChangeState = changeState
	change := workerops.RoundChangeForJob(round, *job, disp)
	return resultNoticeDisposition(change), strings.TrimSpace(disp.AccountedAt) != "", true, nil
}

// ResultNotice describes a settled round for its coordinator's notice: the
// worker and its round, the result handle, the report status, live disposition
// and acknowledgement state, the round that followed, and the changed paths.
// Whoever reads the rows the notice closes adds the standing and earlier rounds.
// A job with no round has no notice. Its attempt is not part of the rendered data.
func (s Source) ResultNotice(ctx context.Context, jobID string) (*anchor.FinishedWorker, int, error) {
	round, ok, err := s.Reader.Records.RoundByJob(ctx, jobID)
	if err != nil || !ok {
		return nil, 0, err
	}
	job, err := s.roundJob(ctx, jobID)
	if err != nil {
		return nil, 0, err
	}
	actor := workerrecords.Actor{SessionID: job.ParentSessionID, Role: workerrecords.RoleCoordinator, PrincipalID: job.ParentSessionID}
	w, err := s.Reader.Records.WorkerIdentity(ctx, actor, round.WorkerID)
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
	disp.ChangeState = changeState
	change := workerops.RoundChangeForJob(round, *job, disp)
	summary := s.resultChangedSummary(job)
	return &anchor.FinishedWorker{
		Worker:            w.Name,
		Round:             int(round.Ordinal),
		LegID:             strings.TrimSpace(job.LegID),
		LegStatus:         api.WorkerTaskLegStatus(*job),
		NextRound:         int(round.NextRound),
		NextRefused:       round.NextRefused,
		NextRefusedDetail: round.NextRefusedDetail,
		ResultHandle:      resultID,
		Disposition:       resultNoticeDisposition(change),
		Acknowledged:      strings.TrimSpace(disp.AccountedAt) != "",
		Changed:           summary.Sample,
		ChangedOmitted:    summary.Omitted,
		CompletedAt:       job.CompletedAt,
	}, job.Attempt, nil
}

func (s Source) roundJob(ctx context.Context, jobID string) (*api.WorkerTask, error) {
	if s.Reader.Jobs == nil {
		return nil, fmt.Errorf("worker job reader unavailable")
	}
	job, found, err := s.Reader.Jobs.ReadTask(ctx, jobID)
	if err != nil {
		return nil, fmt.Errorf("read worker round job %s: %w", jobID, err)
	}
	if !found || job == nil {
		return nil, fmt.Errorf("worker round job %s unavailable", jobID)
	}
	return job, nil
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
	changeState := disp.Current()
	if changeState == "" {
		changeState = strings.TrimSpace(names.Change)
	}
	return disp, changeState, resultID, nil
}

func resultNoticeDisposition(change workerstate.ResultChange) string {
	switch change {
	case workerstate.ResultChangeLanded:
		return "landed"
	case workerstate.ResultChangeRejected:
		return "rejected"
	case workerstate.ResultChangeShelved:
		return "shelved"
	case workerstate.ResultChangeOpen:
		return "pending"
	case workerstate.ResultChangeNone:
		return "none"
	default:
		return "none"
	}
}
