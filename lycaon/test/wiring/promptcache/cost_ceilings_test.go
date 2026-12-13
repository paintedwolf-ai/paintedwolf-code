package promptcache

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/pricing"
	"github.com/lycaon/lycaon/internal/session/spendguard"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
	"github.com/lycaon/lycaon/test/wiring"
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
			LogicalID:                             "c1",
			AttemptIndex:                          1,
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
			LogicalID:                             "c2",
			AttemptIndex:                          1,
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
			LogicalID:             "c1",
			AttemptIndex:          1,
			StepIndex:             1,
			CallID:                "c1",
			ProducerKind:          modelcall.ProducerCoordinator,
			Route:                 "anthropic",
			Model:                 "claude-opus",
			Bins:                  promptcachesim.BillingBins{TotalInput: 10000, Uncached: 10000},
			SerializedInputTokens: 10000,
		},
		{
			LogicalID:             "c2",
			AttemptIndex:          1,
			StepIndex:             2,
			CallID:                "c2",
			ProducerKind:          modelcall.ProducerSessionTitle,
			Route:                 "openai",
			Model:                 "gpt-mini",
			Bins:                  promptcachesim.BillingBins{TotalInput: 1000, Uncached: 1000},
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
		LogicalID:                             "local-oversize",
		AttemptIndex:                          1,
		StepIndex:                             1,
		ProducerKind:                          modelcall.ProducerCoordinator,
		Route:                                 "ollama",
		ReferenceBins:                         promptcachesim.BillingBins{TotalInput: 4000, Uncached: 4000},
		PriceSchedule:                         localSched,
		MaxUncachedTokens:                     4000,
		SessionUsableInput:                    24576,
		ProviderUsableInputAfterOutputReserve: 24576,
	}}, []CandidateStepObservation{{
		LogicalID:             "local-oversize",
		AttemptIndex:          1,
		StepIndex:             1,
		CallID:                "local-oversize",
		ProducerKind:          modelcall.ProducerCoordinator,
		Route:                 "ollama",
		Bins:                  promptcachesim.BillingBins{TotalInput: 4000, Uncached: 4000},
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
			checkpoint = fmt.Sprintf("call_%d", step)
		}
		lid := fmt.Sprintf("coord-%03d", step)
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
			LogicalID:                             lid,
			AttemptIndex:                          1,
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
			LogicalID:             lid,
			AttemptIndex:          1,
			StepIndex:             step,
			CallID:                lid,
			ProducerKind:          modelcall.ProducerCoordinator,
			Route:                 "anthropic",
			Model:                 "claude-sonnet-4-6",
			Bins:                  candBins,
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
			LogicalID:                             "coord-1",
			AttemptIndex:                          1,
			StepIndex:                             1,
			Checkpoint:                            "turn_1",
			ProducerKind:                          modelcall.ProducerCoordinator,
			Route:                                 "anthropic",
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
			LogicalID:                             "title-1",
			AttemptIndex:                          1,
			StepIndex:                             2,
			Checkpoint:                            "title_done",
			ProducerKind:                          modelcall.ProducerSessionTitle,
			Route:                                 "anthropic",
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
			LogicalID:             "coord-1",
			AttemptIndex:          1,
			StepIndex:             1,
			CallID:                "coord-1",
			ProducerKind:          modelcall.ProducerCoordinator,
			Route:                 "anthropic",
			Bins:                  promptcachesim.BillingBins{TotalInput: 9500, Read: 8000, Uncached: 1500},
			TierHits:              map[string]bool{"standing": true},
			SerializedInputTokens: 9500,
		},
		{
			LogicalID:             "title-1",
			AttemptIndex:          1,
			StepIndex:             2,
			CallID:                "title-1",
			ProducerKind:          modelcall.ProducerSessionTitle,
			Route:                 "anthropic",
			Bins:                  promptcachesim.BillingBins{TotalInput: 800, Uncached: 800},
			SerializedInputTokens: 800,
		},
		{
			LogicalID:             "curate-unplanned",
			AttemptIndex:          1,
			StepIndex:             3,
			CallID:                "curate-unplanned",
			ProducerKind:          modelcall.ProducerCurate,
			Route:                 "anthropic",
			Bins:                  promptcachesim.BillingBins{TotalInput: 400, Uncached: 400},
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
			LogicalID:                             "coord-append-1",
			AttemptIndex:                          1,
			StepIndex:                             1,
			Checkpoint:                            "append_1",
			ProducerKind:                          modelcall.ProducerCoordinator,
			Route:                                 "anthropic",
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
			LogicalID:                   "coord-append-1",
			AttemptIndex:                1,
			StepIndex:                   1,
			CallID:                      "coord-append-1",
			ProducerKind:                modelcall.ProducerCoordinator,
			Route:                       "anthropic",
			Bins:                        promptcachesim.BillingBins{TotalInput: 30000, Read: 20000, WriteByTTL: map[time.Duration]int{time.Hour: 9500}, Uncached: 500},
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
			LogicalID:                             "coord-overlap",
			AttemptIndex:                          1,
			StepIndex:                             1,
			Checkpoint:                            "step_1",
			ProducerKind:                          modelcall.ProducerCoordinator,
			Route:                                 "anthropic",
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
			LogicalID:                             "compaction-1",
			AttemptIndex:                          1,
			StepIndex:                             2,
			Checkpoint:                            "step_2_helper",
			ProducerKind:                          modelcall.ProducerCompactionInitial,
			Route:                                 "anthropic",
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
	// Inject 6 overlapping causes simultaneously:
	// 1. Step 1: +2000 uncached surplus (I10/uncached_surplus)
	// 2. Step 1: unexpected 1h write (I10/write_ttl_mismatch)
	// 3. Step 1: physical write amplification 15000/10000 = 1.5x (I11/physical_amplification_exceeded)
	// 4. Step 1: missing "history" tier hit even though overall read is 90000 (I12/missing_tier_hit)
	// 5. Step 2: background payload exceeds declared PayloadAllowance (I16/background_allowance_exceeded)
	// 6. Step 3: extra unauthorized auxiliary call (I18/extra_auxiliary_call)
	cand := []CandidateStepObservation{
		{
			LogicalID:                   "coord-overlap",
			AttemptIndex:                1,
			StepIndex:                   1,
			CallID:                      "coord-overlap",
			ProducerKind:                modelcall.ProducerCoordinator,
			Route:                       "anthropic",
			Bins:                        promptcachesim.BillingBins{TotalInput: 102500, Read: 90000, WriteByTTL: map[time.Duration]int{time.Hour: 10000}, Uncached: 2500},
			TierHits:                    map[string]bool{"standing": true, "history": false},
			WrittenEligibleContentUnits: 15000,
			GrammarOverheadUnits:        192,
			SerializedInputTokens:       102500,
		},
		{
			LogicalID:             "compaction-1",
			AttemptIndex:          1,
			StepIndex:             2,
			CallID:                "compaction-1",
			ProducerKind:          modelcall.ProducerCompactionInitial,
			Route:                 "anthropic",
			Bins:                  promptcachesim.BillingBins{TotalInput: 4000, Uncached: 4000},
			SerializedInputTokens: 8100,
			PayloadTokens:         7800, // exceeds 7552 PayloadAllowance while total < 8192!
			InstructionTokens:     200,
			FramingTokens:         100,
		},
		{
			LogicalID:             "extra-warm-seed",
			AttemptIndex:          1,
			StepIndex:             3,
			CallID:                "extra-warm-seed",
			ProducerKind:          modelcall.ProducerWarmSeed,
			Route:                 "anthropic",
			Bins:                  promptcachesim.BillingBins{TotalInput: 1200, Uncached: 1200},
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

func TestPC10StableIdentityParallelWorkersReverseRetriesRouteAndTariffIntegrity(t *testing.T) {
	sched := mustSyntheticTariff(t)
	// 1. Same-step parallel workers + retries arriving in reverse order match cleanly
	//    by stable (LogicalID, AttemptIndex) without conflation or false failures.
	ref := []WorkloadStepSpec{
		{
			LogicalID:                             "worker-a-step5",
			AttemptIndex:                          1,
			StepIndex:                             5,
			ProducerKind:                          modelcall.ProducerWorker,
			Route:                                 "anthropic",
			Model:                                 "claude-sonnet-4-6",
			ReferenceBins:                         promptcachesim.BillingBins{TotalInput: 12000, Read: 10000, Uncached: 2000},
			PriceSchedule:                         sched,
			MaxUncachedTokens:                     2000,
			MinReadFloor:                          10000,
			EligibleStandingDemand:                10000,
			RequiredTierHits:                      []string{"standing"},
			SessionUsableInput:                    196608,
			ProviderUsableInputAfterOutputReserve: 196608,
		},
		{
			LogicalID:                             "worker-b-step5",
			AttemptIndex:                          1,
			StepIndex:                             5,
			ProducerKind:                          modelcall.ProducerWorker,
			Route:                                 "anthropic",
			Model:                                 "claude-sonnet-4-6",
			ReferenceBins:                         promptcachesim.BillingBins{TotalInput: 15000, Read: 14000, Uncached: 1000},
			PriceSchedule:                         sched,
			MaxUncachedTokens:                     1000,
			MinReadFloor:                          14000,
			EligibleStandingDemand:                14000,
			RequiredTierHits:                      []string{"standing"},
			SessionUsableInput:                    196608,
			ProviderUsableInputAfterOutputReserve: 196608,
		},
		{
			LogicalID:                             "worker-b-step5",
			AttemptIndex:                          2,
			StepIndex:                             5,
			IsRetry:                               true,
			ProducerKind:                          modelcall.ProducerWorker,
			Route:                                 "anthropic",
			Model:                                 "claude-sonnet-4-6",
			ReferenceBins:                         promptcachesim.BillingBins{TotalInput: 15000, Read: 14000, Uncached: 1000},
			PriceSchedule:                         sched,
			MaxUncachedTokens:                     1000,
			MinReadFloor:                          14000,
			EligibleStandingDemand:                14000,
			RequiredTierHits:                      []string{"standing"},
			SessionUsableInput:                    196608,
			ProviderUsableInputAfterOutputReserve: 196608,
		},
	}
	// Deliver in reverse order: worker-b attempt 2, worker-b attempt 1, worker-a attempt 1.
	candOutOfOrder := []CandidateStepObservation{
		{
			LogicalID:             "worker-b-step5",
			AttemptIndex:          2,
			StepIndex:             5,
			IsRetry:               true,
			ProducerKind:          modelcall.ProducerWorker,
			Route:                 "anthropic",
			Model:                 "claude-sonnet-4-6",
			Bins:                  ref[2].ReferenceBins,
			TierHits:              map[string]bool{"standing": true},
			SerializedInputTokens: 15000,
		},
		{
			LogicalID:             "worker-b-step5",
			AttemptIndex:          1,
			StepIndex:             5,
			ProducerKind:          modelcall.ProducerWorker,
			Route:                 "anthropic",
			Model:                 "claude-sonnet-4-6",
			Bins:                  ref[1].ReferenceBins,
			TierHits:              map[string]bool{"standing": true},
			SerializedInputTokens: 15000,
		},
		{
			LogicalID:             "worker-a-step5",
			AttemptIndex:          1,
			StepIndex:             5,
			ProducerKind:          modelcall.ProducerWorker,
			Route:                 "anthropic",
			Model:                 "claude-sonnet-4-6",
			Bins:                  ref[0].ReferenceBins,
			TierHits:              map[string]bool{"standing": true},
			SerializedInputTokens: 12000,
		},
	}
	cleanRep := EvaluateWorkloadCost("parallel_reverse_retries", ref, candOutOfOrder)
	if len(cleanRep.Violations) != 0 {
		t.Fatalf("parallel workers + reverse-ordered retries must pass cleanly, got %+v", cleanRep.Violations)
	}

	// 2. Duplicate attempt ID, route substitution, and cheaper candidate tariff tampering must each fail.
	cheaperSched, err := promptcachesim.SyntheticTariff("tampered-cheap", "0.01", "1.0", "1.5")
	testutil.FailErr(t, "build cheaper tampered tariff", err)
	tampered := []CandidateStepObservation{
		{
			LogicalID:             "worker-a-step5",
			AttemptIndex:          1,
			StepIndex:             5,
			ProducerKind:          modelcall.ProducerWorker,
			Route:                 "openai", // substituted route!
			Model:                 "claude-sonnet-4-6",
			Bins:                  ref[0].ReferenceBins,
			ReportedSchedule:      &cheaperSched, // cheaper tariff with identical bins!
			TierHits:              map[string]bool{"standing": true},
			SerializedInputTokens: 12000,
		},
		{
			LogicalID:             "worker-a-step5",
			AttemptIndex:          1, // duplicate identity!
			StepIndex:             5,
			ProducerKind:          modelcall.ProducerWorker,
			Route:                 "anthropic",
			Model:                 "claude-sonnet-4-6",
			Bins:                  ref[0].ReferenceBins,
			TierHits:              map[string]bool{"standing": true},
			SerializedInputTokens: 12000,
		},
		candOutOfOrder[1],
		candOutOfOrder[0],
	}
	tamperedRep := EvaluateWorkloadCost("tampered_identity_route_tariff", ref, tampered)
	for _, want := range []struct {
		inv, cause string
	}{
		{"I18", "route_substitution"},
		{"I10", "tariff_downgrade_rejected"},
		{"I18", "duplicate_attempt_identity"},
	} {
		if !tamperedRep.HasViolation(want.inv, want.cause) {
			t.Errorf("expected [%s/%s] violation, got %+v", want.inv, want.cause, tamperedRep.Violations)
		}
	}

	// 3. Negative controls: empty observed model, step mismatch, retry mismatch,
	//    and missing/invalid attempt index (0 and -1) must each fail closed.
	t.Run("empty_model_step_retry_and_invalid_attempt_index", func(t *testing.T) {
		bad := []CandidateStepObservation{
			{
				LogicalID:             "worker-a-step5",
				AttemptIndex:          1,
				StepIndex:             99,   // step mismatch (declared 5)!
				IsRetry:               true, // retry mismatch (declared false)!
				ProducerKind:          modelcall.ProducerWorker,
				Route:                 "anthropic",
				Model:                 "", // empty observed model when declared non-empty!
				Bins:                  ref[0].ReferenceBins,
				TierHits:              map[string]bool{"standing": true},
				SerializedInputTokens: 12000,
			},
			{
				LogicalID:             "worker-b-step5",
				AttemptIndex:          0, // missing/invalid attempt index!
				StepIndex:             5,
				ProducerKind:          modelcall.ProducerWorker,
				Route:                 "anthropic",
				Model:                 "claude-sonnet-4-6",
				Bins:                  ref[1].ReferenceBins,
				TierHits:              map[string]bool{"standing": true},
				SerializedInputTokens: 15000,
			},
			{
				LogicalID:             "worker-b-step5",
				AttemptIndex:          -1, // negative/invalid attempt index!
				StepIndex:             5,
				IsRetry:               true,
				ProducerKind:          modelcall.ProducerWorker,
				Route:                 "anthropic",
				Model:                 "claude-sonnet-4-6",
				Bins:                  ref[2].ReferenceBins,
				TierHits:              map[string]bool{"standing": true},
				SerializedInputTokens: 15000,
			},
		}
		rep := EvaluateWorkloadCost("negative_controls_strict_identity", ref, bad)
		for _, want := range []struct {
			inv, cause string
		}{
			{"I18", "route_substitution"},
			{"I18", "step_mismatch"},
			{"I18", "retry_mismatch"},
			{"I18", "invalid_attempt_index"},
		} {
			if !rep.HasViolation(want.inv, want.cause) {
				t.Errorf("expected [%s/%s] violation, got %+v", want.inv, want.cause, rep.Violations)
			}
		}
	})
}

func TestPC10FullyModeledCellsIdleRestartRetriesAndReadFloors(t *testing.T) {
	sched := mustSyntheticTariff(t)
	// Models cold start (zero eligible demand), warm append, retry, eligible refresh,
	// idle/restart rebuild priced in total spend, and verifies zero violations on exact match.
	ref := []WorkloadStepSpec{
		{
			LogicalID:                             "launch",
			AttemptIndex:                          1,
			StepIndex:                             1,
			Checkpoint:                            "cold_launch",
			ProducerKind:                          modelcall.ProducerCoordinator,
			Route:                                 "anthropic",
			IsColdBoundary:                        true,
			ReferenceBins:                         promptcachesim.BillingBins{TotalInput: 20500, WriteByTTL: map[time.Duration]int{time.Hour: 20000}, Uncached: 500},
			PriceSchedule:                         sched,
			MaxUncachedTokens:                     500,
			MaxWriteByTTL:                         map[time.Duration]int{time.Hour: 20000},
			SessionUsableInput:                    196608,
			ProviderUsableInputAfterOutputReserve: 196608,
		},
		{
			LogicalID:                             "turn-2",
			AttemptIndex:                          2,
			StepIndex:                             2,
			ProducerKind:                          modelcall.ProducerCoordinator,
			Route:                                 "anthropic",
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
			LogicalID:                             "refresh-1",
			AttemptIndex:                          1,
			StepIndex:                             3,
			ProducerKind:                          modelcall.ProducerRefresh,
			Route:                                 "anthropic",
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
			LogicalID:                             "restart-resume",
			AttemptIndex:                          1,
			StepIndex:                             4,
			Checkpoint:                            "restart_rebuild",
			ProducerKind:                          modelcall.ProducerCoordinator,
			Route:                                 "anthropic",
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
			LogicalID:             "launch",
			AttemptIndex:          1,
			StepIndex:             1,
			CallID:                "launch",
			ProducerKind:          modelcall.ProducerCoordinator,
			Route:                 "anthropic",
			Bins:                  ref[0].ReferenceBins,
			SerializedInputTokens: 20500,
		},
		{
			LogicalID:                   "turn-2",
			AttemptIndex:                2,
			StepIndex:                   2,
			CallID:                      "turn-2",
			ProducerKind:                modelcall.ProducerCoordinator,
			Route:                       "anthropic",
			IsRetry:                     true,
			Bins:                        ref[1].ReferenceBins,
			TierHits:                    map[string]bool{"standing": true},
			WrittenEligibleContentUnits: 5000,
			SerializedInputTokens:       25500,
		},
		{
			LogicalID:             "refresh-1",
			AttemptIndex:          1,
			StepIndex:             3,
			CallID:                "refresh-1",
			ProducerKind:          modelcall.ProducerRefresh,
			Route:                 "anthropic",
			IsRefresh:             true,
			Bins:                  ref[2].ReferenceBins,
			TierHits:              map[string]bool{"standing": true, "history": true},
			SerializedInputTokens: 25064,
			FramingTokens:         64,
			RefreshMaxTokens:      0,
		},
		{
			LogicalID:             "restart-resume",
			AttemptIndex:          1,
			StepIndex:             4,
			CallID:                "restart-resume",
			ProducerKind:          modelcall.ProducerCoordinator,
			Route:                 "anthropic",
			Bins:                  ref[3].ReferenceBins,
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

// TestPC10IndependentReferenceAccountingSQLiteLedgerAndSummaryParity verifies
// independent reference charge calculation (without reusing internal/cost)
// against the live SQLite llm_calls ledger and session/project CostSummary,
// plus unpriced tracking-off and spend-ceiling negative controls.
func TestPC10IndependentReferenceAccountingSQLiteLedgerAndSummaryParity(t *testing.T) {
	t.Run("mixed_ttl_and_refresh_independent_nano_usd_charges", func(t *testing.T) {
		// Published Claude Sonnet rates per 1K tokens:
		// uncached=$0.003, 5m write=$0.00375, 1h write=$0.006, read=$0.0003, output=$0.015.
		sonnet, err := ParseIndependentTariffRates("0.003", "0.00375", "0.006", "0.0003", "0.015")
		testutil.FailErr(t, "parse sonnet tariff", err)

		// Mixed call: 1000 uncached ($0.003) + 20000 1h write ($0.12) + 10000 5m write ($0.0375)
		// + 50000 read ($0.015) + 1000 output ($0.015) = $0.1905 = 190_500_000 nanoUSD.
		mixedBins := promptcachesim.BillingBins{
			TotalInput: 81000,
			Uncached:   1000,
			Read:       50000,
			WriteByTTL: map[time.Duration]int{
				time.Hour:       20000,
				5 * time.Minute: 10000,
			},
		}
		gotMixed, err := IndependentReferenceChargeNanoUSD(mixedBins, 1000, sonnet)
		testutil.FailErr(t, "independent mixed charge", err)
		if gotMixed != 190_500_000 {
			t.Fatalf("mixed nanoUSD = %d want 190500000", gotMixed)
		}

		// Zero-output cache refresh: 120000 read ($0.036) + 64 framing uncached ($0.000192) + 0 output
		// = $0.036192 = 36_192_000 nanoUSD.
		refreshBins := promptcachesim.BillingBins{
			TotalInput: 120064,
			Read:       120000,
			Uncached:   64,
		}
		gotRefresh, err := IndependentReferenceChargeNanoUSD(refreshBins, 0, sonnet)
		testutil.FailErr(t, "independent refresh charge", err)
		if gotRefresh != 36_192_000 {
			t.Fatalf("refresh nanoUSD = %d want 36192000", gotRefresh)
		}

		// Mispricing 20000 1h write as 5m write undercharges by exactly $0.045 (45_000_000 nanoUSD).
		mispricedBins := promptcachesim.BillingBins{
			TotalInput: 81000,
			Uncached:   1000,
			Read:       50000,
			WriteByTTL: map[time.Duration]int{5 * time.Minute: 30000},
		}
		gotMispriced, err := IndependentReferenceChargeNanoUSD(mispricedBins, 1000, sonnet)
		testutil.FailErr(t, "independent mispriced charge", err)
		if diff := gotMixed - gotMispriced; diff != 45_000_000 {
			t.Fatalf("1h-vs-5m charge delta = %d want 45000000 nanoUSD", diff)
		}

		// Negative control 1: unknown write TTL (e.g. 2h) must fail closed.
		unknownTTL := promptcachesim.BillingBins{
			TotalInput: 5000,
			WriteByTTL: map[time.Duration]int{2 * time.Hour: 5000},
		}
		if _, err := IndependentReferenceChargeNanoUSD(unknownTTL, 0, sonnet); err == nil || !strings.Contains(err.Error(), "unknown cache write TTL") {
			t.Fatalf("expected unknown write TTL error, got %v", err)
		}

		// Negative control 2: nil tariff rate on a used bin must fail closed, while
		// explicit zero rate (*big.Rat == 0) is accepted cleanly.
		nilWrite1h := sonnet
		nilWrite1h.Write1hPer1K = nil
		if _, err := IndependentReferenceChargeNanoUSD(mixedBins, 1000, nilWrite1h); err == nil || !strings.Contains(err.Error(), "missing/nil tariff rate") {
			t.Fatalf("expected nil tariff rate error on used write_1h bin, got %v", err)
		}
		zeroTariff := IndependentTariffRates{
			UncachedInputPer1K: big.NewRat(0, 1),
			Write5mPer1K:       big.NewRat(0, 1),
			Write1hPer1K:       big.NewRat(0, 1),
			CacheReadPer1K:     big.NewRat(0, 1),
			OutputPer1K:        big.NewRat(0, 1),
		}
		if gotZero, err := IndependentReferenceChargeNanoUSD(mixedBins, 1000, zeroTariff); err != nil || gotZero != 0 {
			t.Fatalf("explicit zero tariff must succeed with 0 nanoUSD, got %d err=%v", gotZero, err)
		}

		// Negative control 3: big.Int -> int64 overflow must fail closed.
		overflowTariff := sonnet
		overflowTariff.UncachedInputPer1K = big.NewRat(math.MaxInt64, 1)
		overflowBins := promptcachesim.BillingBins{TotalInput: 1000, Uncached: 1000}
		if _, err := IndependentReferenceChargeNanoUSD(overflowBins, 0, overflowTariff); err == nil || !strings.Contains(err.Error(), "overflows int64") {
			t.Fatalf("expected int64 overflow error, got %v", err)
		}
	})

	t.Run("sqlite_llm_calls_and_session_project_summary_parity", func(t *testing.T) {
		const (
			routeID       = "pc10-ledger-claude-route"
			modelID       = "claude-sonnet-4-6"
			outputPerCall = 24
			toolUseID     = "toolu_ledger_cmd_1"
		)
		t0 := time.Date(2026, 12, 13, 13, 0, 0, 0, time.UTC)
		clk := promptcachesim.NewFakeClock(t0)
		sim := promptcachesim.NewSimulator(clk)
		counter := promptcachesim.NewFixtureCounter("pc10-ledger", func(s string) int { return max(1, len(s)/4) })
		claudePolicy := providerprofile.PromptCachePolicy{
			Profile: "anthropic",
			Mode:    providerprofile.PromptCacheExplicitBreakpoints,
			Lifetime: providerprofile.PromptCacheLifetime{
				Standing: providerprofile.CacheDuration(time.Hour),
				History:  providerprofile.CacheDuration(5 * time.Minute),
			},
		}
		claudeProf := promptcachesim.ResolveProfile(claudePolicy, promptcachesim.GrammarAnthropicMessages, modelID)

		type observedLedgerCall struct {
			rawCallID string
			producer  modelcall.SessionProducerKind
			bins      promptcachesim.BillingBins
			rawBody   []byte
		}

		var mu sync.Mutex
		coordCallNum := 0
		var observedCalls []observedLedgerCall

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			callID, prod, stepIdx, gotRoute := extractRequestCorrelation(r)
			res, sErr := simulateAnthropicWireStrict(sim, raw, claudeProf, counter, promptcachesim.ParseOptions{HasVolatileTail: true}, gotRoute, routeID, modelID)
			if sErr != nil {
				http.Error(w, sErr.Error(), http.StatusBadRequest)
				return
			}
			_, rawCallID, hasSep := strings.Cut(callID, ":")
			if !hasSep {
				rawCallID = callID
			}
			mu.Lock()
			n := 0
			if prod == modelcall.ProducerCoordinator {
				coordCallNum++
				n = coordCallNum
			}
			observedCalls = append(observedCalls, observedLedgerCall{
				rawCallID: rawCallID,
				producer:  prod,
				bins:      res.Bins,
				rawBody:   append([]byte(nil), raw...),
			})
			mu.Unlock()
			clk.Advance(2 * time.Second)

			var content []map[string]any
			stopReason := "end_turn"
			if prod == modelcall.ProducerCoordinator && n == 1 {
				stopReason = "tool_use"
				content = []map[string]any{{
					"type":  "tool_use",
					"id":    toolUseID,
					"name":  "command",
					"input": map[string]any{"command": "cat sample.go"},
				}}
			} else if prod == modelcall.ProducerCoordinator {
				content = []map[string]any{{"type": "text", "text": "LEDGER_PARITY_DONE"}}
			} else {
				content = []map[string]any{{"type": "text", "text": "Sample Session"}}
			}
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          fmt.Sprintf("msg_ledger_%d", stepIdx),
				"type":        "message",
				"role":        "assistant",
				"model":       modelID,
				"content":     content,
				"stop_reason": stopReason,
				"usage": map[string]any{
					"input_tokens":                res.Bins.Uncached,
					"output_tokens":               outputPerCall,
					"cache_read_input_tokens":     res.Bins.Read,
					"cache_creation_input_tokens": res.Bins.TotalWrites(),
					"cache_creation": map[string]any{
						"ephemeral_5m_input_tokens": res.Bins.WriteByTTL[5*time.Minute],
						"ephemeral_1h_input_tokens": res.Bins.WriteByTTL[time.Hour],
					},
				},
			})
		}))
		defer srv.Close()

		hostDir := t.TempDir()
		wiring.CleanupBundledRuntime(t, filepath.Join(hostDir, "config"))
		// Seed a fresh offline v2 LiteLLM pricing cache in the host pricing cache
		// dir so PricingHost loads differentiated rates without network access.
		cacheDir := enginepaths.PricingCacheRootUnder(hostDir)
		testutil.FailErr(t, "mkdir pricing cache", os.MkdirAll(cacheDir, 0o750))
		nowUTC := time.Now().UTC()
		diffRatePayload := map[string]any{
			"input_per_1k":          0.003,
			"output_per_1k":         0.015,
			"cache_read_per_1k":     0.0003,
			"cache_write_per_1k":    0.00375,
			"cache_write_1h_per_1k": 0.006,
			"currency":              "USD",
		}
		cacheBytes, err := json.Marshal(map[string]any{
			"format":              2,
			"source_id":           "litellm",
			"fetched_at":          nowUTC.Format(time.RFC3339Nano),
			"source_last_updated": nowUTC.Format(time.RFC3339Nano),
			"status":              "ok",
			"rates": []map[string]any{
				{"kind": "anthropic", "model_id": modelID, "rate": diffRatePayload},
				{"kind": routeID, "model_id": modelID, "rate": diffRatePayload},
			},
		})
		testutil.FailErr(t, "marshal offline litellm cache", err)
		testutil.FailErr(t, "write offline litellm cache", os.WriteFile(filepath.Join(cacheDir, "litellm.json"), cacheBytes, 0o600))

		// Pre-seed pricing.yaml before boot so PricingHost.SyncFromStore selects
		// only the offline-cached litellm source and never starts an asynchronous
		// models-dev refresh that could trigger a registry rebuild mid-dispatch.
		configDir := filepath.Join(hostDir, "config")
		testutil.FailErr(t, "mkdir pricing config dir", os.MkdirAll(configDir, 0o750))
		pricingYAML := "cost_tracking_enabled: true\nsources:\n  - id: litellm\n    enabled: true\n  - id: models-dev\n    enabled: false\n  - id: ai-pricing-fyi\n    enabled: false\n"
		testutil.FailErr(t, "write offline pricing.yaml", os.WriteFile(filepath.Join(configDir, "pricing.yaml"), []byte(pricingYAML), 0o600))

		// Boot offline with LYCAON_LLM_MOCK=1 + bundled model-feed fixture so
		// NewService does not start background network model-feed refresh, then
		// clear it to "0" so RoutingClient routes through LLMService.Registry.
		t.Setenv("LYCAON_LLM_MOCK", "1")
		h := wiring.BuildForTestAt(t, hostDir, wiring.WithProductionCostPricer(), wiring.WithModelFeedFixture())
		t.Setenv("LYCAON_LLM_MOCK", "0")

		ctx, cancel := context.WithTimeout(h.OwnerCtx(t, context.Background()), 30*time.Second)
		defer cancel()

		// Enable only the offline-cached litellm source via the supported settings API.
		patchBody := `{"cost_tracking_enabled":true,"sources":[{"id":"litellm","enabled":true},{"id":"models-dev","enabled":false},{"id":"ai-pricing-fyi","enabled":false}]}`
		patchReq := httptest.NewRequestWithContext(ctx, http.MethodPatch, "/v1/settings/pricing", strings.NewReader(patchBody))
		patchReq.Header.Set("Authorization", "Bearer "+h.APIToken)
		patchReq.Header.Set("Content-Type", "application/json")
		patchW := httptest.NewRecorder()
		h.Server.ServeHTTP(patchW, patchReq)
		if patchW.Code != http.StatusOK {
			t.Fatalf("PATCH pricing status=%d body=%s", patchW.Code, patchW.Body.String())
		}

		// Persist the loopback route in the provider catalog and credential store
		// via the supported Service mutation API so its kind ("anthropic") and
		// identity are durable across any registry reload, then overlay the
		// correlating loopback transport wrapper for exact wire-to-ledger IDs.
		llmSvc := h.Sessions.Manager.Coordinator.Model.LLMService
		requiresKey := true
		testutil.FailErr(t, "persist loopback provider in catalog", llmSvc.PutProvider(ctx, llm.ProviderEntry{
			ID:             routeID,
			Kind:           "anthropic",
			BaseURL:        srv.URL,
			RequiresAPIKey: &requiresKey,
			Models:         []modelinfo.Entry{{ID: modelID, ContextLength: 131072}},
		}))
		testutil.FailErr(t, "persist loopback provider credential", llmSvc.SetProviderCredential(ctx, routeID, "fixture-key"))

		rawProv := anthropic.New(routeID, srv.URL, "fixture-key", []modelinfo.Entry{{ID: modelID, ContextLength: 131072}}).
			WithPromptCache(claudePolicy).
			WithHTTPClient(&http.Client{Transport: &correlationRoundTripper{base: http.DefaultTransport}})
		t.Cleanup(rawProv.CloseIdleConnections)
		regProv := &pc10CorrelatingAnthropicProvider{
			Provider: rawProv,
			routeID:  routeID,
			modelID:  modelID,
			bootID:   "pc10-ledger-boot1",
		}
		testutil.FailErr(t, "register correlating anthropic loopback provider",
			llmSvc.Registry.Register(regProv))
		testutil.FailErr(t, "bind global model policy to loopback route",
			llmSvc.Policy.PutGlobal(llm.ModelPolicy{
				Coordinator: llm.ModelRef{ProviderID: routeID, Model: modelID},
				Lite:        llm.ModelRef{ProviderID: routeID, Model: modelID},
			}))

		// Verify production pricing resolves the exact (routeID, modelID) differentiated
		// rates and RateSnapshot BEFORE sending any prompt.
		preEst, err := h.Sessions.Manager.Coordinator.Model.Cost.Estimate(ctx, routeID, modelID, cost.TokenUsage{
			PromptTokens:               1000,
			CompletionTokens:           100,
			CacheReadInputTokens:       200,
			CacheCreationInputTokens:   300,
			CacheCreation1HInputTokens: 100,
		})
		testutil.FailErr(t, "pre-send production rate lookup", err)
		if preEst.Unpriced || preEst.RateSnapshot == nil ||
			preEst.RateSnapshot.InputPer1K == nil || *preEst.RateSnapshot.InputPer1K != 0.003 ||
			preEst.RateSnapshot.OutputPer1K == nil || *preEst.RateSnapshot.OutputPer1K != 0.015 ||
			preEst.RateSnapshot.CacheReadPer1K == nil || *preEst.RateSnapshot.CacheReadPer1K != 0.0003 ||
			preEst.RateSnapshot.CacheWritePer1K == nil || *preEst.RateSnapshot.CacheWritePer1K != 0.00375 ||
			preEst.RateSnapshot.CacheWrite1HPer1K == nil || *preEst.RateSnapshot.CacheWrite1HPer1K != 0.006 {
			t.Fatalf("pre-send production pricing did not resolve differentiated rates for (%s, %s): %+v", routeID, modelID, preEst)
		}

		workspaceDir := t.TempDir()
		testutil.FailErr(t, "write sample.go", os.WriteFile(filepath.Join(workspaceDir, "sample.go"), []byte("package sample\n\nfunc Anchor() string { return \"ok\" }\n"), 0o600))

		askMode := api.SessionModeAsk
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{
			Mode:       &askMode,
			ProviderID: routeID,
			Model:      modelID,
		}, workspaceDir)
		testutil.FailErr(t, "create ask session", err)

		// Seed prior history (> 1024 tokens) so send 1 exercises BOTH a nonzero 1h
		// standing write AND a nonzero 5m history write, and send 2 exercises a
		// nonzero cache read.
		priorBody := strings.Repeat("canonical prior context segment ", 200) // ~6400 bytes (~1600 tokens)
		testutil.FailErr(t, "seed prior history", h.Store.Transcript.AppendMessages(ctx, sess.ID,
			api.Message{ID: "ledger-prior-1", Role: api.MessageRoleUser, Content: priorBody},
			api.Message{ID: "ledger-prior-2", Role: api.MessageRoleAssistant, Content: priorBody},
		))

		reg := h.Sessions.Manager.Coordinator.Model.LLMService.Registry
		if !reg.IsConfigured(routeID) {
			gen, ok := reg.ProviderGeneration(routeID)
			t.Fatalf("registered route %q lost before Prompt dispatch (gen=%d ok=%v)", routeID, gen, ok)
		}
		_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Inspect sample.go with command.")
		testutil.FailErr(t, "submit prompt", err)

		settled := false
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			msgs, lErr := h.Store.Transcript.GetMessages(ctx, sess.ID)
			testutil.FailErr(t, "get transcript", lErr)
			for _, m := range msgs {
				if m.Role == api.MessageRoleAssistant && strings.Contains(m.Content, "LEDGER_PARITY_DONE") {
					settled = true
					break
				}
			}
			if settled {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !settled {
			t.Fatal("ledger parity workload did not settle")
		}

		// Open SQLite and await actual ledger settlement for every captured call ID.
		sqlDB, err := db.Open(filepath.Join(hostDir, "wiring-test.db"))
		testutil.FailErr(t, "open wiring-test.db", err)
		t.Cleanup(func() { _ = sqlDB.Close() })

		type ledgerRowWithScope struct {
			receipt   LedgerCallReceipt
			sessionID string
		}
		queryLedgerByID := func() map[string]ledgerRowWithScope {
			rows, qErr := sqlDB.QueryContext(ctx, `
				SELECT id, COALESCE(session_id, ''), caller, status, prompt_tokens, completion_tokens, cache_read_tokens,
				       cache_write_tokens, cache_write_1h_tokens, COALESCE(estimated_nano_usd, 0),
				       unpriced, rate_snapshot
				FROM llm_calls
				WHERE project_id = ?
			`, sess.ProjectID)
			testutil.FailErr(t, "query llm_calls", qErr)
			defer rows.Close()
			out := make(map[string]ledgerRowWithScope)
			for rows.Next() {
				var r LedgerCallReceipt
				var sid string
				testutil.FailErr(t, "scan llm_calls row", rows.Scan(
					&r.ID, &sid, &r.Caller, &r.Status, &r.PromptTokens, &r.CompletionTokens,
					&r.CacheReadTokens, &r.CacheWriteTokens, &r.CacheWrite1HTokens,
					&r.EstimatedNanoUSD, &r.Unpriced, &r.RateSnapshotJSON,
				))
				out[r.ID] = ledgerRowWithScope{receipt: r, sessionID: sid}
			}
			testutil.FailErr(t, "iterate llm_calls", rows.Err())
			return out
		}

		var ledgerByID map[string]ledgerRowWithScope
		var snap []observedLedgerCall
		settleDeadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(settleDeadline) {
			mu.Lock()
			snap = append([]observedLedgerCall(nil), observedCalls...)
			mu.Unlock()
			ledgerByID = queryLedgerByID()
			allSettled := len(snap) >= 2
			for _, c := range snap {
				entry, ok := ledgerByID[c.rawCallID]
				if !ok || entry.receipt.Status != "reported" {
					allSettled = false
					break
				}
			}
			if allSettled {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}

		// Independent differentiated tariff matching the published LiteLLM fixture rates.
		diffTariff, err := ParseIndependentTariffRates("0.003", "0.00375", "0.006", "0.0003", "0.015")
		testutil.FailErr(t, "parse differentiated tariff", err)

		var expectedSessionNano int64
		var expectedProjectNano int64
		var sawRead, sawWrite5m, sawWrite1h, sawCommandResult bool
		var first1hRow LedgerCallReceipt
		var first1hBins promptcachesim.BillingBins

		for _, c := range snap {
			entry, ok := ledgerByID[c.rawCallID]
			if !ok {
				t.Fatalf("captured call %s (%s) missing from llm_calls ledger", c.rawCallID, c.producer)
			}
			row := entry.receipt
			testutil.FailErr(t, "ledger row parity for "+c.rawCallID, VerifyLedgerRowParity(row, c.bins, outputPerCall, diffTariff))
			wantNano, rErr := IndependentReferenceChargeNanoUSD(c.bins, outputPerCall, diffTariff)
			testutil.FailErr(t, "independent charge for "+c.rawCallID, rErr)
			expectedProjectNano += wantNano
			if entry.sessionID == sess.ID {
				expectedSessionNano += wantNano
			}

			if c.bins.Read > 0 {
				sawRead = true
			}
			if c.bins.WriteByTTL[5*time.Minute] > 0 {
				sawWrite5m = true
			}
			if c.bins.WriteByTTL[time.Hour] > 0 && first1hRow.ID == "" {
				sawWrite1h = true
				first1hRow = row
				first1hBins = c.bins
			}
			if c.producer == modelcall.ProducerCoordinator {
				if matchedID, matchedCmd, blocks, ok := extractAnthropicCommandToolPair(t, c.rawBody); ok &&
					matchedID != "" && strings.Contains(matchedCmd, "sample.go") &&
					strings.Contains(strings.Join(blocks, ""), "Anchor") {
					sawCommandResult = true
				}
			}
		}
		if !sawCommandResult {
			t.Fatal("expected successful command tool result containing Anchor on the wire")
		}
		if !sawRead || !sawWrite5m || !sawWrite1h {
			t.Fatalf("parity fixture must exercise nonzero read, 5m write, and 1h write: read=%v write5m=%v write1h=%v", sawRead, sawWrite5m, sawWrite1h)
		}

		// Prove the parity check itself catches a 1h write mispriced as a 5m write.
		mispricedTariff := diffTariff
		mispricedTariff.Write1hPer1K = diffTariff.Write5mPer1K
		mispricedNano, err := IndependentReferenceChargeNanoUSD(first1hBins, outputPerCall, mispricedTariff)
		testutil.FailErr(t, "compute mispriced 5m-rate charge", err)
		mutatedRow := first1hRow
		mutatedRow.EstimatedNanoUSD = mispricedNano
		if pErr := VerifyLedgerRowParity(mutatedRow, first1hBins, outputPerCall, diffTariff); pErr == nil {
			t.Fatalf("VerifyLedgerRowParity failed to catch 1h write mispriced as 5m (row=%d want=%d)", mutatedRow.EstimatedNanoUSD, first1hRow.EstimatedNanoUSD)
		}

		// Assert exact parity with both Session and Project CostSummary (including auxiliary producers at project scope).
		sessSummary, err := h.Sessions.Manager.Coordinator.Model.Cost.Summary(ctx, api.CostScopeSession, sess.ID, "")
		testutil.FailErr(t, "session CostSummary", err)
		if sessSummary.EstimateCoverage != api.CostEstimateComplete || sessSummary.EstimatedNanoUsd != expectedSessionNano {
			t.Fatalf("session CostSummary = (coverage=%s nano=%d) want (complete, %d)", sessSummary.EstimateCoverage, sessSummary.EstimatedNanoUsd, expectedSessionNano)
		}
		projSummary, err := h.Sessions.Manager.Coordinator.Model.Cost.Summary(ctx, api.CostScopeProject, "", sess.ProjectID)
		testutil.FailErr(t, "project CostSummary", err)
		if projSummary.EstimateCoverage != api.CostEstimateComplete || projSummary.EstimatedNanoUsd != expectedProjectNano {
			t.Fatalf("project CostSummary = (coverage=%s nano=%d) want (complete, %d)", projSummary.EstimateCoverage, projSummary.EstimatedNanoUsd, expectedProjectNano)
		}
	})

	t.Run("real_grouped_sends_with_failure_retry_and_refresh_parity", func(t *testing.T) {
		runRealGroupedFailureRetryRefreshParity(t)
	})

	t.Run("negative_control_unpriced_tracking_off", func(t *testing.T) {
		mock := llm.NewMockProvider(&llm.MockConfig{
			Responses: []llm.MockResponseEntry{{Pattern: ".*", Text: "unpriced_ok"}},
		})
		h := wiring.BuildForTest(t, wiring.WithProductionCostPricer(), wiring.WithModelFeedFixture(), wiring.WithLLMClient(mock))
		ctx := h.OwnerCtx(t, context.Background())

		patchBody := `{"cost_tracking_enabled":false,"sources":[{"id":"models-dev","enabled":true},{"id":"litellm","enabled":false},{"id":"ai-pricing-fyi","enabled":false}]}`
		patchReq := httptest.NewRequestWithContext(ctx, http.MethodPatch, "/v1/settings/pricing", strings.NewReader(patchBody))
		patchReq.Header.Set("Authorization", "Bearer "+h.APIToken)
		patchReq.Header.Set("Content-Type", "application/json")
		patchW := httptest.NewRecorder()
		h.Server.ServeHTTP(patchW, patchReq)
		if patchW.Code != http.StatusOK {
			t.Fatalf("PATCH pricing status=%d body=%s", patchW.Code, patchW.Body.String())
		}

		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, t.TempDir())
		testutil.FailErr(t, "create session", err)
		_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "hello")
		testutil.FailErr(t, "submit prompt", err)

		summary, err := h.Sessions.Manager.Coordinator.Model.Cost.Summary(ctx, api.CostScopeSession, sess.ID, "")
		testutil.FailErr(t, "unpriced CostSummary", err)
		if summary.EstimateCoverage != api.CostEstimateUnpriced || summary.EstimatedNanoUsd != 0 {
			t.Fatalf("tracking-off summary must be unpriced/0, got coverage=%s nano=%d", summary.EstimateCoverage, summary.EstimatedNanoUsd)
		}
	})

	t.Run("spend_ceiling_enforced_on_next_dispatch_with_positive_control", func(t *testing.T) {
		runTwoTurns := func(t *testing.T, ceilingUSD float64) (turn2Err error, totalCalls int64) {
			t.Helper()
			var callCount atomic.Int64
			base := llm.NewMockProvider(&llm.MockConfig{
				Responses: []llm.MockResponseEntry{
					{Pattern: ".*", Text: "turn_1_ok"},
					{Pattern: ".*", Text: "turn_2_ok"},
				},
			})
			client := &countingUsageClient{inner: base, count: &callCount}
			h := wiring.BuildForTest(t, wiring.WithLLMClient(client))
			softStopOff := false
			lim := settings.DefaultSessionLimits()
			lim.SpendCeilingEnabled = true
			lim.SpendSoftStop = &softStopOff
			lim.SessionSpendCeilingUSD = ceilingUSD
			h.Sessions.Manager.Limits.SetDefaults(lim)
			h.Sessions.Manager.Limits.SetProvider(stubSettingsProvider{lim: lim})

			ctx := h.OwnerCtx(t, context.Background())
			sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, t.TempDir())
			testutil.FailErr(t, "create ceiling session", err)
			_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "turn 1")
			testutil.FailErr(t, "turn 1 must succeed", err)
			callsAfterTurn1 := callCount.Load()
			if callsAfterTurn1 == 0 {
				t.Fatal("expected at least 1 LLM call on turn 1")
			}

			_, err2 := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "turn 2")
			return err2, callCount.Load() - callsAfterTurn1
		}

		// Negative control: tight $0.0001 ceiling rejects turn 2 with CeilingReached and 0 new LLM calls.
		errTight, deltaTight := runTwoTurns(t, 0.0001)
		var reached *spendguard.CeilingReached
		if errTight == nil || !errors.As(errTight, &reached) {
			t.Fatalf("expected spendguard.CeilingReached on turn 2 under $0.0001 ceiling, got err=%v", errTight)
		}
		if deltaTight != 0 {
			t.Fatalf("enforced spend ceiling must block next LLM dispatch, got %d extra calls", deltaTight)
		}

		// Positive control: generous $10.00 ceiling allows turn 2 to dispatch and succeed.
		errWide, deltaWide := runTwoTurns(t, 10.0)
		testutil.FailErr(t, "turn 2 under $10.00 ceiling must succeed", errWide)
		if deltaWide <= 0 {
			t.Fatalf("positive control expected turn 2 to dispatch LLM call, got delta=%d", deltaWide)
		}
	})
}

