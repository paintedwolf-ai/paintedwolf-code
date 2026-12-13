package promptcache

import (
	"math/big"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/pricing"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

func mustSyntheticTariff(t *testing.T) promptcachesim.PriceSchedule {
	t.Helper()
	sched, err := promptcachesim.SyntheticTariff("pc10-synthetic", "0.05", "1.25", "2")
	testutil.FailErr(t, "build synthetic tariff", err)
	return sched
}

func TestPC10CalibrationExamplesAndRefreshEconomics(t *testing.T) {
	sched := mustSyntheticTariff(t)

	// Architecture calibration: 20,000 standing + 100,000 history.
	warmResume := promptcachesim.BillingBins{
		TotalInput: 120000,
		Read:       120000,
	}
	warmCost, err := promptcachesim.ComputeCost(warmResume, sched)
	testutil.FailErr(t, "warm resume cost", err)
	if warmCost.BaseEquivalent.Cmp(big.NewRat(6000, 1)) != 0 {
		t.Fatalf("warm resume = %s want 6000", warmCost.BaseEquivalent.RatString())
	}

	// History expired (standing still warm at 20,000 read, history rewritten at 5m = 1.25x).
	coldHistoryResume := promptcachesim.BillingBins{
		TotalInput: 120000,
		Read:       20000,
		WriteByTTL: map[time.Duration]int{5 * time.Minute: 100000},
	}
	coldCost, err := promptcachesim.ComputeCost(coldHistoryResume, sched)
	testutil.FailErr(t, "cold history resume cost", err)
	if coldCost.BaseEquivalent.Cmp(big.NewRat(126000, 1)) != 0 {
		t.Fatalf("cold history resume = %s want 126000", coldCost.BaseEquivalent.RatString())
	}

	// Two confirmed refresh hits + warm resume = 18,000, saving 108,000 base units (I17).
	econ, err := CompareRefreshVsNoRefresh(
		[]promptcachesim.BillingBins{warmResume, warmResume, warmResume},
		[]promptcachesim.BillingBins{coldHistoryResume},
		sched,
	)
	testutil.FailErr(t, "compare refresh economics", err)
	if !econ.StrictlyFavorable {
		t.Fatalf("expected refresh to be strictly favorable, got %+v", econ)
	}
	if econ.RefreshPlusResumeCost.BaseEquivalent.Cmp(big.NewRat(18000, 1)) != 0 {
		t.Fatalf("refresh+resume = %s want 18000", econ.RefreshPlusResumeCost.BaseEquivalent.RatString())
	}
	if econ.Savings.Cmp(big.NewRat(108000, 1)) != 0 {
		t.Fatalf("savings = %s want 108000", econ.Savings.RatString())
	}

	// Multi-route pricing: different base input prices combine in USD before summing.
	cheapIn := 0.001
	cheapRead := 0.0001
	expensiveIn := 0.015
	expensiveRead := 0.0015
	cheapSched := promptcachesim.PriceScheduleFromRate("cheap", pricing.Rate{
		InputPer1K:     &cheapIn,
		CacheReadPer1K: &cheapRead,
		Currency:       "USD",
	}, 10000)
	expSched := promptcachesim.PriceScheduleFromRate("expensive", pricing.Rate{
		InputPer1K:     &expensiveIn,
		CacheReadPer1K: &expensiveRead,
		Currency:       "USD",
	}, 10000)
	ref := []WorkloadStepSpec{
		{
			StepIndex:                             1,
			ProducerKind:                          modelcall.ProducerCoordinator,
			Route:                                 "anthropic",
			Model:                                 "claude-opus",
			ReferenceBins:                         promptcachesim.BillingBins{TotalInput: 10000, Uncached: 10000},
			PriceSchedule:                         expSched,
			MaxUncachedTokens:                     10000,
			SessionUsableInput:                    196608,
			ProviderUsableInputAfterOutputReserve: 196608,
		},
		{
			StepIndex:                             2,
			ProducerKind:                          modelcall.ProducerSessionTitle,
			Route:                                 "openai",
			Model:                                 "gpt-mini",
			ReferenceBins:                         promptcachesim.BillingBins{TotalInput: 1000, Uncached: 1000},
			PriceSchedule:                         cheapSched,
			MaxUncachedTokens:                     1000,
			SessionUsableInput:                    32000,
			ProviderUsableInputAfterOutputReserve: 32000,
		},
	}
	cand := []CandidateStepObservation{
		{
			StepIndex:             1,
			CallID:                "c1",
			ProducerKind:          modelcall.ProducerCoordinator,
			Route:                 "anthropic",
			Model:                 "claude-opus",
			Bins:                  promptcachesim.BillingBins{TotalInput: 10000, Uncached: 10000},
			PriceSchedule:         expSched,
			SerializedInputTokens: 10000,
		},
		{
			StepIndex:             2,
			CallID:                "c2",
			ProducerKind:          modelcall.ProducerSessionTitle,
			Route:                 "openai",
			Model:                 "gpt-mini",
			Bins:                  promptcachesim.BillingBins{TotalInput: 1000, Uncached: 1000},
			PriceSchedule:         cheapSched,
			SerializedInputTokens: 1000,
		},
	}
	rep := EvaluateWorkloadCost("multi-route", ref, cand)
	if len(rep.Violations) != 0 {
		t.Fatalf("unexpected violations on multi-route baseline: %+v", rep.Violations)
	}
	// 10k * $0.015/1k + 1k * $0.001/1k = $0.151 exact.
	wantUSD := big.NewRat(151, 1000)
	if rep.CandidateTotal.USD == nil || rep.CandidateTotal.USD.Cmp(wantUSD) != 0 {
		t.Fatalf("multi-route USD = %v want 151/1000", rep.CandidateTotal.USD)
	}

	// Unpriced local route still enforces its I16 size gate without fabricating a priced sum.
	localSched := promptcachesim.UnpricedSchedule("local_unpriced")
	localRep := EvaluateWorkloadCost("local-unpriced", []WorkloadStepSpec{{
		StepIndex:                             1,
		ProducerKind:                          modelcall.ProducerCoordinator,
		ReferenceBins:                         promptcachesim.BillingBins{TotalInput: 4000, Uncached: 4000},
		PriceSchedule:                         localSched,
		MaxUncachedTokens:                     4000,
		SessionUsableInput:                    24576,
		ProviderUsableInputAfterOutputReserve: 24576,
	}}, []CandidateStepObservation{{
		StepIndex:             1,
		CallID:                "local-oversize",
		ProducerKind:          modelcall.ProducerCoordinator,
		Bins:                  promptcachesim.BillingBins{TotalInput: 4000, Uncached: 4000},
		PriceSchedule:         localSched,
		SerializedInputTokens: 25000, // exceeds 24576
	}})
	if !localRep.CandidateTotal.Unpriced {
		t.Fatal("local unpriced route must remain Unpriced=true")
	}
	if !localRep.HasViolation("I16", "request_input_exceeded") {
		t.Fatalf("unpriced local route must still enforce I16 size gate, got %+v", localRep.Violations)
	}
}

func TestPC10FaultInjection300CallsUncachedSurplusFailsI18(t *testing.T) {
	sched := mustSyntheticTariff(t)
	const (
		totalCalls     = 300
		standingTokens = 20000
		historyTokens  = 60000
		baseTailTokens = 500
		injectedTokens = 10000
		windowLimit    = 196608
	)
	ref := make([]WorkloadStepSpec, 0, totalCalls)
	cand := make([]CandidateStepObservation, 0, totalCalls)

	for step := 1; step <= totalCalls; step++ {
		checkpoint := ""
		if step == 100 || step == 200 || step == 300 {
			checkpoint = "call_" + big.NewInt(int64(step)).String()
		}
		refBins := promptcachesim.BillingBins{
			TotalInput: standingTokens + historyTokens + baseTailTokens,
			Read:       standingTokens + historyTokens,
			Uncached:   baseTailTokens,
		}
		// Unchanged prefix (all 80,000 cached tokens hit), legal per-call total
		// (90,500 << 196,608), but +10,000 unnecessary uncached tokens every call.
		candBins := promptcachesim.BillingBins{
			TotalInput: standingTokens + historyTokens + baseTailTokens + injectedTokens,
			Read:       standingTokens + historyTokens,
			Uncached:   baseTailTokens + injectedTokens,
		}
		ref = append(ref, WorkloadStepSpec{
			StepIndex:                             step,
			Checkpoint:                            checkpoint,
			ProducerKind:                          modelcall.ProducerCoordinator,
			Route:                                 "anthropic",
			Model:                                 "claude-sonnet-4-6",
			ReferenceBins:                         refBins,
			PriceSchedule:                         sched,
			MaxUncachedTokens:                     baseTailTokens,
			MinReadFloor:                          standingTokens + historyTokens,
			EligibleStandingDemand:                standingTokens,
			EligibleHistoryDemand:                 historyTokens,
			RequiredTierHits:                      []string{"standing", "history"},
			SessionUsableInput:                    windowLimit,
			ProviderUsableInputAfterOutputReserve: windowLimit,
		})
		cand = append(cand, CandidateStepObservation{
			StepIndex:             step,
			CallID:                "coord-" + big.NewInt(int64(step)).String(),
			ProducerKind:          modelcall.ProducerCoordinator,
			Route:                 "anthropic",
			Model:                 "claude-sonnet-4-6",
			Bins:                  candBins,
			PriceSchedule:         sched,
			TierHits:              map[string]bool{"standing": true, "history": true},
			SerializedInputTokens: candBins.TotalInput,
		})
	}

	report := EvaluateWorkloadCost("implementation_long_131k_auto", ref, cand)

	// Every call is legal per-call (no I16 failure) and every cache read hits (no I12 failure).
	if report.HasViolation("I16", "") {
		t.Fatalf("unexpected I16 violation on legal per-call totals: %+v", report.Violations)
	}
	if report.HasViolation("I12", "") {
		t.Fatalf("unexpected I12 violation when every cache read hits: %+v", report.Violations)
	}
	// Exact delta = 300 * 10,000 = 3,000,000 base units.
	delta := new(big.Rat).Sub(report.CandidateTotal.BaseEquivalent, report.ReferenceTotal.BaseEquivalent)
	if delta.Cmp(big.NewRat(3_000_000, 1)) != 0 {
		t.Fatalf("cumulative delta = %s want 3000000 base units", delta.RatString())
	}
	if !report.HasViolation("I18", "cumulative_cost_exceeded") {
		t.Fatalf("I18 must fail on 300x10000 uncached surplus, violations=%+v", report.Violations)
	}
	if !report.HasViolation("I10", "uncached_surplus") {
		t.Fatalf("I10 uncached_surplus must also pinpoint the per-step injection, violations=%+v", report.Violations)
	}
}

func TestPC10FaultInjectionUnnecessaryAuxiliaryCall(t *testing.T) {
	sched := mustSyntheticTariff(t)
	ref := []WorkloadStepSpec{
		{
			StepIndex:                             1,
			Checkpoint:                            "turn_1",
			ProducerKind:                          modelcall.ProducerCoordinator,
			ReferenceBins:                         promptcachesim.BillingBins{TotalInput: 10000, Read: 8000, Uncached: 2000},
			PriceSchedule:                         sched,
			MaxUncachedTokens:                     2000,
			MinReadFloor:                          8000,
			EligibleStandingDemand:                8000,
			RequiredTierHits:                      []string{"standing"},
			SessionUsableInput:                    196608,
			ProviderUsableInputAfterOutputReserve: 196608,
		},
		{
			StepIndex:                             2,
			Checkpoint:                            "title_done",
			ProducerKind:                          modelcall.ProducerSessionTitle,
			ReferenceBins:                         promptcachesim.BillingBins{TotalInput: 800, Uncached: 800},
			PriceSchedule:                         sched,
			MaxUncachedTokens:                     800,
			SessionUsableInput:                    32000,
			ProviderUsableInputAfterOutputReserve: 32000,
		},
	}
	// Coordinator underspends slightly (uncached 1500 < 2000), yet an extra
	// unauthorized ProducerCurate auxiliary call is injected: must still fail!
	cand := []CandidateStepObservation{
		{
			StepIndex:             1,
			CallID:                "coord-1",
			ProducerKind:          modelcall.ProducerCoordinator,
			Bins:                  promptcachesim.BillingBins{TotalInput: 9500, Read: 8000, Uncached: 1500},
			PriceSchedule:         sched,
			TierHits:              map[string]bool{"standing": true},
			SerializedInputTokens: 9500,
		},
		{
			StepIndex:             2,
			CallID:                "title-1",
			ProducerKind:          modelcall.ProducerSessionTitle,
			Bins:                  promptcachesim.BillingBins{TotalInput: 800, Uncached: 800},
			PriceSchedule:         sched,
			SerializedInputTokens: 800,
		},
		{
			StepIndex:             3,
			CallID:                "curate-unplanned",
			ProducerKind:          modelcall.ProducerCurate,
			Bins:                  promptcachesim.BillingBins{TotalInput: 400, Uncached: 400},
			PriceSchedule:         sched,
			SerializedInputTokens: 400,
		},
	}

	report := EvaluateWorkloadCost("review_short_131k_auto", ref, cand)
	if !report.HasViolation("I18", "extra_auxiliary_call") {
		t.Fatalf("expected extra_auxiliary_call violation even when coordinator underspends, got %+v", report.Violations)
	}
	foundCurate := false
	for _, v := range report.Violations {
		if v.Cause == "extra_auxiliary_call" && v.ProducerKind == modelcall.ProducerCurate && v.StepIndex == 3 {
			foundCurate = true
		}
	}
	if !foundCurate {
		t.Fatalf("extra_auxiliary_call did not identify ProducerCurate at step 3: %+v", report.Violations)
	}
}

func TestPC10FaultInjectionMispriced1hWrite(t *testing.T) {
	sched := mustSyntheticTariff(t)
	ref := []WorkloadStepSpec{
		{
			StepIndex:                             1,
			Checkpoint:                            "append_1",
			ProducerKind:                          modelcall.ProducerCoordinator,
			ReferenceBins:                         promptcachesim.BillingBins{TotalInput: 30000, Read: 20000, WriteByTTL: map[time.Duration]int{5 * time.Minute: 9500}, Uncached: 500},
			PriceSchedule:                         sched,
			MaxUncachedTokens:                     500,
			MaxWriteByTTL:                         map[time.Duration]int{5 * time.Minute: 9500},
			MinReadFloor:                          20000,
			EligibleStandingDemand:                20000,
			RequiredTierHits:                      []string{"standing"},
			EligibleNewContentUnits:               9500,
			SessionUsableInput:                    196608,
			ProviderUsableInputAfterOutputReserve: 196608,
		},
	}
	// Candidate writes the 9,500 history tokens at 1h (2x) instead of 5m (1.25x).
	cand := []CandidateStepObservation{
		{
			StepIndex:                   1,
			CallID:                      "coord-mispriced-1h",
			ProducerKind:                modelcall.ProducerCoordinator,
			Bins:                        promptcachesim.BillingBins{TotalInput: 30000, Read: 20000, WriteByTTL: map[time.Duration]int{time.Hour: 9500}, Uncached: 500},
			PriceSchedule:               sched,
			TierHits:                    map[string]bool{"standing": true},
			WrittenEligibleContentUnits: 9500,
			SerializedInputTokens:       30000,
		},
	}

	report := EvaluateWorkloadCost("mispriced_1h_write", ref, cand)
	if !report.HasViolation("I10", "write_ttl_mismatch") {
		t.Fatalf("expected write_ttl_mismatch for unexpected 1h write, got %+v", report.Violations)
	}
	if !report.HasViolation("I10", "step_cost_exceeded") {
		t.Fatalf("expected step_cost_exceeded for 2x vs 1.25x write cost, got %+v", report.Violations)
	}
	if !report.HasViolation("I18", "cumulative_cost_exceeded") {
		t.Fatalf("expected cumulative_cost_exceeded for mispriced 1h write, got %+v", report.Violations)
	}
	// Physical amplification in content units is still 1.000 (separate from price!).
	if report.HasViolation("I11", "") {
		t.Fatalf("physical amplification is separate from price and should not fire for 1:1 content write: %+v", report.Violations)
	}
}

func TestPC10FaultInjectionOverlappingCausesIndependentlyLocated(t *testing.T) {
	sched := mustSyntheticTariff(t)
	ref := []WorkloadStepSpec{
		{
			StepIndex:                             1,
			Checkpoint:                            "step_1",
			ProducerKind:                          modelcall.ProducerCoordinator,
			ReferenceBins:                         promptcachesim.BillingBins{TotalInput: 100500, Read: 90000, WriteByTTL: map[time.Duration]int{5 * time.Minute: 10000}, Uncached: 500},
			PriceSchedule:                         sched,
			MaxUncachedTokens:                     500,
			MaxWriteByTTL:                         map[time.Duration]int{5 * time.Minute: 10000},
			MinReadFloor:                          90000,
			EligibleStandingDemand:                20000,
			EligibleHistoryDemand:                 70000,
			RequiredTierHits:                      []string{"standing", "history"},
			EligibleNewContentUnits:               10000,
			SessionUsableInput:                    196608,
			ProviderUsableInputAfterOutputReserve: 196608,
		},
		{
			StepIndex:                             2,
			Checkpoint:                            "step_2_helper",
			ProducerKind:                          modelcall.ProducerCompactionInitial,
			ReferenceBins:                         promptcachesim.BillingBins{TotalInput: 4000, Uncached: 4000},
			PriceSchedule:                         sched,
			MaxUncachedTokens:                     4000,
			SessionUsableInput:                    8192,
			ProviderUsableInputAfterOutputReserve: 196608,
			PayloadAllowance:                      7552,
			InstructionAllowance:                  512,
			FramingAllowance:                      128,
		},
	}
	// Inject 5 overlapping causes simultaneously:
	// 1. Step 1: +2000 uncached surplus (I10/uncached_surplus)
	// 2. Step 1: unexpected 1h write (I10/write_ttl_mismatch)
	// 3. Step 1: physical write amplification 15000/10000 = 1.5x (I11/physical_amplification_exceeded)
	// 4. Step 1: missing "history" tier hit even though overall read is 90000 (I12/missing_tier_hit)
	// 5. Step 2: background payload exceeds declared PayloadAllowance (I16/background_allowance_exceeded)
	// 6. Step 3: extra unauthorized auxiliary call (I18/extra_auxiliary_call)
	cand := []CandidateStepObservation{
		{
			StepIndex:                   1,
			CallID:                      "coord-overlap",
			ProducerKind:                modelcall.ProducerCoordinator,
			Bins:                        promptcachesim.BillingBins{TotalInput: 102500, Read: 90000, WriteByTTL: map[time.Duration]int{time.Hour: 10000}, Uncached: 2500},
			PriceSchedule:               sched,
			TierHits:                    map[string]bool{"standing": true, "history": false},
			WrittenEligibleContentUnits: 15000,
			GrammarOverheadUnits:        192,
			SerializedInputTokens:       102500,
		},
		{
			StepIndex:             2,
			CallID:                "compaction-oversized-payload",
			ProducerKind:          modelcall.ProducerCompactionInitial,
			Bins:                  promptcachesim.BillingBins{TotalInput: 4000, Uncached: 4000},
			PriceSchedule:         sched,
			SerializedInputTokens: 8100,
			PayloadTokens:         7800, // exceeds 7552 PayloadAllowance while total < 8192!
			InstructionTokens:     200,
			FramingTokens:         100,
		},
		{
			StepIndex:             3,
			CallID:                "extra-warm-seed",
			ProducerKind:          modelcall.ProducerWarmSeed,
			Bins:                  promptcachesim.BillingBins{TotalInput: 1200, Uncached: 1200},
			PriceSchedule:         sched,
			SerializedInputTokens: 1200,
		},
	}

	report := EvaluateWorkloadCost("overlapping_faults", ref, cand)
	required := []struct {
		inv   string
		cause string
	}{
		{"I10", "uncached_surplus"},
		{"I10", "write_ttl_mismatch"},
		{"I11", "physical_amplification_exceeded"},
		{"I12", "missing_tier_hit"},
		{"I16", "background_allowance_exceeded"},
		{"I18", "extra_auxiliary_call"},
		{"I18", "cumulative_cost_exceeded"},
	}
	for _, req := range required {
		if !report.HasViolation(req.inv, req.cause) {
			t.Errorf("overlapping cause [%s/%s] was masked or missing; violations=%+v", req.inv, req.cause, report.Violations)
		}
	}
	if report.Amplification.GrammarOverhead != 192 {
		t.Fatalf("grammar overhead = %d want 192 reported separately", report.Amplification.GrammarOverhead)
	}
}

func TestPC10FullyModeledCellsIdleRestartRetriesAndReadFloors(t *testing.T) {
	sched := mustSyntheticTariff(t)
	// Models cold start (zero eligible demand), warm append, retry, eligible refresh,
	// idle/restart rebuild priced in total spend, and verifies zero violations on exact match.
	ref := []WorkloadStepSpec{
		{
			StepIndex:                             1,
			Checkpoint:                            "cold_launch",
			ProducerKind:                          modelcall.ProducerCoordinator,
			IsColdBoundary:                        true,
			ReferenceBins:                         promptcachesim.BillingBins{TotalInput: 20500, WriteByTTL: map[time.Duration]int{time.Hour: 20000}, Uncached: 500},
			PriceSchedule:                         sched,
			MaxUncachedTokens:                     500,
			MaxWriteByTTL:                         map[time.Duration]int{time.Hour: 20000},
			SessionUsableInput:                    196608,
			ProviderUsableInputAfterOutputReserve: 196608,
		},
		{
			StepIndex:                             2,
			ProducerKind:                          modelcall.ProducerCoordinator,
			IsRetry:                               true,
			ReferenceBins:                         promptcachesim.BillingBins{TotalInput: 25500, Read: 20000, WriteByTTL: map[time.Duration]int{5 * time.Minute: 5000}, Uncached: 500},
			PriceSchedule:                         sched,
			MaxUncachedTokens:                     500,
			MaxWriteByTTL:                         map[time.Duration]int{5 * time.Minute: 5000},
			MinReadFloor:                          20000,
			EligibleStandingDemand:                20000,
			RequiredTierHits:                      []string{"standing"},
			EligibleNewContentUnits:               5000,
			SessionUsableInput:                    196608,
			ProviderUsableInputAfterOutputReserve: 196608,
		},
		{
			StepIndex:                             3,
			ProducerKind:                          modelcall.ProducerRefresh,
			IsRefresh:                             true,
			ReferenceBins:                         promptcachesim.BillingBins{TotalInput: 25064, Read: 25000, Uncached: 64},
			PriceSchedule:                         sched,
			MaxUncachedTokens:                     64,
			MinReadFloor:                          25000,
			EligibleStandingDemand:                20000,
			EligibleHistoryDemand:                 5000,
			RequiredTierHits:                      []string{"standing", "history"},
			AuthorizedPriorPrefix:                 25000,
			FramingAllowance:                      64,
			SessionUsableInput:                    196608,
			ProviderUsableInputAfterOutputReserve: 196608,
		},
		{
			StepIndex:                             4,
			Checkpoint:                            "restart_rebuild",
			ProducerKind:                          modelcall.ProducerCoordinator,
			IsRestartResume:                       true,
			IsIdleResume:                          true,
			ReferenceBins:                         promptcachesim.BillingBins{TotalInput: 25500, Read: 20000, WriteByTTL: map[time.Duration]int{5 * time.Minute: 5000}, Uncached: 500},
			PriceSchedule:                         sched,
			MaxUncachedTokens:                     500,
			MaxWriteByTTL:                         map[time.Duration]int{5 * time.Minute: 5000},
			MinReadFloor:                          20000,
			EligibleStandingDemand:                20000,
			RequiredTierHits:                      []string{"standing"},
			SessionUsableInput:                    196608,
			ProviderUsableInputAfterOutputReserve: 196608,
		},
	}
	cand := []CandidateStepObservation{
		{
			StepIndex:             1,
			CallID:                "launch",
			ProducerKind:          modelcall.ProducerCoordinator,
			Bins:                  ref[0].ReferenceBins,
			PriceSchedule:         sched,
			SerializedInputTokens: 20500,
		},
		{
			StepIndex:                   2,
			CallID:                      "retry-1",
			ProducerKind:                modelcall.ProducerCoordinator,
			IsRetry:                     true,
			Bins:                        ref[1].ReferenceBins,
			PriceSchedule:               sched,
			TierHits:                    map[string]bool{"standing": true},
			WrittenEligibleContentUnits: 5000,
			SerializedInputTokens:       25500,
		},
		{
			StepIndex:             3,
			CallID:                "refresh-1",
			ProducerKind:          modelcall.ProducerRefresh,
			IsRefresh:             true,
			Bins:                  ref[2].ReferenceBins,
			PriceSchedule:         sched,
			TierHits:              map[string]bool{"standing": true, "history": true},
			SerializedInputTokens: 25064,
			FramingTokens:         64,
			RefreshMaxTokens:      0,
		},
		{
			StepIndex:             4,
			CallID:                "restart-resume",
			ProducerKind:          modelcall.ProducerCoordinator,
			Bins:                  ref[3].ReferenceBins,
			PriceSchedule:         sched,
			TierHits:              map[string]bool{"standing": true},
			SerializedInputTokens: 25500,
		},
	}

	report := EvaluateWorkloadCost("restart_mid_session_131k_auto", ref, cand)
	if len(report.Violations) != 0 {
		t.Fatalf("clean restart/retry/refresh cell reported violations: %+v", report.Violations)
	}
	if report.ReadExpectation.NotApplicable || report.ReadExpectation.ObservedRatio.Cmp(big.NewRat(1, 1)) != 0 {
		t.Fatalf("unexpected read expectation: %+v", report.ReadExpectation)
	}
	if report.Amplification.NotApplicable || report.Amplification.Ratio.Cmp(big.NewRat(1, 1)) != 0 {
		t.Fatalf("unexpected amplification: %+v", report.Amplification)
	}

	// Zero eligible demand reports NotApplicable rather than failing a universal read percentage.
	zeroDemandRep := EvaluateWorkloadCost("cold_only", ref[:1], cand[:1])
	if len(zeroDemandRep.Violations) != 0 {
		t.Fatalf("cold-only launch had unexpected violations: %+v", zeroDemandRep.Violations)
	}
	if !zeroDemandRep.ReadExpectation.NotApplicable {
		t.Fatal("zero eligible demand must report ReadExpectation.NotApplicable=true")
	}
}
