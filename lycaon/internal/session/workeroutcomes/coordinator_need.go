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
	WorkerKey           string
	WorkerRecordID      string
	WorkerHandle        string
	JobID               string
	Round               int
	Status              api.WorkerSummaryStatus
	LegStatus           string
	NextRound           int
	NextRefused         api.WorkerRoundNextRefused
	HasUnsettledRound   bool
	Closed              bool
	HasOpenChanges      bool
	OpenChangeJobIDs    []string
	AssignmentComplete  bool
	NeedsCoordinator    bool
	StoppedWithWorkLeft bool
}

// AssignmentComplete is the single predicate for whether a settled round
// completes the worker's assignment: latest round settled complete (not failed,
// canceled, or host-ended) with verdict complete and no next round following it.
func AssignmentComplete(
	jobStatus api.WorkerStatus,
	summaryStatus api.WorkerSummaryStatus,
	legStatus string,
	hostEnded bool,
	nextRound int,
	nextRefused api.WorkerRoundNextRefused,
) bool {
	if nextRound > 0 && strings.TrimSpace(string(nextRefused)) == "" {
		return false
	}
	if jobStatus != "" && jobStatus != api.WorkerStatusComplete {
		return false
	}
	if hostEnded {
		return false
	}
	switch summaryStatus {
	case api.WorkerSummaryStatusFailed,
		api.WorkerSummaryStatusCanceled,
		api.WorkerSummaryStatusNeedsDecision,
		api.WorkerSummaryStatusHeld,
		api.WorkerSummaryStatusPartial:
		return false
	case api.WorkerSummaryStatusComplete, api.WorkerSummaryStatusOpen:
	}
	leg := strings.ToLower(strings.TrimSpace(legStatus))
	if leg != "" {
		return leg == "complete"
	}
	return summaryStatus == api.WorkerSummaryStatusComplete ||
		summaryStatus == api.WorkerSummaryStatusOpen ||
		(summaryStatus == "" && jobStatus == api.WorkerStatusComplete)
}

