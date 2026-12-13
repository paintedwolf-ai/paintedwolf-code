package promptcache

import (
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

const (
	// AttributionUnknown labels base-capture writes whose source provenance is
	// absent on the baseline branch (PC11 requirement).
	AttributionUnknown = "unknown"

	// EvidenceLabelModeledOffline and EvidenceLabelHistoricalSample keep
	// deterministic modeled numbers distinct from historical live samples
	// (Decision 005).
	EvidenceLabelModeledOffline   = "modeled_offline_deterministic"
	EvidenceLabelHistoricalSample = "historical_live_evidence_unverified_baseline"
)

// HistoricalEvidenceShape records the published November sample shape from
// evidence.md so offline paired runs can compare structural behavior without
// claiming live dollar savings.
type HistoricalEvidenceShape struct {
	SampleLabel          string
	TotalCalls           int
	TotalInputTokens     int
	TotalReadTokens      int
	TotalWrittenTokens   int
	WriteSharePct        int
	MedianBreakGapCalls  int
	VolatileTailBytesMed int
	IdleExpiryCalls      int
}

// DefaultHistoricalEvidenceShape returns the documented 645-call Opus 5.5
// sample shape (c1abaa1a / 20261123T032523Z).
func DefaultHistoricalEvidenceShape() HistoricalEvidenceShape {
	return HistoricalEvidenceShape{
		SampleLabel:          "c1abaa1a_20261123T032523Z_opus55_645calls",
		TotalCalls:           645,
		TotalInputTokens:     75414208,
		TotalReadTokens:      59774652,
		TotalWrittenTokens:   15636976,
		WriteSharePct:        87,
		MedianBreakGapCalls:  3,
		VolatileTailBytesMed: 38987,
		IdleExpiryCalls:      16,
	}
}

// PairedBlockedEgress mirrors the fail-closed loopback guard record emitted by
// test/prompt-cache-base-paired.
type PairedBlockedEgress struct {
	Layer  string `json:"layer"`
	Method string `json:"method"`
	Target string `json:"target"`
}

// PairedCompletionEvidence mirrors the independent work-completion record
// persisted by test/prompt-cache-base-paired before teardown.
type PairedCompletionEvidence struct {
	FilesRead              int  `json:"files_read"`
	WriteVerified          bool `json:"write_verified"`
	WorkerJobsCompleted    int  `json:"worker_jobs_completed"`
	PeakWorkerOverlap      int  `json:"peak_worker_overlap"`
	WorkerPayloadsVerified bool `json:"worker_payloads_verified"`
	RestartBootsCompleted  int  `json:"restart_boots_completed"`
	RecallStep1IndexOK     bool `json:"recall_step1_index_ok"`
	RecallStep2RecordOK    bool `json:"recall_step2_record_ok"`
	RecallSentinelOnWire   bool `json:"recall_sentinel_on_wire"`
	RecallSourceVerified   bool `json:"recall_source_verified"`
}

// PairedCapturedExchange mirrors one wire exchange captured by
// test/prompt-cache-base-paired, plus optional provenance fields present on
// candidate captures.
type PairedCapturedExchange struct {
	Sequence        int                 `json:"sequence"`
	Timestamp       string              `json:"timestamp"`
	Method          string              `json:"method"`
	Path            string              `json:"path"`
	Route           string              `json:"route"`
	RouteID         string              `json:"route_id"`
	Model           string              `json:"model"`
	Producer        string              `json:"producer"`
	Purpose         string              `json:"purpose,omitempty"`
	LogicalID       string              `json:"logical_id"`
	SessionID       string              `json:"session_id,omitempty"`
	ParentSessionID string              `json:"parent_session_id,omitempty"`
	StepIndex       int                 `json:"step_index"`
	Host            string              `json:"host"`
	RemoteAddr      string              `json:"remote_addr"`
	Headers         map[string][]string `json:"headers"`
	RawBody         json.RawMessage     `json:"raw_body,omitempty"`
	BodySHA256      string              `json:"body_sha256,omitempty"`
	StatusCode      int                 `json:"status_code"`

	// Optional candidate-side provenance fields; absent on baseline captures.
	PrimaryCause     string `json:"primary_cause,omitempty"`
	HasVolatileTail  bool   `json:"has_volatile_tail,omitempty"`
	SourceProvenance bool   `json:"source_provenance,omitempty"`
}

// PairedCaptureSummary mirrors the summary header persisted by
// test/prompt-cache-base-paired.
type PairedCaptureSummary struct {
	CellID               string                   `json:"cell_id"`
	Workload             string                   `json:"workload"`
	WindowMode           string                   `json:"window_mode"`
	WindowTokens         int                      `json:"window_tokens"`
	WindowSource         string                   `json:"window_source"`
	Route                string                   `json:"route"`
	RouteID              string                   `json:"route_id"`
	Model                string                   `json:"model"`
	DeciderMode          string                   `json:"decider_mode"`
	Outcome              string                   `json:"outcome"`
	IncomparableReason   string                   `json:"incomparable_reason,omitempty"`
	TotalExchanges       int                      `json:"total_exchanges"`
	CoordinatorCalls     int                      `json:"coordinator_calls"`
	WorkerCalls          int                      `json:"worker_calls"`
	UtilityCalls         int                      `json:"utility_calls"`
	FirstCoordTools      int                      `json:"first_coord_tools"`
	Boot1PostBootBlocked int                      `json:"boot1_post_boot_blocked"`
	Boot2PostBootBlocked int                      `json:"boot2_post_boot_blocked"`
	PostBootBlocked      int                      `json:"post_boot_blocked"`
	BlockedEgress        []PairedBlockedEgress    `json:"blocked_egress,omitempty"`
	Completion           PairedCompletionEvidence `json:"completion"`
}

// PairedCaptureReceipt is the top-level JSON artifact produced by
// test/prompt-cache-base-paired and candidate capture runs.
type PairedCaptureReceipt struct {
	Summary   PairedCaptureSummary     `json:"summary"`
	Exchanges []PairedCapturedExchange `json:"exchanges"`
}

// PairedSideMetrics summarizes independent offline accounting for one side
// (baseline or candidate) under a shared simulator, counter, and price table.
type PairedSideMetrics struct {
	ExchangesEvaluated     int
	Bins                   promptcachesim.BillingBins
	Cost                   promptcachesim.CostReport
	ReadNumerator          int
	ReadDenominator        int
	ReadRatio              *big.Rat
	WriteAmpNumerator      int
	WriteAmpDenominator    int
	WriteAmpRatio          *big.Rat
	ByCauseWrites          map[string]int
	ByCauseCalls           map[string]int
	VolatileTailViolations int
	HasSourceProvenance    bool
	CompletedWork          PairedCompletionEvidence
	SemanticCorrectnessOK  bool
}

// PairedEvidenceShapeComparison contrasts offline modeled write/read structure
// against the historical evidence.md shape without claiming live dollar savings.
type PairedEvidenceShapeComparison struct {
	Historical            HistoricalEvidenceShape
	HistoricalLabel       string
	BaseWriteSharePct     float64
	CandidateWriteShare   float64
	HistoricalDollarClaim string
}

// PairedComparisonReport is the complete PC11 paired offline qualification
// report for one baseline/candidate scenario pair.
type PairedComparisonReport struct {
	CellID             string
	ScopeLabel         string
	EvidenceLabel      string
	CounterIdentity    string
	PriceScheduleName  string
	Unknowns           []string
	Base               PairedSideMetrics
	Candidate          PairedSideMetrics
	ModeledCostDelta   *big.Rat // Candidate - Base in base-input-equivalent units
	ByCauseWriteDeltas map[string]int
	EquivalentWork     bool
	EvidenceShape      PairedEvidenceShapeComparison
}

// LoadPairedCaptureReceipt reads and decodes a JSON capture receipt from disk.
func LoadPairedCaptureReceipt(path string) (PairedCaptureReceipt, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return PairedCaptureReceipt{}, fmt.Errorf("read paired capture %q: %w", path, err)
	}
	var receipt PairedCaptureReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return PairedCaptureReceipt{}, fmt.Errorf("decode paired capture %q: %w", path, err)
	}
	return receipt, nil
}