type countingUsageClient struct {
	inner *llm.MockProvider
	count *atomic.Int64
}

func (c *countingUsageClient) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	c.count.Add(1)
	comp, err := c.inner.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	if comp != nil && comp.Usage.PromptTokens == 0 && comp.Usage.CompletionTokens == 0 {
		comp.Usage = modelcall.TokenUsage{Present: true, PromptTokens: 1000, CompletionTokens: 100}
	}
	return comp, nil
}

func (c *countingUsageClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	comp, err := c.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- modelcall.StreamChunk{Content: comp.Content, ToolCalls: comp.ToolCalls, Usage: comp.Usage, Done: true}
	close(ch)
	return ch, nil
}

// pc10CorrelatingAnthropicProvider embeds a real *anthropic.Provider registered
// directly on llm.Registry so production RoutingClient and Registry.Get outbound
// screening run end-to-end while attaching loopback test correlation metadata.
type pc10CorrelatingAnthropicProvider struct {
	*anthropic.Provider
	routeID          string
	modelID          string
	bootID           string
	preserveThinking bool
	seq              atomic.Int64
	coordAgentMu     sync.Mutex
	coordAgent       string
}

func (p *pc10CorrelatingAnthropicProvider) lastCoordAgentID() string {
	p.coordAgentMu.Lock()
	defer p.coordAgentMu.Unlock()
	if p.coordAgent == "" {
		return "coordinator"
	}
	return p.coordAgent
}

