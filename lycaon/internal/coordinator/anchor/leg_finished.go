package anchor

import (
	"cmp"
	"strings"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

// LegFinishedFacts are what a finished workflow leg's notice reports. A notice
// for a leg with no result to report leaves the result facts zero.
type LegFinishedFacts struct {
	LegID       string
	CompletedAt time.Time
	// Finished reports whether the leg's assignment is complete.
	Finished bool
	Round    int
	JobID    string
	// ResultHandle names the result to the coordinator; empty when it has none.
	ResultHandle string
	// LegStatus is one of api.WorkerLegOutcomes.
	LegStatus string
	// NextRound is the round that followed the result; zero when none did.
	NextRound int
	// NextRefused is why a next round called for was not admitted.
	NextRefused api.WorkerRoundNextRefused
}

// Envelope carries every fact the leg notice's catalog entry requires.
func (f LegFinishedFacts) Envelope() Envelope {
	var env Envelope
	if !f.CompletedAt.IsZero() {
		completedAt := f.CompletedAt
		env.CompletedAt = &completedAt
	}
	env.Vars = map[string]any{
		"leg_finished": f.Finished,
		"leg_status":   strings.TrimSpace(f.LegStatus),
		"next_round":   f.NextRound,
		"next_refused": string(f.NextRefused),
	}
	if id := strings.TrimSpace(f.LegID); id != "" {
		env.Vars["leg_id"] = id
	}
	if f.Round > 0 {
		env.Vars["round"] = f.Round
	}
	handle := strings.TrimSpace(f.ResultHandle)
	if handle != "" {
		env.Vars["result_handle"] = handle
	}
	if id := cmp.Or(handle, strings.TrimSpace(f.JobID)); id != "" {
		env.Vars["result_id"] = id
	}
	return env
}