// ComparePairedCaptures runs both baseline and candidate wire captures through
// the exact same simulator profile, token counter, and price schedule.
func ComparePairedCaptures(
	base PairedCaptureReceipt,
	candidate PairedCaptureReceipt,
	profile promptcachesim.ResolvedProfile,
	counter promptcachesim.UnitCounter,
) (PairedComparisonReport, error) {
	baseMetrics, err := evaluatePairedSide(base, profile, counter, "base")
	if err != nil {
		return PairedComparisonReport{}, fmt.Errorf("evaluate base capture: %w", err)
	}
	candMetrics, err := evaluatePairedSide(candidate, profile, counter, "candidate")
	if err != nil {
		return PairedComparisonReport{}, fmt.Errorf("evaluate candidate capture: %w", err)
	}

	unknowns := []string{
		"modeled_token_estimator_proxy_not_provider_billed_tokens",
		"provider_replica_eviction_unobserved_offline",
	}
	if !baseMetrics.HasSourceProvenance {
		unknowns = append(unknowns, "base_lacks_source_provenance_attributed_as_unknown")
	}
	if !candMetrics.HasSourceProvenance {
		unknowns = append(unknowns, "candidate_lacks_source_provenance_attributed_as_unknown")
	}

	deltas := make(map[string]int)
	for cause, tokens := range baseMetrics.ByCauseWrites {
		deltas[cause] -= tokens
	}
	for cause, tokens := range candMetrics.ByCauseWrites {
		deltas[cause] += tokens
	}

	var costDelta *big.Rat
	if !baseMetrics.Cost.Unpriced && !candMetrics.Cost.Unpriced &&
		baseMetrics.Cost.BaseEquivalent != nil && candMetrics.Cost.BaseEquivalent != nil {
		costDelta = new(big.Rat).Sub(candMetrics.Cost.BaseEquivalent, baseMetrics.Cost.BaseEquivalent)
	}

	cellID := candidate.Summary.CellID
	if cellID == "" {
		cellID = base.Summary.CellID
	}
	equivalentWork := baseMetrics.SemanticCorrectnessOK &&
		candMetrics.SemanticCorrectnessOK &&
		baseMetrics.CompletedWork == candMetrics.CompletedWork

	return PairedComparisonReport{
		CellID:             cellID,
		ScopeLabel:         fmt.Sprintf("%s/%s/%s", candidate.Summary.Workload, candidate.Summary.Route, candidate.Summary.WindowMode),
		EvidenceLabel:      EvidenceLabelModeledOffline,
		CounterIdentity:    counter.Identity,
		PriceScheduleName:  profile.PriceSchedule.Name,
		Unknowns:           unknowns,
		Base:               baseMetrics,
		Candidate:          candMetrics,
		ModeledCostDelta:   costDelta,
		ByCauseWriteDeltas: deltas,
		EquivalentWork:     equivalentWork,
		EvidenceShape: PairedEvidenceShapeComparison{
			Historical:            DefaultHistoricalEvidenceShape(),
			HistoricalLabel:       EvidenceLabelHistoricalSample,
			BaseWriteSharePct:     writeCostSharePct(baseMetrics.Bins, profile.PriceSchedule),
			CandidateWriteShare:   writeCostSharePct(candMetrics.Bins, profile.PriceSchedule),
			HistoricalDollarClaim: "historical_dollar_savings_require_actual_usage_evidence",
		},
	}, nil
}