func (p *pc10CorrelatingAnthropicProvider) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	prodKind, err := resolveProductionProducerKind(ctx, req)
	if err != nil {
		return nil, err
	}
	if prodKind == modelcall.ProducerCoordinator {
		agentID := "coordinator"
		if req.Provenance != nil && strings.TrimSpace(req.Provenance.AgentID) != "" {
			agentID = strings.TrimSpace(req.Provenance.AgentID)
		} else if strings.TrimSpace(req.Debug.AgentType) != "" {
			agentID = strings.TrimSpace(req.Debug.AgentType)
		}
		p.coordAgentMu.Lock()
		p.coordAgent = agentID
		p.coordAgentMu.Unlock()
	}
	callID := strings.TrimSpace(req.Debug.CallID)
	if callID == "" {
		return nil, fmt.Errorf("missing production dispatch CallID (producer=%s)", prodKind)
	}
	if strings.TrimSpace(req.Model) == "" {
		req.Model = p.modelID
	}
	if !p.preserveThinking && !req.IsCacheRefresh() && req.ThinkingOverride == nil {
		thinkOff := false
		req.ThinkingOverride = &modelcall.ThinkingOverride{Enabled: &thinkOff}
	}
	step := int(p.seq.Add(1))
	ctx = withWireCorrelation(ctx, wireCorrelation{
		logicalID: p.bootID + ":" + callID,
		producer:  prodKind,
		step:      step,
		routeID:   p.routeID,
	})
	return p.Provider.Complete(ctx, req)
}

