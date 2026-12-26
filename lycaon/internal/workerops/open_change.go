package workerops

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// LatestOpenChange selects the newest settled result with open changes,
// followed by the earlier open rounds it carries. A preview omits its own
// worker even when it addresses a different round of that worker.
func (r Reader) LatestOpenChange(ctx context.Context, actor workerrecords.Actor, w workerrecords.Worker, jobs map[string]api.WorkerTask, previewJob string) ([]workerrecords.Round, error) {
	if w.ClosedAt != "" {
		return nil, nil
	}
	rounds, err := r.Records.Rounds(ctx, actor, w.ID)
	if err != nil || len(rounds) == 0 {
		return nil, err
	}
	if previewJob != "" {
		for _, round := range rounds {
			if round.JobID == previewJob {
				return nil, nil
			}
		}
	}
	dispositions, err := r.Records.Dispositions(ctx, actor, w.ID)
	if err != nil {
		return nil, err
	}
	dispByResult := make(map[string]workerrecords.Disposition, len(dispositions))
	for _, d := range dispositions {
		dispByResult[d.ResultID] = d
	}
	var open []workerrecords.Round
	for i := len(rounds) - 1; i >= 0; i-- {
		round := rounds[i]
		if round.SettledAt == "" || round.ResultID == "" {
			continue
		}
		job, ok := jobs[round.JobID]
		if !ok || job.ParentSessionID != actor.SessionID {
			return nil, fmt.Errorf("missing job %q for settled worker round", round.JobID)
		}
		if roundChange(round, job, dispByResult[round.ResultID]) == workerstate.ResultChangeOpen {
			open = append(open, round)
		}
	}
	return open, nil
}

func roundChange(round workerrecords.Round, job api.WorkerTask, disp workerrecords.Disposition) workerstate.ResultChange {
	return workerstate.RoundChange(workerstate.RoundChangeFacts{
		HasCheckpoint: round.CheckpointID != "",
		ChangeState:   disp.ChangeState,
		WriteScope:    job.EffectiveScope().IsWrite(),
		MergeStatus:   api.WorkerMergeStatus(strings.TrimSpace(string(job.MergeStatus))),
	})
}
