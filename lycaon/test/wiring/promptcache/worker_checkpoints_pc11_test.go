package promptcache

import (
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

func pc11FanoutSchedule() []PairedCapturedExchange {
	spec, _ := independentReplayWorkloadSpec("worker_fanout")
	var exchanges []PairedCapturedExchange
	add := func(producer modelcall.SessionProducerKind, session string) {
		exchanges = append(exchanges, PairedCapturedExchange{
			Producer: string(producer), SessionID: session, LogicalID: fmt.Sprintf("call-%d", len(exchanges)+1),
		})
	}
	add(modelcall.ProducerSessionTitle, "coord")
	for turn := 1; turn <= spec.coordCalls; turn++ {
		if turn == spec.fanoutAckStep {
			for i := range spec.workerCalls {
				add(modelcall.ProducerWorker, fmt.Sprintf("worker-%d", i%spec.workerJobsCompleted))
			}
		}
		add(modelcall.ProducerCoordinator, "coord")
	}
	return exchanges
}

func checkPC11WorkerCompletion(t *testing.T, plan pc11ScriptedWorkloadPlan, profile promptcachesim.ResolvedProfile, sched promptcachesim.PriceSchedule) {
	t.Helper()
	reference := func(exchanges []PairedCapturedExchange) []WorkloadStepSpec {
		aligned := alignPC11PlanToCapturedExchanges(plan, exchanges, profile.Model)
		refs, _ := buildPC11ReferenceStepsFromPlan(plan, aligned, profile, sched)
		return refs
	}
	observe := func(exchanges []PairedCapturedExchange, refs []WorkloadStepSpec) []CandidateStepObservation {
		byID := make(map[string]WorkloadStepSpec)
		for _, ref := range refs {
			byID[ref.LogicalID] = ref
		}
		var obs []CandidateStepObservation
		for i, ex := range exchanges {
			ref := byID[ex.LogicalID]
			hits := make(map[string]bool)
			for _, tier := range ref.RequiredTierHits {
				hits[tier] = true
			}
			obs = append(obs, CandidateStepObservation{
				LogicalID: ex.LogicalID, StepIndex: i + 1, AttemptIndex: 1,
				ProducerKind: modelcall.SessionProducerKind(ex.Producer), Model: profile.Model,
				Bins: ref.ReferenceBins, TierHits: hits,
			})
		}
		return obs
	}

	workload := plan.inputs.Workload
	ordered := pc11FanoutSchedule()
	spec, _ := independentReplayWorkloadSpec(workload)
	final := 0
	for i, ex := range ordered {
		if ex.Producer == string(modelcall.ProducerWorker) {
			final = i
		}
	}
	for offset := range spec.workerJobsCompleted {
		calls := slices.Clone(ordered)
		calls[final], calls[final-offset] = calls[final-offset], calls[final]
		t.Run("last_"+calls[final].SessionID, func(t *testing.T) {
			if vs := validatePC11WorkloadOrdering(workload, calls); len(vs) != 0 {
				t.Fatalf("valid interleaving rejected: %+v", vs)
			}
			refs := reference(calls)
			obs := observe(calls, refs)
			if report := EvaluateWorkloadCost(workload, refs, obs); len(report.Violations) != 0 {
				t.Fatalf("at-ceiling work rejected: %+v", report.Violations)
			}

			// A later saving masks the last worker's overrun at closeout.
			obs[final].Bins.Uncached++
			obs[final].Bins.TotalInput++
			obs[final+1].Bins.Uncached--
			obs[final+1].Bins.TotalInput--
			report := EvaluateWorkloadCost(workload, refs, obs)
			if compareCost(report.CandidateTotal, report.ReferenceTotal, false) != 0 {
				t.Fatalf("compensated shift changed total cost: %+v", report.Violations)
			}
			if !report.HasViolation("I10", "step_cost_exceeded") || !report.HasViolation("I18", "cumulative_cost_exceeded") {
				t.Fatalf("worker overrun escaped enforcement: %+v", report.Violations)
			}
			completions := 0
			for _, cp := range report.Checkpoints {
				if cp.Checkpoint == "workers_complete" {
					completions++
					if cp.StepIndex != final+1 || cp.WithinCeiling {
						t.Fatalf("expected breach on worker send %d, got %+v", final+1, cp)
					}
				} else if !cp.WithinCeiling {
					t.Fatalf("unexpected coordinator breach: %+v", cp)
				}
			}
			if completions != 1 {
				t.Fatalf("got %d completion checkpoints", completions)
			}
		})
	}

	for _, kind := range []string{"missing", "extra_turn", "duplicate_attempt"} {
		t.Run(kind, func(t *testing.T) {
			calls := slices.Clone(ordered)
			switch kind {
			case "missing":
				calls = slices.Delete(calls, final, final+1)
			case "extra_turn":
				calls[final].SessionID = calls[final-1].SessionID
			case "duplicate_attempt":
				calls[final].LogicalID = calls[final-1].LogicalID
			}
			refs := reference(calls)
			report := EvaluateWorkloadCost(workload, refs, observe(calls, refs))
			if kind == "duplicate_attempt" && !report.HasViolation("I18", "duplicate_attempt_identity") {
				t.Fatalf("repeated attempt identity accepted: %+v", report.Violations)
			}
			if !report.HasViolation("I18", "missing_expected_call") {
				t.Fatalf("incomplete worker session accepted: %+v", report.Violations)
			}
			for _, cp := range report.Checkpoints {
				if cp.Checkpoint == "workers_complete" {
					t.Fatalf("incomplete work reached checkpoint: %+v", cp)
				}
			}
		})
	}
}