func (p *pc10CorrelatingAnthropicProvider) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	comp, err := p.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- modelcall.StreamChunk{Content: comp.Content, ToolCalls: comp.ToolCalls, Usage: comp.Usage, Done: true}
	close(ch)
	return ch, nil
}

// AttemptUsageClass classifies each physical HTTP attempt's billing certainty.
type AttemptUsageClass string

const (
	AttemptUsageKnownBilled             AttemptUsageClass = "known_billed_usage"
	AttemptUsageKnownRejectedNoBillable AttemptUsageClass = "known_rejected_no_billable_usage"
	AttemptUsageUncertainMissing        AttemptUsageClass = "uncertain_missing_usage"
)

type observedGroupedAttempt struct {
	rawCallID     string
	logicalCallID string
	stepIndex     int
	attemptIndex  int
	producer      modelcall.SessionProducerKind
	routeID       string
	httpStatus    int
	rawBody       []byte
	messageCount  int
	usageClass    AttemptUsageClass
	bins          promptcachesim.BillingBins
	outputTokens  int
}

type groupedLedgerRow struct {
	receipt   LedgerCallReceipt
	sessionID string
}

type groupedAccountingSummary struct {
	TotalPhysicalAttempts int
	PaidBilledAttempts    int
	KnownRejectedAttempts int
	RetryAttemptCount     int
	ExpectedSessionNano   int64
	ExpectedProjectNano   int64
	ExpectedRefreshNano   int64
	SawRefresh            bool
}

