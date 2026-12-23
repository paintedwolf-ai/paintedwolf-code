package workeroutcomes

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/session/workercloseout"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerRoundsReader loads all worker round facts for a coordinator session
// from the worker records store (rounds, results, dispositions, closed, stopped).
type WorkerRoundsReader func(ctx context.Context, sessionID string) ([]WorkerRoundFact, error)

// WorkerRoundFact is one round row for a worker in a coordinator session, read
// from worker records (workers, worker_rounds, worker_jobs, worker_results,
// worker_result_dispositions).
type WorkerRoundFact struct {
	WorkerRecordID    string
	WorkerHandle      string
	WorkerClosed      bool
	StopRequested     bool
	JobID             string
	Round             int
	Settled           bool
	JobStatus         api.WorkerStatus
	ResultID          string
	CheckpointID      string
	Result            *api.WorkerResult
	NextRound         int
	NextRefused       api.WorkerRoundNextRefused
	Accounted         bool
	ChangeState       string
	HasPendingOverlay bool
}

// WorkerCoordinatorNeed is the per-worker derivation from worker records of
// whether a worker needs the coordinator, has open changes, or is stopped with
// work left.
type WorkerCoordinatorNeed struct {
	WorkerKey         string
	WorkerRecordID    string
	WorkerHandle      string
	JobID             string
	Round             int
	Status            api.WorkerSummaryStatus
	LegStatus         string
	NextRound         int
	NextRefused       api.WorkerRoundNextRefused
	HasUnsettledRound bool
	Closed            bool
	HasOpenChanges    bool
	OpenChangeJobIDs  []string
	// Standing is the latest result's standing; empty while a round runs or is queued.
	Standing ResultStanding
	// NeedsCoordinator is a needs_coordinator standing on an open worker that
	// the coordinator has not dealt with.
	NeedsCoordinator bool
	// StoppedWithWorkLeft is an open worker whose latest result did not finish
	// its assignment, dealt with or not.
	StoppedWithWorkLeft bool
}

func roundIsUnsettled(r WorkerRoundFact) bool {
	switch r.JobStatus {
	case api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusWaiting, api.WorkerStatusHeld:
		return true
	case api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled:
	}
	if strings.TrimSpace(r.WorkerRecordID) != "" {
		return !r.Settled
	}
	return false
}

// DeriveWorkerOutcomes derives per-worker coordinator need, open changes,
// result standing, and stopped-with-work-left state directly from worker
// records (rounds, results, dispositions, closed, stopped), never from the
// transcript.
func DeriveWorkerOutcomes(rounds []WorkerRoundFact) []WorkerCoordinatorNeed {
	if len(rounds) == 0 {
		return nil
	}
	type workerGroup struct {
		key             string
		workerRecordID  string
		workerHandle    string
		closed          bool
		hasUnsettled    bool
		openChangeJobs  []string
		hasLatest       bool
		latest          WorkerRoundFact
		latestSettled   bool
		latestSettledFn WorkerRoundFact
	}
	byWorker := make(map[string]*workerGroup)
	var order []string
	for _, r := range rounds {
		workerRecordID := strings.TrimSpace(r.WorkerRecordID)
		jobID := strings.TrimSpace(r.JobID)
		key := workerRecordID
		if key == "" {
			key = jobID
		}
		if key == "" {
			continue
		}
		g, exists := byWorker[key]
		if !exists {
			g = &workerGroup{
				key:            key,
				workerRecordID: workerRecordID,
				workerHandle:   strings.TrimSpace(r.WorkerHandle),
				closed:         r.WorkerClosed,
			}
			byWorker[key] = g
			order = append(order, key)
		} else {
			if g.workerHandle == "" {
				g.workerHandle = strings.TrimSpace(r.WorkerHandle)
			}
			g.closed = g.closed || r.WorkerClosed
		}
		unsettled := roundIsUnsettled(r)
		if unsettled {
			g.hasUnsettled = true
		} else if (strings.TrimSpace(r.CheckpointID) != "" || (workerRecordID == "" && r.HasPendingOverlay)) && strings.TrimSpace(r.ChangeState) == "" {
			if jobID != "" {
				g.openChangeJobs = append(g.openChangeJobs, jobID)
			}
		}
		if !g.hasLatest || r.Round > g.latest.Round || (r.Round == g.latest.Round && unsettled && !roundIsUnsettled(g.latest)) {
			g.latest = r
			g.hasLatest = true
		}
		if !unsettled && isWatchSettledRound(r) {
			if !g.latestSettled || r.Round >= g.latestSettledFn.Round {
				g.latestSettledFn = r
				g.latestSettled = true
			}
		}
	}

	out := make([]WorkerCoordinatorNeed, 0, len(order))
	for _, key := range order {
		g := byWorker[key]
		if !g.hasLatest {
			continue
		}
		r := g.latest
		status, legStatus, nextRound, nextRefused, _ := roundOutcomeFacts(r)
		settledStanding := RoundStanding(r)
		hasUnsettled := g.hasUnsettled || settledStanding.CarriesOn()
		dealtWith := r.Accounted || strings.TrimSpace(r.ChangeState) != ""

		var standing ResultStanding
		if !hasUnsettled && isWatchSettledRound(r) {
			standing = settledStanding
		}
		out = append(out, WorkerCoordinatorNeed{
			WorkerKey:           g.key,
			WorkerRecordID:      g.workerRecordID,
			WorkerHandle:        g.workerHandle,
			JobID:               strings.TrimSpace(r.JobID),
			Round:               r.Round,
			Status:              status,
			LegStatus:           legStatus,
			NextRound:           nextRound,
			NextRefused:         nextRefused,
			HasUnsettledRound:   hasUnsettled,
			Closed:              g.closed,
			HasOpenChanges:      len(g.openChangeJobs) > 0,
			OpenChangeJobIDs:    g.openChangeJobs,
			Standing:            standing,
			NeedsCoordinator:    standing == StandingNeedsCoordinator && !g.closed && !dealtWith,
			StoppedWithWorkLeft: standing != "" && standing != StandingComplete && !g.closed,
		})
	}
	return out
}

