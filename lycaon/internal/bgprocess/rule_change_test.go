package bgprocess

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A stage without an action lease still answers for the rules it runs under.
func TestJobStopsWhenItsStageOutrunsTheRules(t *testing.T) {
	for name, stage := range map[string]ProgramStage{
		"with a boundary":    appliedStage(&recordingLease{}),
		"without a boundary": {Boundary: confine.Boundary{HostExecution: true}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.SweepInterval = time.Millisecond
			r := NewRegistry(cfg, Hooks{})
			var holds atomic.Bool
			holds.Store(true)
			asked := make(chan struct{}, 1)
			stage.RulesHold = func() bool {
				select {
				case asked <- struct{}{}:
				default:
				}
				return holds.Load()
			}
			handle, _ := runningProgram(t, r, ProgramHistory{})
			r.AttachProgramStage(t.Context(), "session", handle, stage)
			<-asked
			if jobs := r.ActiveJobs("session"); len(jobs) != 1 {
				t.Fatalf("jobs = %+v, want the job its rules allow", jobs)
			}
			holds.Store(false)
			_, stopped, err := r.Lifecycle.Wait(t.Context(), "session", handle)
			testutil.FailErr(t, "wait for the job", err)
			output, err := r.Output.ReadRawOutput("session", handle, 0)
			testutil.FailErr(t, "read the job", err)
			if !stopped || output.TerminationReason != string(TerminationRuleChanged) {
				t.Fatalf("stopped = %t, reason = %q", stopped, output.TerminationReason)
			}
		})
	}
}