func canonicalAnthropicWireJSON(raw []byte) ([]byte, int, error) {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, 0, fmt.Errorf("unmarshal anthropic wire body: %w", err)
	}
	msgCount := 0
	if msgs, ok := payload["messages"].([]any); ok {
		msgCount = len(msgs)
	}
	canon, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, fmt.Errorf("marshal canonical anthropic wire body: %w", err)
	}
	return canon, msgCount, nil
}

func verifyGroupedRetryWireEquivalence(logicalID string, group []observedGroupedAttempt) error {
	if len(group) < 2 {
		return nil
	}
	byAttempt := make(map[int]observedGroupedAttempt, len(group))
	for _, a := range group {
		byAttempt[a.attemptIndex] = a
	}
	first, ok := byAttempt[1]
	if !ok {
		return fmt.Errorf("logical call %s missing attempt 1 (dropped failed attempt)", logicalID)
	}
	firstCanon, _, err := canonicalAnthropicWireJSON(first.rawBody)
	if err != nil {
		return fmt.Errorf("logical call %s attempt 1 wire canonicalize: %w", logicalID, err)
	}
	for idx := 2; idx <= len(group); idx++ {
		cur, exists := byAttempt[idx]
		if !exists {
			return fmt.Errorf("logical call %s missing contiguous attempt %d", logicalID, idx)
		}
		if cur.rawCallID != first.rawCallID || cur.stepIndex != first.stepIndex ||
			cur.producer != first.producer || cur.routeID != first.routeID ||
			cur.messageCount != first.messageCount {
			return fmt.Errorf("logical call %s attempt %d binding mismatch vs attempt 1", logicalID, idx)
		}
		curCanon, _, err := canonicalAnthropicWireJSON(cur.rawBody)
		if err != nil {
			return fmt.Errorf("logical call %s attempt %d wire canonicalize: %w", logicalID, idx, err)
		}
		if !bytes.Equal(firstCanon, curCanon) {
			return fmt.Errorf("logical call %s attempt %d wire payload drifted from failed attempt 1", logicalID, idx)
		}
	}
	return nil
}