// WorkersNeedingCoordinator returns the per-worker outcomes whose latest
// settled result needs the coordinator, derived strictly from worker records.
func WorkersNeedingCoordinator(rounds []WorkerRoundFact) []WorkerCoordinatorNeed {
	all := DeriveWorkerOutcomes(rounds)
	var needing []WorkerCoordinatorNeed
	for _, w := range all {
		if w.NeedsCoordinator {
			needing = append(needing, w)
		}
	}
	return needing
}

// WorkersNeedingCoordinatorNames returns the names (handles, falling back to
// worker key) of every worker that needs the coordinator, in stable order, so
// host advice such as send_on can name workers directly from this derivation.
func WorkersNeedingCoordinatorNames(rounds []WorkerRoundFact) []string {
	needing := WorkersNeedingCoordinator(rounds)
	if len(needing) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(needing))
	names := make([]string, 0, len(needing))
	for _, w := range needing {
		name := strings.TrimSpace(w.WorkerHandle)
		if name == "" {
			name = strings.TrimSpace(w.WorkerRecordID)
		}
		if name == "" {
			name = strings.TrimSpace(w.WorkerKey)
		}
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	return names
}

// OpenChangesOnSettledWorkers returns job IDs of results with open changes on
// workers that have no round running or queued (and are not closed).
func OpenChangesOnSettledWorkers(rounds []WorkerRoundFact) []string {
	var jobs []string
	for _, w := range DeriveWorkerOutcomes(rounds) {
		if w.Closed || w.HasUnsettledRound || !w.HasOpenChanges {
			continue
		}
		jobs = append(jobs, w.OpenChangeJobIDs...)
	}
	return jobs
}

// HasOpenChangesOnSettledWorkers reports whether any worker with no round
// running or queued has open changes waiting to land, reject, or shelve.
func HasOpenChangesOnSettledWorkers(rounds []WorkerRoundFact) bool {
	return len(OpenChangesOnSettledWorkers(rounds)) > 0
}

// HasSettledWorkerCompletion reports whether any worker has settled with no
// round running or queued.
func HasSettledWorkerCompletion(rounds []WorkerRoundFact) bool {
	for _, w := range DeriveWorkerOutcomes(rounds) {
		if !w.HasUnsettledRound && w.JobID != "" {
			return true
		}
	}
	return false
}

// WorkerRoundStoppedWithWorkLeft reports whether a worker's latest round fact
// leaves it stopped with work left (open, settled, no next round, assignment
// not complete).
func WorkerRoundStoppedWithWorkLeft(r WorkerRoundFact) bool {
	outcomes := DeriveWorkerOutcomes([]WorkerRoundFact{r})
	return len(outcomes) == 1 && outcomes[0].StoppedWithWorkLeft
}

