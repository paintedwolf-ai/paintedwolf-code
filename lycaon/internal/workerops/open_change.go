package workerops

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// LatestOpenChange selects the newest settled result with open changes,
// followed by the earlier open rounds it carries. A preview omits its own
// worker even when it addresses a different round of that worker.
func (r Reader) LatestOpenChange(ctx context.Context, actor workerrecords.Actor, w workerrecords.Worker, jobs map[string]api.WorkerTask, previewJob string) ([]workerrecords.Round, error) {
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
			return nil, fmt.Errorf("%w: job %q of a settled round is not among the session's jobs", db.ErrDamaged, round.JobID)
		}
		disp := dispByResult[round.ResultID]
		if job.WorkspaceKind == api.WorkerWorkspaceKindUnreadable && undecided(round, disp) {
			return nil, fmt.Errorf("%w: job %q of a settled round cannot be read", db.ErrDamaged, round.JobID)
		}
		if RoundChangeForJob(round, job, disp) == workerstate.ResultChangeOpen {
			open = append(open, round)
		}
	}
	return open, nil
}

// undecided reports whether a round's own records leave open what became of its
// file changes, so that only its job can tell.
func undecided(round workerrecords.Round, disp workerrecords.Disposition) bool {
	changed := round.Changed()
	return disp.ChangeState == "" && (changed == nil || *changed)
}