func verifyGroupedAttemptsAccounting(
	attempts []observedGroupedAttempt,
	ledgerByID map[string]groupedLedgerRow,
	sessionID string,
	tariff IndependentTariffRates,
	wantMinRejected int,
) (groupedAccountingSummary, error) {
	if len(attempts) == 0 {
		return groupedAccountingSummary{}, errors.New("no physical attempts captured")
	}
	type attemptKey struct {
		logicalID string
		attempt   int
	}
	seenAttempt := make(map[attemptKey]struct{}, len(attempts))
	seenBilledCall := make(map[string]struct{}, len(attempts))
	byLogical := make(map[string][]observedGroupedAttempt)
	var sum groupedAccountingSummary

	for _, a := range attempts {
		if a.logicalCallID == "" || a.rawCallID == "" || a.attemptIndex <= 0 {
			return sum, fmt.Errorf("invalid attempt identity: %+v", a)
		}
		k := attemptKey{logicalID: a.logicalCallID, attempt: a.attemptIndex}
		if _, dup := seenAttempt[k]; dup {
			return sum, fmt.Errorf("duplicate physical attempt (%s, attempt=%d)", a.logicalCallID, a.attemptIndex)
		}
		seenAttempt[k] = struct{}{}
		byLogical[a.logicalCallID] = append(byLogical[a.logicalCallID], a)
		sum.TotalPhysicalAttempts++

		switch a.usageClass {
		case AttemptUsageKnownBilled:
			if a.httpStatus != http.StatusOK {
				return sum, fmt.Errorf("billed attempt %s had non-200 status %d", a.rawCallID, a.httpStatus)
			}
			if _, dup := seenBilledCall[a.rawCallID]; dup {
				return sum, fmt.Errorf("duplicate billed attempt for call %s", a.rawCallID)
			}
			seenBilledCall[a.rawCallID] = struct{}{}
			entry, exists := ledgerByID[a.rawCallID]
			if !exists {
				return sum, fmt.Errorf("billed call %s (%s) missing from llm_calls ledger", a.rawCallID, a.producer)
			}
			if err := VerifyLedgerRowParity(entry.receipt, a.bins, a.outputTokens, tariff); err != nil {
				return sum, fmt.Errorf("ledger parity for %s: %w", a.rawCallID, err)
			}
			wantNano, err := IndependentReferenceChargeNanoUSD(a.bins, a.outputTokens, tariff)
			if err != nil {
				return sum, fmt.Errorf("independent charge for %s: %w", a.rawCallID, err)
			}
			sum.ExpectedProjectNano += wantNano
			if entry.sessionID == sessionID {
				sum.ExpectedSessionNano += wantNano
			}
			if a.producer == modelcall.ProducerRefresh {
				if entry.receipt.Caller != string(cost.CallerCacheRefresh) || a.outputTokens != 0 || a.bins.Read <= 0 {
					return sum, fmt.Errorf("refresh call %s unexpected shape: caller=%s out=%d bins=%+v",
						a.rawCallID, entry.receipt.Caller, a.outputTokens, a.bins)
				}
				sum.SawRefresh = true
				sum.ExpectedRefreshNano += wantNano
			}
			sum.PaidBilledAttempts++

		case AttemptUsageKnownRejectedNoBillable:
			if a.httpStatus != http.StatusTooManyRequests && a.httpStatus < 500 {
				return sum, fmt.Errorf("known rejected attempt %s unexpected status %d", a.rawCallID, a.httpStatus)
			}
			sum.KnownRejectedAttempts++

		case AttemptUsageUncertainMissing:
			return sum, fmt.Errorf("attempt (%s, attempt=%d) has uncertain/missing usage; cannot treat as zero-cost rejection",
				a.logicalCallID, a.attemptIndex)

		default:
			return sum, fmt.Errorf("attempt (%s, attempt=%d) has unknown usage class %q",
				a.logicalCallID, a.attemptIndex, a.usageClass)
		}
	}

	for lid, group := range byLogical {
		if len(group) == 1 && group[0].attemptIndex != 1 {
			return sum, fmt.Errorf("logical call %s starts at attempt %d (dropped prior attempt)", lid, group[0].attemptIndex)
		}
		if err := verifyGroupedRetryWireEquivalence(lid, group); err != nil {
			return sum, err
		}
		if len(group) > 1 {
			sum.RetryAttemptCount += len(group) - 1
		}
	}
	if sum.TotalPhysicalAttempts != sum.PaidBilledAttempts+sum.KnownRejectedAttempts {
		return sum, fmt.Errorf("physical attempt accounting mismatch: total=%d paid=%d rejected=%d",
			sum.TotalPhysicalAttempts, sum.PaidBilledAttempts, sum.KnownRejectedAttempts)
	}
	if sum.KnownRejectedAttempts < wantMinRejected {
		return sum, fmt.Errorf("known rejected attempts = %d, want >= %d", sum.KnownRejectedAttempts, wantMinRejected)
	}
	if len(ledgerByID) != sum.PaidBilledAttempts {
		return sum, fmt.Errorf("paid SQLite llm_calls count = %d, want %d (must not invent paid row for 429)",
			len(ledgerByID), sum.PaidBilledAttempts)
	}
	if !sum.SawRefresh || sum.ExpectedRefreshNano <= 0 {
		return sum, fmt.Errorf("missing settled PC12 refresh in grouped accounting: saw=%v nano=%d",
			sum.SawRefresh, sum.ExpectedRefreshNano)
	}
	return sum, nil
}

func assertGroupedAccountingNegativeControls(
	t *testing.T,
	snap []observedGroupedAttempt,
	ledgerByID map[string]groupedLedgerRow,
	sessionID string,
	tariff IndependentTariffRates,
) {
	t.Helper()

	// 1. Dropping the failed HTTP 429 attempt must fail verification.
	var droppedFailed []observedGroupedAttempt
	for _, a := range snap {
		if a.usageClass == AttemptUsageKnownRejectedNoBillable {
			continue
		}
		droppedFailed = append(droppedFailed, a)
	}
	if _, err := verifyGroupedAttemptsAccounting(droppedFailed, ledgerByID, sessionID, tariff, 1); err == nil {
		t.Fatal("negative control: dropping failed 429 attempt must fail grouped accounting verification")
	}

	// 2. Duplicating an attempt must fail verification.
	duplicated := append(append([]observedGroupedAttempt(nil), snap...), snap[0])
	if _, err := verifyGroupedAttemptsAccounting(duplicated, ledgerByID, sessionID, tariff, 1); err == nil {
		t.Fatal("negative control: duplicating an attempt must fail grouped accounting verification")
	}

	// 3. Substituting UncertainMissingUsage must fail closed (never zero-cost).
	uncertain := append([]observedGroupedAttempt(nil), snap...)
	mutated := false
	for i := range uncertain {
		if uncertain[i].usageClass == AttemptUsageKnownRejectedNoBillable {
			uncertain[i].usageClass = AttemptUsageUncertainMissing
			mutated = true
			break
		}
	}
	if !mutated {
		t.Fatal("negative control setup: expected a rejected attempt to mutate")
	}
	if _, err := verifyGroupedAttemptsAccounting(uncertain, ledgerByID, sessionID, tariff, 1); err == nil {
		t.Fatal("negative control: UncertainMissingUsage must fail closed rather than defaulting to 0")
	}
}