// SettledWorkerRound is the latest settled round for a worker when no round
// follows it, running or queued.
type SettledWorkerRound struct {
	WorkerKey      string
	WorkerRecordID string
	WorkerHandle   string
	JobID          string
	Round          int
	Status         api.WorkerSummaryStatus
	Summary        string
	NextRefused    api.WorkerRoundNextRefused
}

// LatestSettledWorkerRounds keys rounds by worker, picks each worker's latest
// round by ordinal, and returns every worker whose latest round has settled
// with no round following it (complete, blocked, refused, failed, or stopped).
func LatestSettledWorkerRounds(rounds []WorkerRoundFact) []SettledWorkerRound {
	if len(rounds) == 0 {
		return nil
	}
	type tracked struct {
		fact         WorkerRoundFact
		hasUnsettled bool
	}
	byWorker := make(map[string]*tracked)
	var order []string
	for _, r := range rounds {
		workerRecordID := strings.TrimSpace(r.WorkerRecordID)
		jobID := strings.TrimSpace(r.JobID)
		key := workerRecordID
		if key == "" {
			key = jobID
		}
		if key == "" {
			continue
		}
		unsettled := roundIsUnsettled(r)
		prev, exists := byWorker[key]
		if !exists {
			order = append(order, key)
			byWorker[key] = &tracked{fact: r, hasUnsettled: unsettled}
			continue
		}
		if unsettled {
			prev.hasUnsettled = true
		}
		if r.Round > prev.fact.Round || (r.Round == prev.fact.Round && unsettled && !roundIsUnsettled(prev.fact)) {
			prev.fact = r
		}
	}
	var out []SettledWorkerRound
	for _, key := range order {
		tr := byWorker[key]
		if tr.hasUnsettled {
			continue
		}
		r := tr.fact
		if !isWatchSettledRound(r) {
			continue
		}
		if RoundStanding(r).CarriesOn() {
			continue
		}
		status, _, _, nextRefused, summary := roundOutcomeFacts(r)
		out = append(out, SettledWorkerRound{
			WorkerKey:      key,
			WorkerRecordID: strings.TrimSpace(r.WorkerRecordID),
			WorkerHandle:   strings.TrimSpace(r.WorkerHandle),
			JobID:          strings.TrimSpace(r.JobID),
			Round:          r.Round,
			Status:         status,
			Summary:        summary,
			NextRefused:    nextRefused,
		})
	}
	return out
}

func isWatchSettledRound(r WorkerRoundFact) bool {
	switch r.JobStatus {
	case api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled:
	default:
		return false
	}
	if strings.TrimSpace(r.WorkerRecordID) != "" {
		return r.Settled
	}
	return true
}

func roundOutcomeFacts(r WorkerRoundFact) (
	status api.WorkerSummaryStatus,
	legStatus string,
	nextRound int,
	nextRefused api.WorkerRoundNextRefused,
	summary string,
) {
	nextRound = r.NextRound
	nextRefused = r.NextRefused
	if r.Result != nil {
		if nextRound == 0 && r.Result.NextRound > 0 {
			nextRound = r.Result.NextRound
		}
		if nextRefused == "" && r.Result.NextRefused != "" {
			nextRefused = r.Result.NextRefused
		}
		summary = strings.TrimSpace(r.Result.Summary)
		status = api.WorkerSummaryStatus(strings.TrimSpace(r.Result.Status))
		if r.Result.CompletionReport != nil {
			legStatus = strings.ToLower(strings.TrimSpace(r.Result.CompletionReport.LegStatus))
		}
		if status == "" && legStatus != "" {
			status = api.WorkerSummaryStatus(workercloseout.StateFromLegStatus(legStatus))
		}
	}
	switch r.JobStatus {
	case api.WorkerStatusFailed:
		status = api.WorkerSummaryStatusFailed
	case api.WorkerStatusCanceled:
		status = api.WorkerSummaryStatusCanceled
	case api.WorkerStatusComplete:
		if status == "" {
			status = api.WorkerSummaryStatusComplete
		}
	case api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusWaiting, api.WorkerStatusHeld:
	}
	return status, legStatus, nextRound, nextRefused, summary
}