// WorkerNeedsCoordinator evaluates the host table for one settled worker
// result:
//   - complete -> no
//   - partial with next_round -> no
//   - partial with next_refused (or no next_round) -> yes
//   - blocked with next_round -> no while that round runs
//   - blocked with no next_round -> yes
//   - failed or host-ended -> yes until instructed, closed, or dealt with
//   - canceled by a stop -> no
func WorkerNeedsCoordinator(
	status api.WorkerSummaryStatus,
	legStatus string,
	nextRound int,
	nextRefused api.WorkerRoundNextRefused,
) bool {
	leg := strings.ToLower(strings.TrimSpace(legStatus))
	refused := strings.TrimSpace(string(nextRefused))
	switch status {
	case api.WorkerSummaryStatusCanceled:
		return false
	case api.WorkerSummaryStatusFailed:
		return true
	case api.WorkerSummaryStatusComplete, api.WorkerSummaryStatusOpen:
		if leg == "blocked" || leg == "partial" {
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

func isHostEndedResult(res *api.WorkerResult) bool {
	if res == nil || res.Provenance == "" {
		return false
	}
	return res.Provenance != api.WorkerResultProvenanceCompleteLeg &&
		res.Provenance != api.WorkerResultProvenanceStopped &&
		res.Provenance != api.WorkerResultProvenanceCancelCompleteLeg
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
// assignment completion, and stopped-with-work-left state directly from worker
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
		hostEnded := isHostEndedResult(r.Result)
		hasUnsettled := g.hasUnsettled || (nextRound > 0 && strings.TrimSpace(string(nextRefused)) == "")
		dealtWith := r.Accounted || strings.TrimSpace(r.ChangeState) != ""

		assignmentComplete := false
		needsCoordinator := false
		stoppedWithWorkLeft := false
		if !hasUnsettled && isWatchSettledRound(r) {
			assignmentComplete = AssignmentComplete(r.JobStatus, status, legStatus, hostEnded, nextRound, nextRefused)
			if !g.closed {
				stoppedWithWorkLeft = !assignmentComplete
				if !dealtWith {
					switch {
					case r.JobStatus == api.WorkerStatusCanceled || status == api.WorkerSummaryStatusCanceled:
						needsCoordinator = false
					case r.JobStatus == api.WorkerStatusFailed || status == api.WorkerSummaryStatusFailed || hostEnded:
						needsCoordinator = true
					default:
						needsCoordinator = WorkerNeedsCoordinator(status, legStatus, nextRound, nextRefused)
					}
				}
			}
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
			AssignmentComplete:  assignmentComplete,
			NeedsCoordinator:    needsCoordinator,
			StoppedWithWorkLeft: stoppedWithWorkLeft,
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

// TaskResultWakesCoordinator reports whether a settled worker job should wake
// its coordinator: true when the worker needs the coordinator by the host
// table, when the assignment completed, or when the worker is asking for a
// decision. A continuing round (next_round without refusal) or a canceled stop
// returns false.
func TaskResultWakesCoordinator(task *api.WorkerTask) bool {
	if task == nil {
		return true
	}
	if task.Status == api.WorkerStatusCanceled {
		return false
	}
	if task.Status == api.WorkerStatusFailed {
		return true
	}
	var status api.WorkerSummaryStatus
	legStatus := ""
	nextRound := 0
	var nextRefused api.WorkerRoundNextRefused
	hostEnded := false
	if task.Result != nil {
		status = api.WorkerSummaryStatus(strings.TrimSpace(task.Result.Status))
		nextRound = task.Result.NextRound
		nextRefused = task.Result.NextRefused
		hostEnded = isHostEndedResult(task.Result)
		if task.Result.CompletionReport != nil {
			legStatus = strings.ToLower(strings.TrimSpace(task.Result.CompletionReport.LegStatus))
		}
		if status == "" && legStatus != "" {
			status = api.WorkerSummaryStatus(workercloseout.StateFromLegStatus(legStatus))
		}
	}
	return resultWakesCoordinator(task.Status, status, legStatus, hostEnded, nextRound, nextRefused)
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
	return resultWakesCoordinator("", status, legStatus, false, in.NextRound, in.NextRefused)
}

// SummaryInputAssignmentComplete reports whether this settled result completes
// the worker's assignment using the single AssignmentComplete predicate.
func SummaryInputAssignmentComplete(in SummaryInput, projectedStatus string) bool {
	status := api.WorkerSummaryStatus(strings.TrimSpace(projectedStatus))
	if status == "" {
		status = api.WorkerSummaryStatus(strings.TrimSpace(in.Status))
	}
	legStatus := strings.ToLower(strings.TrimSpace(in.Report.LegStatus))
	return AssignmentComplete("", status, legStatus, false, in.NextRound, in.NextRefused)
}

// SummaryInputWatchTerminal reports whether a settled result satisfies a
// next_worker_done watch: true whenever no next round follows it (including
// complete, blocked, refused, failed, and canceled/stopped).
func SummaryInputWatchTerminal(in SummaryInput, projectedStatus string) bool {
	if in.NextRound > 0 && strings.TrimSpace(string(in.NextRefused)) == "" {
		return false
	}
	status := api.WorkerSummaryStatus(strings.TrimSpace(projectedStatus))
	if status == "" {
		status = api.WorkerSummaryStatus(strings.TrimSpace(in.Status))
	}
	if status == api.WorkerSummaryStatusCanceled {
		return true
	}
	return SummaryInputWakesCoordinator(in, projectedStatus)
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
		status, _, nextRound, nextRefused, summary := roundOutcomeFacts(r)
		if nextRound > 0 && strings.TrimSpace(string(nextRefused)) == "" {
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

func resultWakesCoordinator(
	jobStatus api.WorkerStatus,
	status api.WorkerSummaryStatus,
	legStatus string,
	hostEnded bool,
	nextRound int,
	nextRefused api.WorkerRoundNextRefused,
) bool {
	if status == api.WorkerSummaryStatusNeedsDecision || status == api.WorkerSummaryStatusHeld {
		return true
	}
	if status == api.WorkerSummaryStatusCanceled || jobStatus == api.WorkerStatusCanceled {
		return false
	}
	if nextRound > 0 && strings.TrimSpace(string(nextRefused)) == "" {
		return false
	}
	if AssignmentComplete(jobStatus, status, legStatus, hostEnded, nextRound, nextRefused) {
		return true
	}
	if jobStatus == api.WorkerStatusFailed || status == api.WorkerSummaryStatusFailed || hostEnded {
		return true
	}
	if status == "" {
		return true
	}
	return WorkerNeedsCoordinator(status, legStatus, nextRound, nextRefused)
}