func evaluatePairedSide(
	receipt PairedCaptureReceipt,
	profile promptcachesim.ResolvedProfile,
	counter promptcachesim.UnitCounter,
	sideTag string,
) (PairedSideMetrics, error) {
	clock := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	sim := promptcachesim.NewSimulator(clock)

	metrics := PairedSideMetrics{
		Bins: promptcachesim.BillingBins{
			WriteByTTL: make(map[time.Duration]int),
		},
		ByCauseWrites:         make(map[string]int),
		ByCauseCalls:          make(map[string]int),
		CompletedWork:         receipt.Summary.Completion,
		SemanticCorrectnessOK: isPairedCompletionValid(receipt.Summary),
	}

	var costs []promptcachesim.CostReport
	prevTotalInput := 0

	for i, ex := range receipt.Exchanges {
		if len(ex.RawBody) == 0 {
			continue
		}
		if ex.SourceProvenance || ex.PrimaryCause != "" {
			metrics.HasSourceProvenance = true
		}
		parseOpts := promptcachesim.ParseOptions{HasVolatileTail: ex.HasVolatileTail}
		parsed, err := promptcachesim.ParseAnthropicRequest(ex.RawBody, profile, counter, parseOpts)
		if err != nil {
			return PairedSideMetrics{}, fmt.Errorf("%s exchange[%d]: %w", sideTag, i, err)
		}
		for _, v := range parsed.Violations {
			if v.Code == "marker_covers_volatile_tail" {
				metrics.VolatileTailViolations++
			}
		}

		reqTime := clock.Now()
		if ex.Timestamp != "" {
			if parsedTS, parseErr := time.Parse(time.RFC3339Nano, ex.Timestamp); parseErr == nil {
				reqTime = parsedTS
			}
		}
		ns := promptcachesim.Namespace{
			RouteID:        ex.RouteID,
			Endpoint:       ex.Host,
			Model:          parsed.Model,
			AccountScope:   sideTag,
			WorkspaceScope: receipt.Summary.CellID,
			ControlsDigest: parsed.ControlsDigest,
		}
		simRes, err := sim.Simulate(promptcachesim.SimRequest{
			Namespace: ns,
			Profile:   profile,
			Counter:   counter,
			Parsed:    parsed,
			Timing: promptcachesim.RequestTiming{
				Start:    reqTime,
				Access:   reqTime,
				Publish:  reqTime.Add(10 * time.Millisecond),
				Complete: reqTime.Add(20 * time.Millisecond),
			},
		})
		if err != nil {
			return PairedSideMetrics{}, fmt.Errorf("%s exchange[%d] simulate: %w", sideTag, i, err)
		}
		if err := simRes.Bins.VerifyConservation(); err != nil {
			return PairedSideMetrics{}, fmt.Errorf("%s exchange[%d] conservation: %w", sideTag, i, err)
		}

		metrics.ExchangesEvaluated++
		metrics.Bins.TotalInput += simRes.Bins.TotalInput
		metrics.Bins.Read += simRes.Bins.Read
		metrics.Bins.Uncached += simRes.Bins.Uncached
		for ttl, n := range simRes.Bins.WriteByTTL {
			metrics.Bins.WriteByTTL[ttl] += n
		}
		costs = append(costs, simRes.Cost)

		// Numerator/denominator for read ratio (reads over eligible prior demand)
		// and physical write amplification (warm written over positive new growth).
		if i > 0 && prevTotalInput > 0 {
			metrics.ReadNumerator += simRes.Bins.Read
			metrics.ReadDenominator += prevTotalInput
			growth := simRes.Bins.TotalInput - prevTotalInput
			if growth > 0 {
				metrics.WriteAmpNumerator += simRes.Bins.TotalWrites()
				metrics.WriteAmpDenominator += growth
			}
		}
		prevTotalInput = simRes.Bins.TotalInput

		cause := AttributionUnknown
		if ex.SourceProvenance && ex.PrimaryCause != "" {
			cause = ex.PrimaryCause
		}
		metrics.ByCauseCalls[cause]++
		metrics.ByCauseWrites[cause] += simRes.Bins.TotalWrites()
		clock.Advance(2 * time.Second)
	}

	if err := metrics.Bins.VerifyConservation(); err != nil {
		return PairedSideMetrics{}, fmt.Errorf("%s aggregate conservation: %w", sideTag, err)
	}
	metrics.Cost = promptcachesim.SumCosts(costs...)
	if metrics.ReadDenominator > 0 {
		metrics.ReadRatio = big.NewRat(int64(metrics.ReadNumerator), int64(metrics.ReadDenominator))
	}
	if metrics.WriteAmpDenominator > 0 {
		metrics.WriteAmpRatio = big.NewRat(int64(metrics.WriteAmpNumerator), int64(metrics.WriteAmpDenominator))
	}
	return metrics, nil
}

