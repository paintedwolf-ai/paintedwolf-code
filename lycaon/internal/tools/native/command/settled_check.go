package command

import (
	"encoding/json"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/pkg/api"
)

// ReadSettledCheck reads what a verify call reports of its result once the full
// result goes to a file. The call itself, its background job and a restart all
// settle through it. A program's verdict is stated only where it was recorded;
// its exit code is always there.
func ReadSettledCheck(raw string) scratchexport.SettledCheck {
	check := scratchexport.SettledCheck{Raw: raw, Facts: map[string]any{"tool": "verify"}}
	var program ProgramOutcome
	if json.Unmarshal([]byte(raw), &program) == nil && program.State != "" {
		check.Truncated = program.Truncated
		check.Unfinished = program.State != api.CommandProgramStateCompleted
		check.Facts["state"], check.Facts["exit_code"] = program.State, program.Status
		if program.Outcome != "" {
			check.Facts["verdict"] = program.Outcome
		}
		if program.StopCode != "" {
			check.Facts["stop_code"] = program.StopCode
		}
		if program.Truncated {
			check.Facts["truncated"] = true
		}
		if len(program.BackgroundJobs) > 0 {
			check.Facts["background_jobs"] = program.BackgroundJobs
		}
		return check
	}
	var objective progress.VerificationRecord
	if json.Unmarshal([]byte(raw), &objective) == nil && objective.Decision.Status != "" {
		check.Facts["verdict"] = objective.Decision.Status
		if objective.Decision.Reason != "" {
			check.Facts["reason"] = objective.Decision.Reason
		}
	}
	return check
}
