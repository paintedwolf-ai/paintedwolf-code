package workeroutcomes

import (
	"strings"

	"github.com/lycaon/lycaon/internal/session/workercloseout"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerCoordinatorNeed is the per-worker derivation of whether a worker's
// latest settled result requires the coordinator's attention.
type WorkerCoordinatorNeed struct {
	WorkerKey        string
	WorkerRecordID   string
	JobID            string
	Round            int
	Status           api.WorkerSummaryStatus
	LegStatus        string
	NextRound        int
	NextRefused      api.WorkerRoundNextRefused
	NeedsCoordinator bool
}

// WorkerNeedsCoordinator evaluates the host table for one settled worker
// result:
//   - complete -> no
//   - partial with next_round -> no
//   - partial with next_refused (or no next_round) -> yes
//   - blocked with next_round -> no while that round runs
//   - blocked with no next_round -> yes
//   - failed, canceled, or host-ended -> yes until instructed or closed
func WorkerNeedsCoordinator(
	status api.WorkerSummaryStatus,
	legStatus string,
	nextRound int,
	nextRefused api.WorkerRoundNextRefused,
) bool {
	leg := strings.ToLower(strings.TrimSpace(legStatus))
	refused := strings.TrimSpace(string(nextRefused))
	switch status {
	case api.WorkerSummaryStatusFailed, api.WorkerSummaryStatusCanceled:
		return true
	case api.WorkerSummaryStatusComplete:
		if leg == "blocked" {
			return nextRound <= 0 || refused != ""
		}
		if leg == "partial" {
			return nextRound <= 0 || refused != ""
		}
		return false
	case api.WorkerSummaryStatusPartial:
		if refused != "" {
			return true
		}
		return nextRound <= 0
	default:
		return false
	}
}

// isSettledSummaryStatus reports whether a worker summary status represents a
// settled result rather than an open/resumable state.
func isSettledSummaryStatus(status api.WorkerSummaryStatus) bool {
	switch status {
	case api.WorkerSummaryStatusComplete,
		api.WorkerSummaryStatusPartial,
		api.WorkerSummaryStatusFailed,
		api.WorkerSummaryStatusCanceled:
		return true
	default:
		return false
	}
}

// LatestWorkerOutcomesSince derives, per worker, the latest settled result in
// history[sinceIdx:] ordered by round (never arrival order) and whether that
// worker needs the coordinator.
func LatestWorkerOutcomesSince(history []api.Message, sinceIdx int) []WorkerCoordinatorNeed {
	if sinceIdx < 0 {
		sinceIdx = 0
	}
	if sinceIdx >= len(history) {
		return nil
	}
	type tracked struct {
		outcome WorkerCoordinatorNeed
		index   int
	}
	byWorker := make(map[string]tracked)
	var order []string
	for i := sinceIdx; i < len(history); i++ {
		meta := history[i].WorkerSummary
		if meta == nil || !isSettledSummaryStatus(meta.Status) {
			continue
		}
		workerRecordID := strings.TrimSpace(meta.WorkerRecordID)
		jobID := strings.TrimSpace(meta.WorkerID)
		key := workerRecordID
		if key == "" {
			key = jobID
		}
		if key == "" {
			continue
		}
		nextRound := meta.NextRound
		nextRefused := meta.NextRefused
		legStatus := ""
		if env, ok := ParseMessageWorkerEnvelope(history[i]); ok {
			legStatus = strings.ToLower(strings.TrimSpace(env.Report.LegStatus))
			if nextRound == 0 && env.NextRound > 0 {
				nextRound = env.NextRound
			}
			if nextRefused == "" && strings.TrimSpace(env.NextRefused) != "" {
				nextRefused = api.WorkerRoundNextRefused(strings.TrimSpace(env.NextRefused))
			}
		}
		candidate := WorkerCoordinatorNeed{
			WorkerKey:        key,
			WorkerRecordID:   workerRecordID,
			JobID:            jobID,
			Round:            meta.Round,
			Status:           meta.Status,
			LegStatus:        legStatus,
			NextRound:        nextRound,
			NextRefused:      nextRefused,
			NeedsCoordinator: WorkerNeedsCoordinator(meta.Status, legStatus, nextRound, nextRefused),
		}
		prev, exists := byWorker[key]
		if !exists {
			order = append(order, key)
			byWorker[key] = tracked{outcome: candidate, index: i}
			continue
		}
		// Order by round; break ties by later transcript position.
		if candidate.Round > prev.outcome.Round || (candidate.Round == prev.outcome.Round && i >= prev.index) {
			byWorker[key] = tracked{outcome: candidate, index: i}
		}
	}
	out := make([]WorkerCoordinatorNeed, 0, len(order))
	for _, key := range order {
		out = append(out, byWorker[key].outcome)
	}
	return out
}

// WorkersNeedingCoordinator returns the per-worker outcomes in history[sinceIdx:]
// whose latest settled result needs the coordinator.
func WorkersNeedingCoordinator(history []api.Message, sinceIdx int) []WorkerCoordinatorNeed {
	all := LatestWorkerOutcomesSince(history, sinceIdx)
	var needing []WorkerCoordinatorNeed
	for _, w := range all {
		if w.NeedsCoordinator {
			needing = append(needing, w)
		}
	}
	return needing
}

// TaskResultWakesCoordinator reports whether a settled worker job should wake
// its coordinator: true when the worker needs the coordinator by the host
// table, when the assignment completed, or when the worker is asking for a
// decision. A continuing part with next_round returns false.
func TaskResultWakesCoordinator(task *api.WorkerTask) bool {
	if task == nil {
		return true
	}
	if task.Status == api.WorkerStatusFailed || task.Status == api.WorkerStatusCanceled {
		return true
	}
	var status api.WorkerSummaryStatus
	legStatus := ""
	nextRound := 0
	var nextRefused api.WorkerRoundNextRefused
	if task.Result != nil {
		status = api.WorkerSummaryStatus(strings.TrimSpace(task.Result.Status))
		nextRound = task.Result.NextRound
		nextRefused = task.Result.NextRefused
		if task.Result.CompletionReport != nil {
			legStatus = strings.ToLower(strings.TrimSpace(task.Result.CompletionReport.LegStatus))
		}
		if status == "" && legStatus != "" {
			status = api.WorkerSummaryStatus(workercloseout.StateFromLegStatus(legStatus))
		}
	}
	if status == "" {
		if nextRound > 0 && nextRefused == "" {
			return false
		}
		return true
	}
	return resultWakesCoordinator(status, legStatus, nextRound, nextRefused)
}

// SummaryInputWakesCoordinator applies the same wake decision to a projected
// worker outcome.
func SummaryInputWakesCoordinator(in SummaryInput, projectedStatus string) bool {
	status := api.WorkerSummaryStatus(strings.TrimSpace(projectedStatus))
	if status == "" {
		status = api.WorkerSummaryStatus(strings.TrimSpace(in.Status))
	}
	legStatus := strings.ToLower(strings.TrimSpace(in.Report.LegStatus))
	if status == "" && legStatus != "" {
		status = api.WorkerSummaryStatus(workercloseout.StateFromLegStatus(legStatus))
	}
	if status == "" {
		return in.NextRound <= 0 || in.NextRefused != ""
	}
	return resultWakesCoordinator(status, legStatus, in.NextRound, in.NextRefused)
}

// SummaryInputAssignmentComplete reports whether this settled result completes
// the worker's assignment.
func SummaryInputAssignmentComplete(in SummaryInput, projectedStatus string) bool {
	status := api.WorkerSummaryStatus(strings.TrimSpace(projectedStatus))
	if status == "" {
		status = api.WorkerSummaryStatus(strings.TrimSpace(in.Status))
	}
	legStatus := strings.ToLower(strings.TrimSpace(in.Report.LegStatus))
	return status == api.WorkerSummaryStatusComplete && (legStatus == "" || legStatus == "complete")
}

// WorkerRoundFact is one round row for a worker in a coordinator session.
type WorkerRoundFact struct {
	WorkerRecordID string
	WorkerHandle   string
	JobID          string
	Round          int
	Settled        bool
	JobStatus      api.WorkerStatus
	Result         *api.WorkerResult
	NextRound      int
	NextRefused    api.WorkerRoundNextRefused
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
// round by ordinal, and returns the workers whose latest round has settled,
// has no round following it, and wakes the coordinator by the host table.
func LatestSettledWorkerRounds(rounds []WorkerRoundFact) []SettledWorkerRound {
	if len(rounds) == 0 {
		return nil
	}
	type tracked struct {
		fact  WorkerRoundFact
		index int
	}
	byWorker := make(map[string]tracked)
	var order []string
	for i, r := range rounds {
		workerRecordID := strings.TrimSpace(r.WorkerRecordID)
		jobID := strings.TrimSpace(r.JobID)
		key := workerRecordID
		if key == "" {
			key = jobID
		}
		if key == "" {
			continue
		}
		prev, exists := byWorker[key]
		if !exists {
			order = append(order, key)
			byWorker[key] = tracked{fact: r, index: i}
			continue
		}
		if r.Round > prev.fact.Round || (r.Round == prev.fact.Round && !r.Settled && prev.fact.Settled) {
			byWorker[key] = tracked{fact: r, index: i}
		}
	}
	var out []SettledWorkerRound
	for _, key := range order {
		r := byWorker[key].fact
		if !isWatchSettledRound(r) {
			continue
		}
		status, legStatus, nextRound, nextRefused, summary := roundOutcomeFacts(r)
		if nextRound > 0 && nextRefused == "" {
			continue
		}
		if !resultWakesCoordinator(status, legStatus, nextRound, nextRefused) {
			continue
		}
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
	if r.JobStatus != api.WorkerStatusComplete && r.JobStatus != api.WorkerStatusFailed {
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
	if r.JobStatus == api.WorkerStatusFailed {
		status = api.WorkerSummaryStatusFailed
	} else if status == "" && r.JobStatus == api.WorkerStatusComplete {
		status = api.WorkerSummaryStatusComplete
	}
	return status, legStatus, nextRound, nextRefused, summary
}

func resultWakesCoordinator(
	status api.WorkerSummaryStatus,
	legStatus string,
	nextRound int,
	nextRefused api.WorkerRoundNextRefused,
) bool {
	if status == api.WorkerSummaryStatusNeedsDecision || status == api.WorkerSummaryStatusHeld {
		return true
	}
	if status == api.WorkerSummaryStatusOpen {
		if nextRound > 0 && nextRefused == "" && (legStatus == "partial" || legStatus == "blocked") {
			return false
		}
		return true
	}
	if status == api.WorkerSummaryStatusComplete && (legStatus == "" || legStatus == "complete") {
		return true
	}
	return WorkerNeedsCoordinator(status, legStatus, nextRound, nextRefused)
}
