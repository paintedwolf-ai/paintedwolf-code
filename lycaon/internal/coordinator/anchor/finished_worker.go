package anchor

import (
	"time"

	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// FinishedWorker is what the notice of a finished worker round reports, for a
// workflow leg and for any other worker. Facts about the reader, such as its
// tools and other open work, are not part of it.
type FinishedWorker struct {
	Worker string
	Round  int
	// LegID names the workflow leg the worker ran; empty for other workers.
	LegID string
	// LegStatus is the recorded report status, or the job's status without a report.
	LegStatus string
	// Standing is read in the transaction that reads the rows the notice closes.
	Standing workerstate.ResultStanding
	// NextRound is the round that followed this one; zero when none did.
	NextRound int
	// NextRefused is why a next round called for was not admitted.
	NextRefused api.WorkerRoundNextRefused
	// NextRefusedDetail carries the structured host facts explaining NextRefused.
	NextRefusedDetail workerstate.NextRefusedDetail
	// ResultHandle names the result to the coordinator; empty when there is none.
	ResultHandle string
	Disposition  string
	Acknowledged bool
	// Changed lists some of the changed paths; ChangedOmitted counts the rest.
	Changed        []string
	ChangedOmitted int
	// EarlierRounds are the worker's rounds whose results this notice also reports.
	EarlierRounds []int
	// CompletedAt is rendered as an age, from the envelope.
	CompletedAt *time.Time
}

// Vars are the facts under the names the notice's template reads.
func (f FinishedWorker) Vars() map[string]any {
	vars := map[string]any{
		"worker":          f.Worker,
		"round":           f.Round,
		"leg_id":          f.LegID,
		"leg_status":      f.LegStatus,
		"standing":        string(f.Standing),
		"next_round":      f.NextRound,
		"next_refused":    string(f.NextRefused),
		"result_handle":   f.ResultHandle,
		"disposition":     f.Disposition,
		"acknowledged":    f.Acknowledged,
		"changed":         f.Changed,
		"changed_omitted": f.ChangedOmitted,
		"earlier_rounds":  f.EarlierRounds,
	}
	if f.NextRefused != "" {
		desc := workerstate.DescribeNextRefused(f.NextRefused, f.NextRefusedDetail)
		vars["next_refused_cause"] = desc.Cause
		vars["next_refused_step"] = desc.CoordinatorStep
		vars["next_refused_can_instruct"] = desc.CanInstruct
		vars["next_refused_can_close"] = desc.CanClose
	}
	return vars
}