func isPairedCompletionValid(s PairedCaptureSummary) bool {
	if s.Outcome != "complete" || s.PostBootBlocked > 0 {
		return false
	}
	return s.Completion.FilesRead > 0 && s.Completion.WriteVerified
}

func writeCostSharePct(bins promptcachesim.BillingBins, sched promptcachesim.PriceSchedule) float64 {
	totalReport, err := promptcachesim.ComputeCost(bins, sched)
	if err != nil || totalReport.Unpriced || totalReport.BaseEquivalent == nil || totalReport.BaseEquivalent.Sign() <= 0 {
		return 0
	}
	writeOnly := promptcachesim.BillingBins{
		TotalInput: bins.TotalWrites(),
		WriteByTTL: bins.WriteByTTL,
	}
	writeReport, err := promptcachesim.ComputeCost(writeOnly, sched)
	if err != nil || writeReport.Unpriced || writeReport.BaseEquivalent == nil {
		return 0
	}
	ratio := new(big.Rat).Quo(writeReport.BaseEquivalent, totalReport.BaseEquivalent)
	pct, _ := new(big.Rat).Mul(ratio, big.NewRat(100, 1)).Float64()
	return pct
}

func mustDirectClaudeProfile(t *testing.T, sched promptcachesim.PriceSchedule) promptcachesim.ResolvedProfile {
	t.Helper()
	policy := providerprofile.PromptCachePolicy{
		Profile: "anthropic-direct",
		Mode:    providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
	return promptcachesim.ResolveProfile(
		policy,
		promptcachesim.GrammarAnthropicMessages,
		"claude-opus-4-6",
		promptcachesim.WithPriceSchedule(sched),
		promptcachesim.WithTokenBounds(promptcachesim.TokenBounds{
			MinEligible: 64,
			Known:       true,
			Source:      "pc11-deterministic-fixture",
		}),
	)
}

func buildAnthropicWireJSON(t *testing.T, standing string, history []string, tail string, markTail bool) json.RawMessage {
	t.Helper()
	type cc struct {
		Type string `json:"type"`
		TTL  string `json:"ttl,omitempty"`
	}
	type block struct {
		Type         string `json:"type"`
		Text         string `json:"text"`
		CacheControl *cc    `json:"cache_control,omitempty"`
	}
	type msg struct {
		Role    string  `json:"role"`
		Content []block `json:"content"`
	}
	msgs := make([]msg, 0, len(history)+1)
	for i, h := range history {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		b := block{Type: "text", Text: h}
		if i == len(history)-1 && !markTail {
			b.CacheControl = &cc{Type: "ephemeral", TTL: "5m"}
		}
		msgs = append(msgs, msg{Role: role, Content: []block{b}})
	}
	if tail != "" {
		tb := block{Type: "text", Text: tail}
		if markTail {
			tb.CacheControl = &cc{Type: "ephemeral", TTL: "5m"}
		}
		msgs = append(msgs, msg{Role: "user", Content: []block{tb}})
	}
	payload := map[string]any{
		"model": "claude-opus-4-6",
		"system": []block{{
			Type:         "text",
			Text:         standing,
			CacheControl: &cc{Type: "ephemeral", TTL: "1h"},
		}},
		"messages": msgs,
	}
	raw, err := json.Marshal(payload)
	testutil.FailErr(t, "marshal anthropic wire JSON", err)
	return raw
}

func TestPC11PairedBaselineVsCandidateComparison(t *testing.T) {
	sched := mustSyntheticTariff(t)
	profile := mustDirectClaudeProfile(t, sched)
	counter := promptcachesim.NewFixtureCounter("pc11-word-counter", func(s string) int {
		return len(strings.Fields(s))
	})

	standing := strings.Repeat("standing ", 120)
	h1 := strings.Repeat("turn1 ", 80)
	h2 := strings.Repeat("turn2 ", 80)
	h3 := strings.Repeat("turn3 ", 80)
	tail1 := strings.Repeat("tailA ", 60)
	tail2 := strings.Repeat("tailB ", 60)
	tail3 := strings.Repeat("tailC ", 60)

	baseCompletion := PairedCompletionEvidence{
		FilesRead:            3,
		WriteVerified:        true,
		RecallStep1IndexOK:   true,
		RecallStep2RecordOK:  true,
		RecallSourceVerified: true,
	}

	// Baseline lacks source provenance, marks volatile tail, and mutates history
	// on call 3 to mirror pre-fix churn.
	baseReceipt := PairedCaptureReceipt{
		Summary: PairedCaptureSummary{
			CellID:           "impl-auto-200k-anthropic",
			Workload:         "implementation_long",
			WindowMode:       "auto",
			WindowTokens:     200000,
			Route:            "anthropic",
			RouteID:          "anthropic-direct",
			Model:            "claude-opus-4-6",
			Outcome:          "complete",
			TotalExchanges:   3,
			CoordinatorCalls: 3,
			Completion:       baseCompletion,
		},
		Exchanges: []PairedCapturedExchange{
			{
				Sequence: 1, Timestamp: "2026-12-13T12:00:00Z", Route: "anthropic", RouteID: "anthropic-direct",
				Model: "claude-opus-4-6", Producer: "coordinator", Host: "127.0.0.1:1", StatusCode: 200,
				HasVolatileTail: true, RawBody: buildAnthropicWireJSON(t, standing, []string{h1}, tail1, true),
			},
			{
				Sequence: 2, Timestamp: "2026-12-13T12:00:05Z", Route: "anthropic", RouteID: "anthropic-direct",
				Model: "claude-opus-4-6", Producer: "coordinator", Host: "127.0.0.1:1", StatusCode: 200,
				HasVolatileTail: true, RawBody: buildAnthropicWireJSON(t, standing, []string{h1, h2}, tail2, true),
			},
			{
				Sequence: 3, Timestamp: "2026-12-13T12:00:10Z", Route: "anthropic", RouteID: "anthropic-direct",
				Model: "claude-opus-4-6", Producer: "coordinator", Host: "127.0.0.1:1", StatusCode: 200,
				HasVolatileTail: true, RawBody: buildAnthropicWireJSON(t, standing, []string{h1 + "mutated ", h2, h3}, tail3, true),
			},
		},
	}

	// Candidate supplies source provenance, leaves volatile tail unmarked, and
	// preserves append-only history across all 3 calls.
	candReceipt := PairedCaptureReceipt{
		Summary: baseReceipt.Summary,
		Exchanges: []PairedCapturedExchange{
			{
				Sequence: 1, Timestamp: "2026-12-13T12:00:00Z", Route: "anthropic", RouteID: "anthropic-direct",
				Model: "claude-opus-4-6", Producer: "coordinator", Host: "127.0.0.1:1", StatusCode: 200,
				HasVolatileTail: true, SourceProvenance: true, PrimaryCause: "first_request",
				RawBody: buildAnthropicWireJSON(t, standing, []string{h1}, tail1, false),
			},
			{
				Sequence: 2, Timestamp: "2026-12-13T12:00:05Z", Route: "anthropic", RouteID: "anthropic-direct",
				Model: "claude-opus-4-6", Producer: "coordinator", Host: "127.0.0.1:1", StatusCode: 200,
				HasVolatileTail: true, SourceProvenance: true, PrimaryCause: "history_appended",
				RawBody: buildAnthropicWireJSON(t, standing, []string{h1, h2}, tail2, false),
			},
			{
				Sequence: 3, Timestamp: "2026-12-13T12:00:10Z", Route: "anthropic", RouteID: "anthropic-direct",
				Model: "claude-opus-4-6", Producer: "coordinator", Host: "127.0.0.1:1", StatusCode: 200,
				HasVolatileTail: true, SourceProvenance: true, PrimaryCause: "history_appended",
				RawBody: buildAnthropicWireJSON(t, standing, []string{h1, h2, h3}, tail3, false),
			},
		},
	}

	// Round-trip both captures through JSON files via LoadPairedCaptureReceipt.
	dir := t.TempDir()
	basePath := filepath.Join(dir, "base.json")
	candPath := filepath.Join(dir, "candidate.json")
	baseBytes, err := json.Marshal(baseReceipt)
	testutil.FailErr(t, "marshal base capture", err)
	candBytes, err := json.Marshal(candReceipt)
	testutil.FailErr(t, "marshal candidate capture", err)
	testutil.FailErr(t, "write base capture", os.WriteFile(basePath, baseBytes, 0o600))
	testutil.FailErr(t, "write candidate capture", os.WriteFile(candPath, candBytes, 0o600))

	loadedBase, err := LoadPairedCaptureReceipt(basePath)
	testutil.FailErr(t, "load base capture", err)
	loadedCand, err := LoadPairedCaptureReceipt(candPath)
	testutil.FailErr(t, "load candidate capture", err)

	report, err := ComparePairedCaptures(loadedBase, loadedCand, profile, counter)
	testutil.FailErr(t, "compare paired captures", err)

	if !report.EquivalentWork {
		t.Fatalf("expected equivalent completed work, got base=%+v cand=%+v", report.Base.CompletedWork, report.Candidate.CompletedWork)
	}
	if report.EvidenceLabel != EvidenceLabelModeledOffline {
		t.Fatalf("evidence label = %q want %q", report.EvidenceLabel, EvidenceLabelModeledOffline)
	}
	if report.Base.HasSourceProvenance {
		t.Fatal("expected base capture to report absent source provenance")
	}
	if !slices.Contains(report.Unknowns, "base_lacks_source_provenance_attributed_as_unknown") {
		t.Fatalf("expected unknown base provenance label in unknowns=%v", report.Unknowns)
	}
	if report.Base.ByCauseWrites[AttributionUnknown] == 0 {
		t.Fatalf("expected base writes attributed to %q, got %+v", AttributionUnknown, report.Base.ByCauseWrites)
	}
	if report.Base.VolatileTailViolations != 3 || report.Candidate.VolatileTailViolations != 0 {
		t.Fatalf("volatile tail violations base=%d cand=%d want 3/0",
			report.Base.VolatileTailViolations, report.Candidate.VolatileTailViolations)
	}
	if report.ModeledCostDelta == nil || report.ModeledCostDelta.Sign() >= 0 {
		t.Fatalf("expected candidate modeled cost strictly below base, delta=%v", report.ModeledCostDelta)
	}
	if report.Candidate.ReadRatio == nil || report.Base.ReadRatio == nil {
		t.Fatalf("expected non-nil read ratios, base=%v cand=%v", report.Base.ReadRatio, report.Candidate.ReadRatio)
	}
	if report.Candidate.ReadRatio.Cmp(report.Base.ReadRatio) <= 0 {
		t.Fatalf("expected candidate read ratio (%s) > base (%s)",
			report.Candidate.ReadRatio.RatString(), report.Base.ReadRatio.RatString())
	}
	if report.EvidenceShape.Historical.TotalCalls != 645 || report.EvidenceShape.HistoricalLabel != EvidenceLabelHistoricalSample {
		t.Fatalf("unexpected historical evidence shape metadata: %+v", report.EvidenceShape)
	}
}

func TestPC11AcceptancePlanFaultDetection(t *testing.T) {
	t.Run("StandingContaminationAndRootGuidanceAfterHistory", testPC11FaultStandingAndRootGuidance)
	t.Run("HideIllegalEditBehindLegitimatePublication", testPC11FaultHiddenIllegalEdit)
	t.Run("FinalMarkerAfterTailAndOmittedBridge", testPC11FaultMarkerTailAndOmittedBridge)
	t.Run("OverAdvanceHeldCutAndRebuildHistoryEveryRequest", testPC11FaultOverAdvanceAndRebuild)
	t.Run("ColdRefreshAsReadOrSkippedProfitableRefresh", testPC11FaultRefreshAccountingAndSkip)
	t.Run("OmitBackgroundSendOrBypassPayloadCeiling", testPC11FaultBackgroundSendAndCeiling)
}

func testPC11FaultStandingAndRootGuidance(t *testing.T) {
	sched := mustSyntheticTariff(t)
	profile := mustDirectClaudeProfile(t, sched)
	counter := promptcachesim.NewFixtureCounter("pc11-word-counter", func(s string) int {
		return len(strings.Fields(s))
	})
	clock := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	sim := promptcachesim.NewSimulator(clock)

	// Fault A: request-lifetime field rendered in standing breaks I1/I14 reuse.
	req1 := buildAnthropicWireJSON(t, strings.Repeat("standing ", 100)+"req-id=1 ", []string{strings.Repeat("h1 ", 80)}, "tail1", false)
	req2 := buildAnthropicWireJSON(t, strings.Repeat("standing ", 100)+"req-id=2 ", []string{strings.Repeat("h1 ", 80), strings.Repeat("h2 ", 80)}, "tail2", false)
	p1, err := promptcachesim.ParseAnthropicRequest(req1, profile, counter, promptcachesim.ParseOptions{HasVolatileTail: true})
	testutil.FailErr(t, "parse req1", err)
	p2, err := promptcachesim.ParseAnthropicRequest(req2, profile, counter, promptcachesim.ParseOptions{HasVolatileTail: true})
	testutil.FailErr(t, "parse req2", err)

	ns := promptcachesim.Namespace{RouteID: "anthropic-direct", Model: p1.Model, ControlsDigest: p1.ControlsDigest}
	_, err = sim.Simulate(promptcachesim.SimRequest{Namespace: ns, Profile: profile, Counter: counter, Parsed: p1})
	testutil.FailErr(t, "sim req1", err)
	clock.Advance(2 * time.Second)
	res2, err := sim.Simulate(promptcachesim.SimRequest{Namespace: ns, Profile: profile, Counter: counter, Parsed: p2})
	testutil.FailErr(t, "sim req2", err)
	if res2.Bins.Read != 0 {
		t.Fatalf("expected standing contamination to cause 0 cache reads, got %d", res2.Bins.Read)
	}

	// Fault B: root guidance moved after history into volatile tail trips I18.
	ref := []WorkloadStepSpec{{
		LogicalID: "step-1", StepIndex: 1, Checkpoint: "cp1",
		ProducerKind: modelcall.ProducerCoordinator, Route: "anthropic", Model: "claude-opus-4-6",
		ReferenceBins:     promptcachesim.BillingBins{TotalInput: 1000, Read: 900, Uncached: 100},
		PriceSchedule:     sched,
		MaxUncachedTokens: 100,
		MinReadFloor:      900,
	}}
	cand := []CandidateStepObservation{{
		LogicalID: "step-1", StepIndex: 1,
		ProducerKind: modelcall.ProducerCoordinator, Route: "anthropic", Model: "claude-opus-4-6",
		// Repeated 4500-token root guidance in tail exceeds 100-token uncached allowance.
		Bins: promptcachesim.BillingBins{TotalInput: 5500, Read: 900, Uncached: 4600},
	}}
	report := EvaluateWorkloadCost("pc11-root-guidance-tail", ref, cand)
	if !report.HasViolation("I18", "") {
		t.Fatalf("expected I18 violation when root guidance moves into tail, got %+v", report.Violations)
	}
}

func testPC11FaultHiddenIllegalEdit(t *testing.T) {
	obs := observability.PromptCacheObservation{
		UsageReported: true,
		InputTokens:   10000,
		ReadTokens:    2000,
		WrittenTokens: 8000,
		SemanticChanges: []observability.PromptCacheSemanticChange{
			{
				Tier:         string(modelcall.PromptSourceTierHistory),
				SourceID:     "summary-1",
				OrdFrom:      1,
				OrdThrough:   10,
				Cause:        observability.BreakCauseAuthorizedChange,
				ReceiptKind:  string(modelcall.ReceiptSummaryPublished),
				Unattributed: false,
			},
			{
				Tier:         string(modelcall.PromptSourceTierHistory),
				SourceID:     "msg-15",
				OrdFrom:      15,
				OrdThrough:   15,
				Cause:        observability.BreakCauseHostEdit,
				Unattributed: true,
			},
		},
		PhysicalWrites: []observability.PromptCachePhysicalWrite{
			{Cause: observability.BreakCauseAuthorizedChange, Tokens: 8000, BillingBucket: "write_5m"},
		},
	}
	if err := providerwire.ValidateBreakLedger(obs); err == nil {
		t.Fatal("expected ValidateBreakLedger to reject unattributed survivor edit hidden behind summary_published")
	}
}

func testPC11FaultMarkerTailAndOmittedBridge(t *testing.T) {
	sched := mustSyntheticTariff(t)
	profile := mustDirectClaudeProfile(t, sched)
	counter := promptcachesim.NewFixtureCounter("pc11-word-counter", func(s string) int {
		return len(strings.Fields(s))
	})

	// Fault A (I6): explicit marker on volatile tail triggers marker_covers_volatile_tail.
	markedTail := buildAnthropicWireJSON(t, strings.Repeat("sys ", 80), []string{strings.Repeat("h ", 80)}, strings.Repeat("tail ", 80), true)
	parsedTail, err := promptcachesim.ParseAnthropicRequest(markedTail, profile, counter, promptcachesim.ParseOptions{HasVolatileTail: true})
	testutil.FailErr(t, "parse marked tail", err)
	foundTailViolation := false
	for _, v := range parsedTail.Violations {
		if v.Code == "marker_covers_volatile_tail" {
			foundTailViolation = true
		}
	}
	if !foundTailViolation {
		t.Fatalf("expected marker_covers_volatile_tail violation (I6), got %+v", parsedTail.Violations)
	}

	// Fault B (I7): omitting bridge after 20 alternating positions misses prior history checkpoint.
	clock := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	sim := promptcachesim.NewSimulator(clock)
	sys := strings.Repeat("sys ", 80)
	baseHistory := []string{strings.Repeat("h0 ", 80), strings.Repeat("h1 ", 80)}
	raw1 := buildAnthropicWireJSON(t, sys, baseHistory, "tail", false)
	p1, err := promptcachesim.ParseAnthropicRequest(raw1, profile, counter, promptcachesim.ParseOptions{HasVolatileTail: true})
	testutil.FailErr(t, "parse base", err)
	ns := promptcachesim.Namespace{RouteID: "anthropic-direct", Model: p1.Model, ControlsDigest: p1.ControlsDigest}
	_, err = sim.Simulate(promptcachesim.SimRequest{Namespace: ns, Profile: profile, Counter: counter, Parsed: p1})
	testutil.FailErr(t, "sim base", err)

	grown := append([]string(nil), baseHistory...)
	for i := 0; i < 20; i++ {
		grown = append(grown, fmt.Sprintf("step%d %s", i, strings.Repeat("tok ", 20)))
	}
	raw2 := buildAnthropicWireJSON(t, sys, grown, "tail2", false)
	p2, err := promptcachesim.ParseAnthropicRequest(raw2, profile, counter, promptcachesim.ParseOptions{HasVolatileTail: true})
	testutil.FailErr(t, "parse grown without bridge", err)
	clock.Advance(2 * time.Second)
	res2, err := sim.Simulate(promptcachesim.SimRequest{Namespace: ns, Profile: profile, Counter: counter, Parsed: p2})
	testutil.FailErr(t, "sim grown without bridge", err)
	// Only standing (80 tokens) is read; prior history (160 tokens) is missed without bridge.
	if res2.Bins.Read > 80 {
		t.Fatalf("expected omitted bridge at 20 positions to miss prior history checkpoint (I7), read=%d", res2.Bins.Read)
	}
}

func testPC11FaultOverAdvanceAndRebuild(t *testing.T) {
	sched := mustSyntheticTariff(t)
	ref := []WorkloadStepSpec{{
		LogicalID: "s1", StepIndex: 1, Checkpoint: "cp1",
		ProducerKind: modelcall.ProducerCoordinator, Route: "anthropic", Model: "claude-opus-4-6",
		ReferenceBins: promptcachesim.BillingBins{
			TotalInput: 10000, Read: 8000, WriteByTTL: map[time.Duration]int{5 * time.Minute: 1900}, Uncached: 100,
		},
		PriceSchedule:           sched,
		MaxUncachedTokens:       100,
		MinReadFloor:            8000,
		EligibleStandingDemand:  2000,
		EligibleHistoryDemand:   6000,
		EligibleNewContentUnits: 1900,
	}}
	// Over-advancing a feasible cut or rebuilding history every request drops
	// history reads and rewrites the full 8000-token history (amplification > 1).
	cand := []CandidateStepObservation{{
		LogicalID: "s1", StepIndex: 1,
		ProducerKind: modelcall.ProducerCoordinator, Route: "anthropic", Model: "claude-opus-4-6",
		Bins: promptcachesim.BillingBins{
			TotalInput: 10000, Read: 2000, WriteByTTL: map[time.Duration]int{5 * time.Minute: 7900}, Uncached: 100,
		},
		WrittenEligibleContentUnits: 7900,
	}}
	report := EvaluateWorkloadCost("pc11-cut-and-rebuild", ref, cand)
	if !report.HasViolation("I10", "") || !report.HasViolation("I11", "") || !report.HasViolation("I18", "") {
		t.Fatalf("expected I10, I11, and I18 violations on forced cut/rebuild fault, got %+v", report.Violations)
	}
}

func testPC11FaultRefreshAccountingAndSkip(t *testing.T) {
	sched := mustSyntheticTariff(t)
	// Fault A (I12/I13): charging a cold refresh miss as a read violates exact
	// conservation when total input is written at 5m.
	badBins := promptcachesim.BillingBins{
		TotalInput: 120000,
		Read:       120000,
		WriteByTTL: map[time.Duration]int{5 * time.Minute: 100000},
	}
	if err := badBins.VerifyConservation(); err == nil {
		t.Fatal("expected BillingBins.VerifyConservation to reject double-counted read+write")
	}

	// Fault B (I13/I18): skipping an eligible profitable refresh in a 10m park
	// produces strictly worse resume cost than two warm refreshes + warm resume.
	warm := promptcachesim.BillingBins{TotalInput: 120000, Read: 120000}
	coldHistoryResume := promptcachesim.BillingBins{
		TotalInput: 120000,
		Read:       20000,
		WriteByTTL: map[time.Duration]int{5 * time.Minute: 100000},
	}
	econ, err := CompareRefreshVsNoRefresh(
		[]promptcachesim.BillingBins{coldHistoryResume},
		[]promptcachesim.BillingBins{warm, warm, warm},
		sched,
	)
	testutil.FailErr(t, "compare skipped refresh", err)
	if econ.StrictlyFavorable {
		t.Fatalf("expected skipped refresh to fail favorable comparison against profitable refresh, got %+v", econ)
	}
}

func testPC11FaultBackgroundSendAndCeiling(t *testing.T) {
	manifest := AllowanceManifest{
		WorkloadID:   "pc11-bg-fault",
		WindowCellID: "auto-200k",
		SendInventory: []ProducerOccurrenceAllowance{
			{
				Kind:                  modelcall.ProducerCoordinator,
				ExpectedSends:         1,
				MaxInputTokensPerSend: 4000,
				BudgetSource:          "test-coord",
			},
			{
				Kind:                  modelcall.ProducerFileBriefing,
				ExpectedSends:         1,
				MaxInputTokensPerSend: 1000,
				BudgetSource:          "file-briefing.yaml",
			},
		},
	}
	// Fault A: omit required background file_briefing send.
	omittedReport := ReconcileObservedAttempts(manifest, []ObservedWireAttempt{{
		TransportID:  "t1",
		Route:        "anthropic",
		RouteID:      "anthropic-direct",
		Model:        "claude-opus-4-6",
		ProducerKind: modelcall.ProducerCoordinator,
		StepIndex:    1,
		InputTokens:  2000,
		StatusCode:   200,
	}}, ReconcileOptions{EnforceExactCounts: true})
	if len(omittedReport.Violations) == 0 {
		t.Fatal("expected PC03 reconciliation violation when required background send is omitted")
	}

	// Fault B: background file_briefing bypasses its declared 1000-token ceiling (I16).
	oversizedReport := ReconcileObservedAttempts(manifest, []ObservedWireAttempt{
		{
			TransportID: "t1", Route: "anthropic", RouteID: "anthropic-direct", Model: "claude-opus-4-6",
			ProducerKind: modelcall.ProducerCoordinator, StepIndex: 1, InputTokens: 2000, StatusCode: 200,
		},
		{
			TransportID: "t2", Route: "anthropic", RouteID: "anthropic-direct", Model: "claude-opus-4-6",
			ProducerKind: modelcall.ProducerFileBriefing, StepIndex: 1, InputTokens: 2500, StatusCode: 200,
		},
	}, ReconcileOptions{EnforceExactCounts: true})
	if len(oversizedReport.Violations) == 0 {
		t.Fatal("expected I16 violation when background send exceeds declared payload ceiling")
	}
}
