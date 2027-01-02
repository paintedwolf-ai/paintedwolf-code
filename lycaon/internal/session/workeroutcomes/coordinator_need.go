package workeroutcomes

import (
	"strings"

	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// CoordinatorNeed is what a worker's latest round asks of its coordinator. It
// is zero while that round is open.
type CoordinatorNeed struct {
	// Standing is the latest result's standing.
	Standing workerstate.ResultStanding
	// NeedsCoordinator is a needs_coordinator standing on an open worker whose
	// result the coordinator has not dealt with.
	NeedsCoordinator bool
	// StoppedWithWorkLeft is an open worker whose latest result did not finish
	// its assignment, dealt with or not.
	StoppedWithWorkLeft bool
}

// NeedOf derives what a worker asks from its latest round, that round's job and
// its result's disposition. A round whose job cannot be found proves nothing
// about its result, so it needs the coordinator.
func NeedOf(closed bool, round workerrecords.Round, job *api.WorkerTask, disp workerrecords.Disposition) CoordinatorNeed {
	if round.SettledAt == "" || (job != nil && !job.Status.IsTerminal()) {
		return CoordinatorNeed{}
	}
	var facts resultFacts
	if job != nil {
		facts = factsFromResult(job.Status, job.Result)
	}
	need := CoordinatorNeed{Standing: facts.withRound(int(round.NextRound), round.NextRefused).standing()}
	if closed {
		return need
	}
	dealtWith := disp.AccountedAt != "" || disp.ChangeState != ""
	need.NeedsCoordinator = need.Standing == workerstate.StandingNeedsCoordinator && !dealtWith
	need.StoppedWithWorkLeft = need.Standing != workerstate.StandingComplete && !need.Standing.CarriesOn()
	return need
}

// roundOpen reports a worker with a round running, queued or about to follow.
func (w WorkerReading) roundOpen() bool {
	return w.Key.JobID != "" && (w.Need.Standing == "" || w.Need.Standing.CarriesOn())
}

// WorkersNeedingCoordinator names every worker that needs its coordinator.
func (r ParentReading) WorkersNeedingCoordinator() []string {
	var names []string
	for _, w := range r.Workers {
		if w.Need.NeedsCoordinator {
			names = append(names, w.Key.WorkerName)
		}
	}
	return names
}

// SettledWorker is a worker whose latest round settled with none following it.
type SettledWorker struct {
	Name    string
	JobID   string
	Status  api.WorkerSummaryStatus
	Summary string
}

// SettledWorkers lists every worker that finished, stopped, or waits for its
// coordinator, closed workers included.
func (r ParentReading) SettledWorkers() []SettledWorker {
	var out []SettledWorker
	for _, w := range r.Workers {
		if w.Key.JobID == "" || w.roundOpen() {
			continue
		}
		settled := SettledWorker{Name: w.Key.WorkerName, JobID: w.Key.JobID}
		if w.job != nil {
			settled.Status = settledStatus(*w.job)
			if w.job.Result != nil {
				settled.Summary = strings.TrimSpace(w.job.Result.Summary)
			}
		}
		out = append(out, settled)
	}
	return out
}

// settledStatus is how a finished job settled. A completed job states it in its
// result; the queue refuses one that does not.
func settledStatus(job api.WorkerTask) api.WorkerSummaryStatus {
	if job.Status == api.WorkerStatusComplete {
		if status := factsFromResult(job.Status, job.Result).status; status != "" {
			return status
		}
	}
	return api.WorkerSummaryStatus(job.Status)
}