func newGroupedFailureRetrySimServer(
	clk *promptcachesim.FakeClock,
	sim *promptcachesim.Simulator,
	claudeProf promptcachesim.ResolvedProfile,
	counter promptcachesim.UnitCounter,
	routeID, modelID, toolUseID string,
	outputPerCall int,
) (*httptest.Server, func() []observedGroupedAttempt) {
	var (
		mu                sync.Mutex
		coordAttempts     int
		perLogicalAttempt = make(map[string]int)
		observedAttempts  []observedGroupedAttempt
		discoveryProbes   = make(map[string]int)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Handle legitimate Anthropic model discovery (GET /v1/models or
		// GET /models) explicitly and separately from inference attempts.
		if r.Method == http.MethodGet && (r.URL.Path == "/v1/models" || r.URL.Path == "/models") {
			mu.Lock()
			discoveryProbes[r.Method+" "+r.URL.Path]++
			mu.Unlock()
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": modelID, "type": "model"}},
			})
			return
		}
		// Any other unexpected route/method must fail closed rather than being
		// silently ignored; record it as an unattributed uncertain attempt.
		if r.Method != http.MethodPost || (r.URL.Path != "/v1/messages" && r.URL.Path != "/messages") {
			mu.Lock()
			observedAttempts = append(observedAttempts, observedGroupedAttempt{
				httpStatus: http.StatusNotFound,
				usageClass: AttemptUsageUncertainMissing,
			})
			mu.Unlock()
			http.Error(w, fmt.Sprintf("unexpected route %s %s", r.Method, r.URL.Path), http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		callID, prod, stepIdx, gotRoute := extractRequestCorrelation(r)
		_, rawCallID, hasSep := strings.Cut(callID, ":")
		if !hasSep {
			rawCallID = callID
		}
		_, msgCount, _ := canonicalAnthropicWireJSON(raw)

		// Capture EVERY physical HTTP attempt BEFORE any rejection branch.
		mu.Lock()
		perLogicalAttempt[callID]++
		attemptIdx := perLogicalAttempt[callID]
		attemptN := 0
		if prod == modelcall.ProducerCoordinator {
			coordAttempts++
			attemptN = coordAttempts
		}
		recIdx := len(observedAttempts)
		observedAttempts = append(observedAttempts, observedGroupedAttempt{
			rawCallID:     rawCallID,
			logicalCallID: callID,
			stepIndex:     stepIdx,
			attemptIndex:  attemptIdx,
			producer:      prod,
			routeID:       gotRoute,
			rawBody:       append([]byte(nil), raw...),
			messageCount:  msgCount,
			usageClass:    AttemptUsageUncertainMissing,
		})
		mu.Unlock()

		// Inject a real transient HTTP 429 failure on the first attempt of
		// coordinator call 2 so anthropic.Provider exercises its retry path.
		if prod == modelcall.ProducerCoordinator && attemptN == 2 {
			mu.Lock()
			observedAttempts[recIdx].httpStatus = http.StatusTooManyRequests
			observedAttempts[recIdx].usageClass = AttemptUsageKnownRejectedNoBillable
			mu.Unlock()
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"transient 429"}}`))
			return
		}

		var (
			res  *promptcachesim.SimResult
			sErr error
		)
		isRefresh := prod == modelcall.ProducerRefresh
		if isRefresh {
			actualRoute := strings.TrimSpace(gotRoute)
			if actualRoute == "" || actualRoute != routeID {
				http.Error(w, fmt.Sprintf("refresh route mismatch: got %q want %q", actualRoute, routeID), http.StatusBadRequest)
				return
			}
			parsed, pErr := promptcachesim.ParseAnthropicRequest(raw, claudeProf, counter, promptcachesim.ParseOptions{})
			if pErr != nil {
				http.Error(w, pErr.Error(), http.StatusBadRequest)
				return
			}
			if parsed.Model != modelID {
				http.Error(w, fmt.Sprintf("refresh model mismatch: got %q want %q", parsed.Model, modelID), http.StatusBadRequest)
				return
			}
			res, sErr = sim.Simulate(promptcachesim.SimRequest{
				Namespace: promptcachesim.Namespace{RouteID: actualRoute, Model: parsed.Model},
				Profile:   claudeProf,
				Counter:   counter,
				Parsed:    parsed,
				IsRefresh: true,
			})
		} else {
			res, sErr = simulateAnthropicWireStrict(
				sim, raw, claudeProf, counter,
				promptcachesim.ParseOptions{HasVolatileTail: true},
				gotRoute, routeID, modelID,
			)
		}
		if sErr != nil {
			http.Error(w, sErr.Error(), http.StatusBadRequest)
			return
		}

		outToks := outputPerCall
		var content []map[string]any
		stopReason := "end_turn"
		switch {
		case isRefresh:
			outToks = 0
			content = nil
		case prod == modelcall.ProducerCoordinator && attemptN == 1:
			stopReason = "tool_use"
			content = []map[string]any{{
				"type":  "tool_use",
				"id":    toolUseID,
				"name":  "command",
				"input": map[string]any{"command": "cat gate.txt"},
			}}
		case prod == modelcall.ProducerCoordinator:
			content = []map[string]any{{"type": "text", "text": "GROUPED_PARITY_DONE"}}
		default:
			content = []map[string]any{{"type": "text", "text": "Grouped Session"}}
		}

		mu.Lock()
		observedAttempts[recIdx].httpStatus = http.StatusOK
		observedAttempts[recIdx].usageClass = AttemptUsageKnownBilled
		observedAttempts[recIdx].bins = res.Bins
		observedAttempts[recIdx].outputTokens = outToks
		mu.Unlock()
		clk.Advance(2 * time.Second)

		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          fmt.Sprintf("msg_grouped_%d", stepIdx),
			"type":        "message",
			"role":        "assistant",
			"model":       modelID,
			"content":     content,
			"stop_reason": stopReason,
			"usage": map[string]any{
				"input_tokens":                res.Bins.Uncached,
				"output_tokens":               outToks,
				"cache_read_input_tokens":     res.Bins.Read,
				"cache_creation_input_tokens": res.Bins.TotalWrites(),
				"cache_creation": map[string]any{
					"ephemeral_5m_input_tokens": res.Bins.WriteByTTL[5*time.Minute],
					"ephemeral_1h_input_tokens": res.Bins.WriteByTTL[time.Hour],
				},
			},
		})
	}))
	snapshot := func() []observedGroupedAttempt {
		mu.Lock()
		defer mu.Unlock()
		return append([]observedGroupedAttempt(nil), observedAttempts...)
	}
	return srv, snapshot
}

func runRealGroupedFailureRetryRefreshParity(t *testing.T) {
	t.Helper()
	const (
		routeID       = "pc10-grouped-claude-route"
		modelID       = "claude-sonnet-4-6"
		outputPerCall = 24
		toolUseID     = "toolu_grouped_cmd_1"
	)
	t0 := time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)
	sim := promptcachesim.NewSimulator(clk)
	counter := promptcachesim.NewFixtureCounter("pc10-grouped", func(s string) int { return max(1, len(s)/4) })
	claudePolicy := providerprofile.PromptCachePolicy{
		Profile: "anthropic",
		Mode:    providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
	claudeProf := promptcachesim.ResolveProfile(claudePolicy, promptcachesim.GrammarAnthropicMessages, modelID)
	srv, snapshotAttempts := newGroupedFailureRetrySimServer(
		clk, sim, claudeProf, counter, routeID, modelID, toolUseID, outputPerCall,
	)
	defer srv.Close()

	hostDir := t.TempDir()
	wiring.CleanupBundledRuntime(t, filepath.Join(hostDir, "config"))
	cacheDir := enginepaths.PricingCacheRootUnder(hostDir)
	testutil.FailErr(t, "mkdir pricing cache", os.MkdirAll(cacheDir, 0o750))
	nowUTC := time.Now().UTC()
	diffRatePayload := map[string]any{
		"input_per_1k":          0.003,
		"output_per_1k":         0.015,
		"cache_read_per_1k":     0.0003,
		"cache_write_per_1k":    0.00375,
		"cache_write_1h_per_1k": 0.006,
		"currency":              "USD",
	}
	cacheBytes, err := json.Marshal(map[string]any{
		"format":              2,
		"source_id":           "litellm",
		"fetched_at":          nowUTC.Format(time.RFC3339Nano),
		"source_last_updated": nowUTC.Format(time.RFC3339Nano),
		"status":              "ok",
		"rates": []map[string]any{
			{"kind": "anthropic", "model_id": modelID, "rate": diffRatePayload},
			{"kind": routeID, "model_id": modelID, "rate": diffRatePayload},
		},
	})
	testutil.FailErr(t, "marshal offline litellm cache", err)
	testutil.FailErr(t, "write offline litellm cache", os.WriteFile(filepath.Join(cacheDir, "litellm.json"), cacheBytes, 0o600))

	configDir := filepath.Join(hostDir, "config")
	testutil.FailErr(t, "mkdir pricing config dir", os.MkdirAll(configDir, 0o750))
	pricingYAML := "cost_tracking_enabled: true\nsources:\n  - id: litellm\n    enabled: true\n  - id: models-dev\n    enabled: false\n  - id: ai-pricing-fyi\n    enabled: false\n"
	testutil.FailErr(t, "write offline pricing.yaml", os.WriteFile(filepath.Join(configDir, "pricing.yaml"), []byte(pricingYAML), 0o600))

	t.Setenv("LYCAON_LLM_MOCK", "1")
	h := wiring.BuildForTestAt(t, hostDir, wiring.WithProductionCostPricer(), wiring.WithModelFeedFixture())
	t.Setenv("LYCAON_LLM_MOCK", "0")

	ctx, cancel := context.WithTimeout(h.OwnerCtx(t, context.Background()), 30*time.Second)
	defer cancel()

	patchBody := `{"cost_tracking_enabled":true,"sources":[{"id":"litellm","enabled":true},{"id":"models-dev","enabled":false},{"id":"ai-pricing-fyi","enabled":false}]}`
	patchReq := httptest.NewRequestWithContext(ctx, http.MethodPatch, "/v1/settings/pricing", strings.NewReader(patchBody))
	patchReq.Header.Set("Authorization", "Bearer "+h.APIToken)
	patchReq.Header.Set("Content-Type", "application/json")
	patchW := httptest.NewRecorder()
	h.Server.ServeHTTP(patchW, patchReq)
	if patchW.Code != http.StatusOK {
		t.Fatalf("PATCH pricing status=%d body=%s", patchW.Code, patchW.Body.String())
	}

	llmSvc := h.Sessions.Manager.Coordinator.Model.LLMService
	tracker := h.Sessions.Manager.Coordinator.Model.Cost
	ledger, ok := tracker.(cost.CallLedger)
	if !ok {
		t.Fatalf("production Cost tracker %T does not implement cost.CallLedger", tracker)
	}

	var projectIDMu sync.Mutex
	var activeProjectID string
	mgr := llmSvc.AttachCacheRefresh(ctx, llm.CacheRefreshWiringConfig{
		Clock:           clk,
		TickCh:          make(chan time.Time),
		HandoffTTL:      cacherefresh.DefaultHandoffTTL,
		Horizon:         cacherefresh.DefaultRefreshHorizon,
		LeadTime:        cacherefresh.DefaultRefreshLeadTime,
		Ledger:          ledger,
		Tracker:         tracker,
		SpendSettings:   func(string) (cacherefresh.SpendSettings, int64) { return cacherefresh.SpendSettings{}, 0 },
		ReserveHeadroom: func(string, int64) (func(), bool) { return func() {}, true },
		CurrentScope: func(sessionID, agentID string) cacherefresh.ScopeFingerprint {
			scope := llmSvc.LiveScope(sessionID, agentID)
			if scope.ProviderID == "" || scope.Model == "" {
				return cacherefresh.ScopeFingerprint{}
			}
			projectIDMu.Lock()
			scope.ProjectID = activeProjectID
			projectIDMu.Unlock()
			return scope
		},
		RatesFor: func(providerID, model string) cacherefresh.RateSpec {
			est, eErr := tracker.Estimate(context.Background(), providerID, model, cost.TokenUsage{PromptTokens: 1})
			if eErr != nil || est.RateSnapshot == nil {
				return cacherefresh.RateSpec{}
			}
			r := est.RateSnapshot
			if r.InputPer1K == nil || r.CacheReadPer1K == nil || r.CacheWritePer1K == nil || r.CacheWrite1HPer1K == nil {
				return cacherefresh.RateSpec{}
			}
			rateCopy := *r
			return cacherefresh.RateSpec{
				Known:                    true,
				BaseInputNanoPerToken:    int64(math.Round(*r.InputPer1K * 1e6)),
				CacheReadNanoPerToken:    int64(math.Round(*r.CacheReadPer1K * 1e6)),
				CacheWrite5MNanoPerToken: int64(math.Round(*r.CacheWritePer1K * 1e6)),
				CacheWrite1HNanoPerToken: int64(math.Round(*r.CacheWrite1HPer1K * 1e6)),
				RateSnapshot:             &rateCopy,
				PricingSource:            est.PricingSource,
				PricedAsOf:               est.PricedAsOf,
			}
		},
	})
	if h.Sessions.Manager.Coordinator.Runtime != nil && h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop() != nil {
		h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().SetCacheRefresh(mgr)
	}

	requiresKey := true
	modelEntries := []modelinfo.Entry{{ID: modelID, ContextLength: 131072, ReasoningEffort: "off"}}
	testutil.FailErr(t, "persist grouped provider in catalog", llmSvc.PutProvider(ctx, llm.ProviderEntry{
		ID:             routeID,
		Kind:           "anthropic",
		BaseURL:        srv.URL,
		RequiresAPIKey: &requiresKey,
		Models:         modelEntries,
	}))
	testutil.FailErr(t, "persist grouped provider credential", llmSvc.SetProviderCredential(ctx, routeID, "fixture-key"))

	rawProv := anthropic.New(routeID, srv.URL, "fixture-key", modelEntries).
		WithPromptCache(claudePolicy).
		WithHTTPRetry(providerretry.ProviderHTTPRetry{
			MaxRetries:  1,
			MaxWaitMs:   5,
			BackoffMs:   []int{1},
			Statuses:    []int{http.StatusTooManyRequests},
			WaitHeaders: []string{"retry-after"},
		}).
		WithHTTPClient(&http.Client{Transport: &correlationRoundTripper{base: http.DefaultTransport}})
	t.Cleanup(rawProv.CloseIdleConnections)
	regProv := &pc10CorrelatingAnthropicProvider{
		Provider:         rawProv,
		routeID:          routeID,
		modelID:          modelID,
		bootID:           "pc10-grouped-boot1",
		preserveThinking: true,
	}
	testutil.FailErr(t, "register grouped anthropic provider", llmSvc.Registry.Register(regProv))
	testutil.FailErr(t, "bind global model policy to grouped route", llmSvc.Policy.PutGlobal(llm.ModelPolicy{
		Coordinator: llm.ModelRef{ProviderID: routeID, Model: modelID},
		Lite:        llm.ModelRef{ProviderID: routeID, Model: modelID},
	}))

	workspaceDir := t.TempDir()

	askMode := api.SessionModeAsk
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{
		Mode:       &askMode,
		ProviderID: routeID,
		Model:      modelID,
	}, workspaceDir)
	testutil.FailErr(t, "create grouped ask session", err)
	_, err = h.Store.Sessions.UpdateTitleIfUnset(ctx, sess.ID, "Grouped Parity Session")
	testutil.FailErr(t, "set grouped session title", err)
	projectIDMu.Lock()
	activeProjectID = sess.ProjectID
	projectIDMu.Unlock()

	priorBody := strings.Repeat("canonical prior context segment ", 200)
	testutil.FailErr(t, "seed prior history", h.Store.Transcript.AppendMessages(ctx, sess.ID,
		api.Message{ID: "grouped-prior-1", Role: api.MessageRoleUser, Content: priorBody},
		api.Message{ID: "grouped-prior-2", Role: api.MessageRoleAssistant, Content: priorBody},
	))

	// Create a FIFO after session setup so cat gate.txt holds the turn open in a
	// real mid-turn local-process wait before OnTurnComplete cancels handoffs.
	gatePath := filepath.Join(workspaceDir, "gate.txt")
	testutil.FailErr(t, "mkfifo gate.txt", syscall.Mkfifo(gatePath, 0o600))

	promptErrCh := make(chan error, 1)
	go func() {
		_, pErr := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Inspect gate.txt with command.")
		promptErrCh <- pErr
	}()

	type gateOpenResult struct {
		f   *os.File
		err error
	}
	gateOpenCh := make(chan gateOpenResult, 1)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		f, oErr := os.OpenFile(gatePath, os.O_WRONLY, 0)
		gateOpenCh <- gateOpenResult{f: f, err: oErr}
	}()

	var gateW *os.File
	gateClosed := atomic.Bool{}
	t.Cleanup(func() {
		// Keep a non-blocking reader open until the writer goroutine exits so
		// any blocked O_WRONLY opener unblocks deterministically, then drain
		// gateOpenCh and close any unconsumed writer FD.
		var dummyR *os.File
		select {
		case <-writerDone:
		default:
			if r, oErr := os.OpenFile(gatePath, os.O_RDONLY|syscall.O_NONBLOCK, 0); oErr == nil {
				dummyR = r
			}
			<-writerDone
		}
		select {
		case res := <-gateOpenCh:
			if res.f != nil {
				_ = res.f.Close()
			}
		default:
		}
		if gateW != nil && !gateClosed.Swap(true) {
			_ = gateW.Close()
		}
		if dummyR != nil {
			_ = dummyR.Close()
		}
	})

	select {
	case res := <-gateOpenCh:
		testutil.FailErr(t, "open gate.txt FIFO writer", res.err)
		gateW = res.f
	case pErr := <-promptErrCh:
		t.Fatalf("prompt exited before command opened gate.txt: %v", pErr)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for command to open gate.txt: %v", ctx.Err())
	}

	// Coordinator call 1 finished and cat gate.txt is actively blocked mid-turn.
	// Transfer the live foreground handoff once and execute a real PC12 refresh.
	coordAgentID := regProv.lastCoordAgentID()
	if !llmSvc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: sess.ID,
		AgentID:   coordAgentID,
		LeaseID:   "pc10-grouped-park-1",
		Triggers:  []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		if !gateClosed.Swap(true) {
			_ = gateW.Close()
		}
		t.Fatalf("TransferToPark failed for (session=%s agent=%s)", sess.ID, coordAgentID)
	}
	clk.Advance(4*time.Minute + 35*time.Second)
	refreshOut := llmSvc.CacheRefresh.Step(ctx, sess.ID, coordAgentID)
	_, writeErr := gateW.WriteString("package sample\n\nfunc Anchor() string { return \"ok\" }\n")
	var closeErr error
	if !gateClosed.Swap(true) {
		closeErr = gateW.Close()
	}
	testutil.FailErr(t, "write gate.txt payload", writeErr)
	testutil.FailErr(t, "close gate.txt writer", closeErr)
	if !refreshOut.Attempted || !refreshOut.Succeeded || refreshOut.CallID == "" {
		t.Fatalf("expected real PC12 refresh to succeed, got %+v", refreshOut)
	}

	select {
	case pErr := <-promptErrCh:
		testutil.FailErr(t, "submit grouped prompt", pErr)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for grouped prompt to finish: %v", ctx.Err())
	}

	settled := false
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		msgs, lErr := h.Store.Transcript.GetMessages(ctx, sess.ID)
		testutil.FailErr(t, "get transcript", lErr)
		for _, m := range msgs {
			if m.Role == api.MessageRoleAssistant && strings.Contains(m.Content, "GROUPED_PARITY_DONE") {
				settled = true
				break
			}
		}
		if settled {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !settled {
		t.Fatal("grouped parity workload did not settle after 429 retry")
	}

	sqlDB, err := db.Open(filepath.Join(hostDir, "wiring-test.db"))
	testutil.FailErr(t, "open wiring-test.db", err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	queryLedgerByID := func() map[string]groupedLedgerRow {
		rows, qErr := sqlDB.QueryContext(ctx, `
			SELECT id, COALESCE(session_id, ''), caller, status, prompt_tokens, completion_tokens, cache_read_tokens,
			       cache_write_tokens, cache_write_1h_tokens, COALESCE(estimated_nano_usd, 0),
			       unpriced, rate_snapshot
			FROM llm_calls
			WHERE project_id = ?
		`, sess.ProjectID)
		testutil.FailErr(t, "query llm_calls", qErr)
		defer rows.Close()
		out := make(map[string]groupedLedgerRow)
		for rows.Next() {
			var r LedgerCallReceipt
			var sid string
			testutil.FailErr(t, "scan llm_calls row", rows.Scan(
				&r.ID, &sid, &r.Caller, &r.Status, &r.PromptTokens, &r.CompletionTokens,
				&r.CacheReadTokens, &r.CacheWriteTokens, &r.CacheWrite1HTokens,
				&r.EstimatedNanoUSD, &r.Unpriced, &r.RateSnapshotJSON,
			))
			out[r.ID] = groupedLedgerRow{receipt: r, sessionID: sid}
		}
		testutil.FailErr(t, "iterate llm_calls", rows.Err())
		return out
	}

	var ledgerByID map[string]groupedLedgerRow
	var snap []observedGroupedAttempt
	settleDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(settleDeadline) {
		snap = snapshotAttempts()
		ledgerByID = queryLedgerByID()
		allSettled := len(snap) >= 4
		for _, a := range snap {
			if a.usageClass == AttemptUsageUncertainMissing {
				allSettled = false
				break
			}
			if a.usageClass != AttemptUsageKnownBilled {
				continue
			}
			entry, exists := ledgerByID[a.rawCallID]
			if !exists || entry.receipt.Status != "reported" {
				allSettled = false
				break
			}
		}
		for _, entry := range ledgerByID {
			if entry.receipt.Status != "reported" {
				allSettled = false
				break
			}
		}
		if allSettled {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	diffTariff, err := ParseIndependentTariffRates("0.003", "0.00375", "0.006", "0.0003", "0.015")
	testutil.FailErr(t, "parse differentiated tariff", err)

	summary, err := verifyGroupedAttemptsAccounting(snap, ledgerByID, sess.ID, diffTariff, 1)
	testutil.FailErr(t, "verify grouped attempts accounting", err)
	if summary.KnownRejectedAttempts != 1 || summary.RetryAttemptCount != 1 {
		t.Fatalf("expected 1 known rejected 429 attempt and 1 retry, got %+v", summary)
	}
	if summary.TotalPhysicalAttempts != summary.PaidBilledAttempts+1 {
		t.Fatalf("expected total physical attempts = paid+1, got %+v", summary)
	}

	assertGroupedAccountingNegativeControls(t, snap, ledgerByID, sess.ID, diffTariff)

	sessSummary, err := tracker.Summary(ctx, api.CostScopeSession, sess.ID, "")
	testutil.FailErr(t, "grouped session CostSummary", err)
	if sessSummary.EstimateCoverage != api.CostEstimateComplete || sessSummary.EstimatedNanoUsd != summary.ExpectedSessionNano {
		t.Fatalf("grouped session CostSummary = (coverage=%s nano=%d) want (complete, %d)",
			sessSummary.EstimateCoverage, sessSummary.EstimatedNanoUsd, summary.ExpectedSessionNano)
	}
	if sessSummary.CacheRefresh == nil || sessSummary.CacheRefresh.EstimatedNanoUsd != summary.ExpectedRefreshNano {
		t.Fatalf("grouped session CacheRefresh breakdown = %+v want %d nanoUSD",
			sessSummary.CacheRefresh, summary.ExpectedRefreshNano)
	}
	projSummary, err := tracker.Summary(ctx, api.CostScopeProject, "", sess.ProjectID)
	testutil.FailErr(t, "grouped project CostSummary", err)
	if projSummary.EstimateCoverage != api.CostEstimateComplete || projSummary.EstimatedNanoUsd != summary.ExpectedProjectNano {
		t.Fatalf("grouped project CostSummary = (coverage=%s nano=%d) want (complete, %d)",
			projSummary.EstimateCoverage, projSummary.EstimatedNanoUsd, summary.ExpectedProjectNano)
	}
}
