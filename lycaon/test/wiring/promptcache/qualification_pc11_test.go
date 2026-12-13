package promptcache

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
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

	// SimulatedCausePrefix distinguishes simulator-derived interval causes from
	// observed host source provenance.
	SimulatedCausePrefix = "sim:"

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

// PairedWriteSpan records interval-level write token ownership for one
// exchange without collapsing mixed-cause requests into a single cause.
type PairedWriteSpan struct {
	Cause    string `json:"cause"`
	Tokens   int    `json:"tokens"`
	Observed bool   `json:"observed"`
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
	PrimaryCause     string            `json:"primary_cause,omitempty"`
	HasVolatileTail  bool              `json:"has_volatile_tail,omitempty"`
	SourceProvenance bool              `json:"source_provenance,omitempty"`
	WriteSpans       []PairedWriteSpan `json:"write_spans,omitempty"`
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
	ExplicitCapProven    bool                     `json:"explicit_cap_proven,omitempty"`
	Completion           PairedCompletionEvidence `json:"completion"`
}

// PairedCaptureReceipt is the top-level artifact produced by
// test/prompt-cache-base-paired (JSONL) or single-object JSON captures.
type PairedCaptureReceipt struct {
	Summary   PairedCaptureSummary     `json:"summary"`
	Exchanges []PairedCapturedExchange `json:"exchanges"`
}

// PairedSideMetrics summarizes independent offline accounting for one side
// (baseline or candidate) under a shared simulator, counter, and price table.
type PairedSideMetrics struct {
	ExchangesEvaluated     int
	ActualCoordinatorCalls int
	ActualWorkerCalls      int
	ActualUtilityCalls     int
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
	IntegrityReasons       []string
	CompletionReasons      []string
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
	CellID              string
	ScopeLabel          string
	EvidenceLabel       string
	CounterIdentity     string
	PriceScheduleName   string
	Comparable          bool
	EquivalentWork      bool
	IncomparableReasons []string
	Unknowns            []string
	Base                PairedSideMetrics
	Candidate           PairedSideMetrics
	// ModeledCostDelta, SavingsPct, and ByCauseWriteDeltas are populated ONLY
	// when Comparable is true (and cost deltas ONLY when both sides are priced).
	ModeledCostDelta   *big.Rat
	SavingsPct         *big.Rat
	ByCauseWriteDeltas map[string]int
	EvidenceShape      PairedEvidenceShapeComparison
}

// LoadPairedCaptureReceipt reads either the JSONL format written by
// test/prompt-cache-base-paired (record_type=exchange/summary) or a single
// PairedCaptureReceipt JSON object.
func LoadPairedCaptureReceipt(path string) (PairedCaptureReceipt, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return PairedCaptureReceipt{}, fmt.Errorf("read paired capture %q: %w", path, err)
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return PairedCaptureReceipt{}, fmt.Errorf("paired capture %q is empty", path)
	}
	// Try single-object JSON first when it does not start with a record_type envelope.
	if !strings.Contains(strings.SplitN(trimmed, "\n", 2)[0], `"record_type"`) {
		var receipt PairedCaptureReceipt
		if err := json.Unmarshal(raw, &receipt); err != nil {
			return PairedCaptureReceipt{}, fmt.Errorf("decode paired capture JSON %q: %w", path, err)
		}
		return receipt, nil
	}
	return decodePairedCaptureJSONL(path, trimmed)
}

func decodePairedCaptureJSONL(path, content string) (PairedCaptureReceipt, error) {
	var receipt PairedCaptureReceipt
	var sawSummary bool
	scanner := bufio.NewScanner(strings.NewReader(content))
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var env struct {
			RecordType string                  `json:"record_type"`
			Exchange   *PairedCapturedExchange `json:"exchange"`
			Summary    *PairedCaptureSummary   `json:"summary"`
		}
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			return PairedCaptureReceipt{}, fmt.Errorf("decode paired capture JSONL %q line %d: %w", path, lineNo, err)
		}
		switch env.RecordType {
		case "exchange":
			if env.Exchange == nil {
				return PairedCaptureReceipt{}, fmt.Errorf("paired capture JSONL %q line %d missing exchange", path, lineNo)
			}
			receipt.Exchanges = append(receipt.Exchanges, *env.Exchange)
		case "summary":
			if env.Summary == nil {
				return PairedCaptureReceipt{}, fmt.Errorf("paired capture JSONL %q line %d missing summary", path, lineNo)
			}
			receipt.Summary = *env.Summary
			sawSummary = true
		default:
			return PairedCaptureReceipt{}, fmt.Errorf("paired capture JSONL %q line %d unknown record_type %q", path, lineNo, env.RecordType)
		}
	}
	if err := scanner.Err(); err != nil {
		return PairedCaptureReceipt{}, fmt.Errorf("scan paired capture JSONL %q: %w", path, err)
	}
	if !sawSummary {
		return PairedCaptureReceipt{}, fmt.Errorf("paired capture JSONL %q missing summary record", path)
	}
	return receipt, nil
}

// ComparePairedCaptures runs both baseline and candidate wire captures through
// the exact same simulator profile, token counter, and price schedule.
// Failed-side observations and explicit reasons are always preserved, while
// comparative savings and cause deltas are withheld when Comparable is false
// and cost deltas are withheld when either side is unpriced.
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

	incomparableReasons := checkPairedComparability(base, candidate, baseMetrics, candMetrics)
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

	equivalentWork := baseMetrics.SemanticCorrectnessOK &&
		candMetrics.SemanticCorrectnessOK &&
		baseMetrics.CompletedWork == candMetrics.CompletedWork
	if baseMetrics.SemanticCorrectnessOK && candMetrics.SemanticCorrectnessOK && baseMetrics.CompletedWork != candMetrics.CompletedWork {
		incomparableReasons = append(incomparableReasons, "completed_work_mismatch_between_base_and_candidate")
	}
	comparable := len(incomparableReasons) == 0 && equivalentWork

	var costDelta, savingsPct *big.Rat
	var deltas map[string]int
	if comparable {
		deltas = make(map[string]int)
		for cause, tokens := range baseMetrics.ByCauseWrites {
			deltas[cause] -= tokens
		}
		for cause, tokens := range candMetrics.ByCauseWrites {
			deltas[cause] += tokens
		}
		if baseMetrics.Cost.Unpriced || candMetrics.Cost.Unpriced ||
			baseMetrics.Cost.BaseEquivalent == nil || candMetrics.Cost.BaseEquivalent == nil {
			unknowns = append(unknowns, "unpriced_route_cost_delta_withheld")
		} else {
			costDelta = new(big.Rat).Sub(candMetrics.Cost.BaseEquivalent, baseMetrics.Cost.BaseEquivalent)
			if baseMetrics.Cost.BaseEquivalent.Sign() > 0 {
				saved := new(big.Rat).Sub(baseMetrics.Cost.BaseEquivalent, candMetrics.Cost.BaseEquivalent)
				savingsPct = new(big.Rat).Mul(new(big.Rat).Quo(saved, baseMetrics.Cost.BaseEquivalent), big.NewRat(100, 1))
			}
		}
	}

	cellID := candidate.Summary.CellID
	if cellID == "" {
		cellID = base.Summary.CellID
	}
	return PairedComparisonReport{
		CellID:              cellID,
		ScopeLabel:          fmt.Sprintf("%s/%s/%s", candidate.Summary.Workload, candidate.Summary.Route, candidate.Summary.WindowMode),
		EvidenceLabel:       EvidenceLabelModeledOffline,
		CounterIdentity:     counter.Identity,
		PriceScheduleName:   profile.PriceSchedule.Name,
		Comparable:          comparable,
		EquivalentWork:      equivalentWork,
		IncomparableReasons: incomparableReasons,
		Unknowns:            unknowns,
		Base:                baseMetrics,
		Candidate:           candMetrics,
		ModeledCostDelta:    costDelta,
		SavingsPct:          savingsPct,
		ByCauseWriteDeltas:  deltas,
		EvidenceShape: PairedEvidenceShapeComparison{
			Historical:            DefaultHistoricalEvidenceShape(),
			HistoricalLabel:       EvidenceLabelHistoricalSample,
			BaseWriteSharePct:     writeCostSharePct(baseMetrics.Bins, profile.PriceSchedule),
			CandidateWriteShare:   writeCostSharePct(candMetrics.Bins, profile.PriceSchedule),
			HistoricalDollarClaim: "historical_dollar_savings_require_actual_usage_evidence",
		},
	}, nil
}

func checkPairedComparability(
	base, cand PairedCaptureReceipt,
	baseMetrics, candMetrics PairedSideMetrics,
) []string {
	var reasons []string
	checkEq := func(field, b, c string) {
		if b == "" || c == "" || b != c {
			reasons = append(reasons, fmt.Sprintf("input_mismatch:%s(base=%q,candidate=%q)", field, b, c))
		}
	}
	checkEq("cell_id", base.Summary.CellID, cand.Summary.CellID)
	checkEq("workload", base.Summary.Workload, cand.Summary.Workload)
	checkEq("window_mode", base.Summary.WindowMode, cand.Summary.WindowMode)
	checkEq("route", base.Summary.Route, cand.Summary.Route)
	checkEq("model", base.Summary.Model, cand.Summary.Model)
	checkEq("decider_mode", base.Summary.DeciderMode, cand.Summary.DeciderMode)
	if base.Summary.WindowTokens <= 0 || base.Summary.WindowTokens != cand.Summary.WindowTokens {
		reasons = append(reasons, fmt.Sprintf("input_mismatch:window_tokens(base=%d,candidate=%d)",
			base.Summary.WindowTokens, cand.Summary.WindowTokens))
	}
	for _, r := range baseMetrics.CompletionReasons {
		reasons = append(reasons, "base:"+r)
	}
	for _, r := range candMetrics.CompletionReasons {
		reasons = append(reasons, "candidate:"+r)
	}
	return reasons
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
		ByCauseWrites: make(map[string]int),
		ByCauseCalls:  make(map[string]int),
		CompletedWork: receipt.Summary.Completion,
	}

	var costs []promptcachesim.CostReport
	var prevTS time.Time
	prevTotalInput := 0

	for i, ex := range receipt.Exchanges {
		reqTime, envReasons := validateExchangeEnvelope(i, ex, receipt.Summary, profile, prevTS, clock.Now())
		metrics.IntegrityReasons = append(metrics.IntegrityReasons, envReasons...)
		if !reqTime.IsZero() && (prevTS.IsZero() || !reqTime.Before(prevTS)) && len(envReasons) == 0 {
			prevTS = reqTime
		}

		if len(strings.TrimSpace(string(ex.RawBody))) == 0 {
			metrics.IntegrityReasons = append(metrics.IntegrityReasons,
				fmt.Sprintf("exchange[%d]: empty_raw_body", i))
			continue
		}
		if ex.SourceProvenance || hasObservedWriteSpan(ex.WriteSpans) {
			metrics.HasSourceProvenance = true
		}
		parsed, err := parsePairedExchangeWire(ex, profile, counter)
		if err != nil {
			metrics.IntegrityReasons = append(metrics.IntegrityReasons,
				fmt.Sprintf("exchange[%d]: wire_parse_error(%v)", i, err))
			continue
		}
		if parsed.Model != receipt.Summary.Model {
			metrics.IntegrityReasons = append(metrics.IntegrityReasons,
				fmt.Sprintf("exchange[%d]: wire_model_mismatch(got=%q,want=%q)", i, parsed.Model, receipt.Summary.Model))
		}
		if profile.Model != "" && parsed.Model != profile.Model {
			metrics.IntegrityReasons = append(metrics.IntegrityReasons,
				fmt.Sprintf("exchange[%d]: profile_model_mismatch(wire=%q,profile=%q)", i, parsed.Model, profile.Model))
		}
		for _, v := range parsed.Violations {
			if v.Code == "marker_covers_volatile_tail" {
				metrics.VolatileTailViolations++
			}
		}

		ns := promptcachesim.Namespace{
			RouteID:        ex.RouteID,
			Endpoint:       ex.Host,
			Model:          parsed.Model,
			AccountScope:   sideTag,
			WorkspaceScope: receipt.Summary.CellID,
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
			metrics.IntegrityReasons = append(metrics.IntegrityReasons,
				fmt.Sprintf("exchange[%d]: simulate_error(%v)", i, err))
			continue
		}
		if err := simRes.Bins.VerifyConservation(); err != nil {
			return PairedSideMetrics{}, fmt.Errorf("%s exchange[%d] conservation: %w", sideTag, i, err)
		}

		metrics.ExchangesEvaluated++
		switch ex.Producer {
		case string(modelcall.ProducerCoordinator):
			metrics.ActualCoordinatorCalls++
		case string(modelcall.ProducerWorker):
			metrics.ActualWorkerCalls++
		default:
			metrics.ActualUtilityCalls++
		}
		metrics.Bins.TotalInput += simRes.Bins.TotalInput
		metrics.Bins.Read += simRes.Bins.Read
		metrics.Bins.Uncached += simRes.Bins.Uncached
		for ttl, n := range simRes.Bins.WriteByTTL {
			metrics.Bins.WriteByTTL[ttl] += n
		}
		costs = append(costs, simRes.Cost)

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

		attributeExchangeWrites(ex, simRes.Bins.TotalWrites(), metrics.ByCauseCalls, metrics.ByCauseWrites)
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
	metrics.SemanticCorrectnessOK, metrics.CompletionReasons = validatePairedSideCompletion(receipt, metrics)
	return metrics, nil
}

func hasObservedWriteSpan(spans []PairedWriteSpan) bool {
	for _, s := range spans {
		if s.Observed {
			return true
		}
	}
	return false
}

func attributeExchangeWrites(
	ex PairedCapturedExchange,
	totalWrites int,
	byCauseCalls map[string]int,
	byCauseWrites map[string]int,
) {
	if len(ex.WriteSpans) == 0 {
		cause := AttributionUnknown
		if ex.SourceProvenance && ex.PrimaryCause != "" {
			cause = ex.PrimaryCause
		}
		byCauseCalls[cause]++
		byCauseWrites[cause] += totalWrites
		return
	}
	seenCauses := make(map[string]bool)
	attributed := 0
	for _, span := range ex.WriteSpans {
		if span.Tokens <= 0 {
			continue
		}
		cause := strings.TrimSpace(span.Cause)
		switch {
		case cause == "":
			cause = AttributionUnknown
		case !span.Observed && cause != AttributionUnknown && !strings.HasPrefix(cause, SimulatedCausePrefix):
			cause = SimulatedCausePrefix + cause
		}
		take := min(span.Tokens, max(0, totalWrites-attributed))
		if take > 0 {
			byCauseWrites[cause] += take
			attributed += take
			seenCauses[cause] = true
		}
	}
	if rem := totalWrites - attributed; rem > 0 {
		byCauseWrites[AttributionUnknown] += rem
		seenCauses[AttributionUnknown] = true
	}
	if len(seenCauses) == 0 {
		fallback := AttributionUnknown
		if ex.SourceProvenance && ex.PrimaryCause != "" {
			fallback = ex.PrimaryCause
		}
		byCauseCalls[fallback]++
		return
	}
	for cause := range seenCauses {
		byCauseCalls[cause]++
	}
}

func logicalRouteAdapterMapping(logicalRoute string) (promptcachesim.Grammar, []string, bool) {
	switch logicalRoute {
	case "direct_claude":
		return promptcachesim.GrammarAnthropicMessages, []string{"/v1/messages", "/messages"}, true
	case "automatic_prefix":
		return promptcachesim.GrammarOpenAIChat, []string{"/v1/chat/completions", "/chat/completions"}, true
	default:
		return "", nil, false
	}
}

func validateExchangeEnvelope(
	idx int,
	ex PairedCapturedExchange,
	summary PairedCaptureSummary,
	profile promptcachesim.ResolvedProfile,
	prevTS, fallback time.Time,
) (time.Time, []string) {
	var reasons []string
	if ex.Sequence != idx+1 {
		reasons = append(reasons, fmt.Sprintf("exchange[%d]: sequence_mismatch(got=%d,want=%d)", idx, ex.Sequence, idx+1))
	}
	wantGrammar, allowedPaths, ok := logicalRouteAdapterMapping(summary.Route)
	if !ok {
		reasons = append(reasons, fmt.Sprintf("exchange[%d]: unsupported_logical_route(%q)", idx, summary.Route))
	} else {
		if profile.Grammar != wantGrammar {
			reasons = append(reasons, fmt.Sprintf("exchange[%d]: profile_grammar_mismatch(route=%q,got=%q,want=%q)",
				idx, summary.Route, profile.Grammar, wantGrammar))
		}
		pathOK := ex.Method == http.MethodPost && slices.Contains(allowedPaths, ex.Path)
		routeOK := ex.Route == ex.Method+" "+ex.Path
		if !pathOK || !routeOK {
			reasons = append(reasons, fmt.Sprintf("exchange[%d]: http_route_mismatch(logical=%q,method=%q,path=%q,route=%q)",
				idx, summary.Route, ex.Method, ex.Path, ex.Route))
		}
	}
	if summary.RouteID != "" && ex.RouteID != summary.RouteID {
		reasons = append(reasons, fmt.Sprintf("exchange[%d]: route_id_mismatch(got=%q,want=%q)", idx, ex.RouteID, summary.RouteID))
	}
	if ex.Model == "" || ex.Model != summary.Model {
		reasons = append(reasons, fmt.Sprintf("exchange[%d]: envelope_model_mismatch(got=%q,want=%q)", idx, ex.Model, summary.Model))
	}
	reqTime, tsOK := parseMonotonicReplayTime(ex.Timestamp, prevTS)
	if !tsOK {
		reasons = append(reasons, fmt.Sprintf("exchange[%d]: invalid_or_regressed_timestamp(%q)", idx, ex.Timestamp))
		return fallback, reasons
	}
	return reqTime, reasons
}

func parseMonotonicReplayTime(raw string, prev time.Time) (time.Time, bool) {
	if strings.TrimSpace(raw) == "" {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, false
	}
	if !prev.IsZero() && parsed.Before(prev) {
		return time.Time{}, false
	}
	return parsed, true
}

func parsePairedExchangeWire(
	ex PairedCapturedExchange,
	profile promptcachesim.ResolvedProfile,
	counter promptcachesim.UnitCounter,
) (*promptcachesim.ParsedRequest, error) {
	opts := promptcachesim.ParseOptions{HasVolatileTail: ex.HasVolatileTail}
	switch profile.Grammar {
	case promptcachesim.GrammarOpenAIChat:
		return promptcachesim.ParseOpenAIRequest(ex.RawBody, http.Header(ex.Headers), profile, counter, opts)
	default:
		return promptcachesim.ParseAnthropicRequest(ex.RawBody, profile, counter, opts)
	}
}

// validatePairedSideCompletion enforces workload-specific completion,
// full exchange-by-exchange reconciliation, and zero blocked egress on one side.
func validatePairedSideCompletion(receipt PairedCaptureReceipt, m PairedSideMetrics) (bool, []string) {
	s := receipt.Summary
	var reasons []string
	reasons = append(reasons, m.IntegrityReasons...)
	if s.Outcome != "complete" {
		detail := s.Outcome
		if s.IncomparableReason != "" {
			detail += ":" + s.IncomparableReason
		}
		reasons = append(reasons, fmt.Sprintf("outcome_not_complete(%s)", detail))
	}
	if s.PostBootBlocked > 0 || s.Boot1PostBootBlocked > 0 || s.Boot2PostBootBlocked > 0 || len(s.BlockedEgress) > 0 {
		reasons = append(reasons, fmt.Sprintf("blocked_egress(post=%d,boot1=%d,boot2=%d,records=%d)",
			s.PostBootBlocked, s.Boot1PostBootBlocked, s.Boot2PostBootBlocked, len(s.BlockedEgress)))
	}
	if len(receipt.Exchanges) == 0 || m.ExchangesEvaluated == 0 {
		reasons = append(reasons, "no_captured_exchanges")
	}
	if s.TotalExchanges != len(receipt.Exchanges) || m.ExchangesEvaluated != len(receipt.Exchanges) {
		reasons = append(reasons, fmt.Sprintf("exchange_count_mismatch(summary=%d,actual=%d,evaluated=%d)",
			s.TotalExchanges, len(receipt.Exchanges), m.ExchangesEvaluated))
	}
	if m.ActualCoordinatorCalls != s.CoordinatorCalls ||
		m.ActualWorkerCalls != s.WorkerCalls ||
		m.ActualUtilityCalls != s.UtilityCalls {
		reasons = append(reasons, fmt.Sprintf("producer_count_mismatch(got=%d/%d/%d,want=%d/%d/%d)",
			m.ActualCoordinatorCalls, m.ActualWorkerCalls, m.ActualUtilityCalls,
			s.CoordinatorCalls, s.WorkerCalls, s.UtilityCalls))
	}

	c := s.Completion
	hasFullRecall := c.RecallStep1IndexOK && c.RecallStep2RecordOK && c.RecallSentinelOnWire && c.RecallSourceVerified
	switch s.Workload {
	case "review_short":
		if c.FilesRead <= 0 {
			reasons = append(reasons, "review_short_missing_files_read")
		}
		if !hasFullRecall {
			reasons = append(reasons, "review_short_missing_recall_evidence")
		}
	case "implementation_long":
		if c.FilesRead <= 0 {
			reasons = append(reasons, "implementation_long_missing_files_read")
		}
		if !c.WriteVerified {
			reasons = append(reasons, "implementation_long_missing_write_verified")
		}
		if !hasFullRecall {
			reasons = append(reasons, "implementation_long_missing_recall_evidence")
		}
	case "worker_fanout":
		if c.WorkerJobsCompleted <= 0 {
			reasons = append(reasons, "worker_fanout_missing_worker_jobs")
		}
		if c.PeakWorkerOverlap < 2 {
			reasons = append(reasons, "worker_fanout_missing_parallel_overlap")
		}
		if !c.WorkerPayloadsVerified {
			reasons = append(reasons, "worker_fanout_missing_payload_verification")
		}
	case "restart_mid_session":
		if c.RestartBootsCompleted < 2 {
			reasons = append(reasons, "restart_mid_session_missing_two_boots")
		}
		if c.FilesRead <= 0 {
			reasons = append(reasons, "restart_mid_session_missing_file_work")
		}
		if !hasFullRecall {
			reasons = append(reasons, "restart_mid_session_missing_recall_evidence")
		}
	default:
		reasons = append(reasons, fmt.Sprintf("unknown_or_missing_workload(%q)", s.Workload))
	}
	return len(reasons) == 0, reasons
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

func writeTestPairedJSONL(t *testing.T, path string, receipt PairedCaptureReceipt) {
	t.Helper()
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	for _, ex := range receipt.Exchanges {
		testutil.FailErr(t, "encode exchange line", enc.Encode(map[string]any{
			"record_type": "exchange",
			"exchange":    ex,
		}))
	}
	testutil.FailErr(t, "encode summary line", enc.Encode(map[string]any{
		"record_type": "summary",
		"summary":     receipt.Summary,
	}))
	testutil.FailErr(t, "write paired JSONL", os.WriteFile(path, []byte(buf.String()), 0o600))
}

func buildValidPairedFixturePair(t *testing.T) (PairedCaptureReceipt, PairedCaptureReceipt) {
	t.Helper()
	standing := strings.Repeat("standing ", 120)
	h1 := strings.Repeat("turn1 ", 80)
	h2 := strings.Repeat("turn2 ", 80)
	h3 := strings.Repeat("turn3 ", 80)
	tail1 := strings.Repeat("tailA ", 60)
	tail2 := strings.Repeat("tailB ", 60)
	tail3 := strings.Repeat("tailC ", 60)

	summary := PairedCaptureSummary{
		CellID:           "impl-auto-200k-anthropic",
		Workload:         "implementation_long",
		WindowMode:       "auto",
		WindowTokens:     200000,
		WindowSource:     "auto",
		Route:            "direct_claude",
		RouteID:          "anthropic-direct",
		Model:            "claude-opus-4-6",
		DeciderMode:      "decidetest_fake",
		Outcome:          "complete",
		TotalExchanges:   3,
		CoordinatorCalls: 3,
		Completion: PairedCompletionEvidence{
			FilesRead:            3,
			WriteVerified:        true,
			RecallStep1IndexOK:   true,
			RecallStep2RecordOK:  true,
			RecallSentinelOnWire: true,
			RecallSourceVerified: true,
		},
	}

	baseReceipt := PairedCaptureReceipt{
		Summary: summary,
		Exchanges: []PairedCapturedExchange{
			{
				Sequence: 1, Timestamp: "2026-12-13T12:00:00Z", Method: http.MethodPost, Path: "/v1/messages",
				Route: "POST /v1/messages", RouteID: "anthropic-direct",
				Model: "claude-opus-4-6", Producer: "coordinator", Host: "127.0.0.1:1", StatusCode: 200,
				HasVolatileTail: true, RawBody: buildAnthropicWireJSON(t, standing, []string{h1}, tail1, true),
			},
			{
				Sequence: 2, Timestamp: "2026-12-13T12:00:05Z", Method: http.MethodPost, Path: "/v1/messages",
				Route: "POST /v1/messages", RouteID: "anthropic-direct",
				Model: "claude-opus-4-6", Producer: "coordinator", Host: "127.0.0.1:1", StatusCode: 200,
				HasVolatileTail: true, RawBody: buildAnthropicWireJSON(t, standing, []string{h1, h2}, tail2, true),
			},
			{
				Sequence: 3, Timestamp: "2026-12-13T12:00:10Z", Method: http.MethodPost, Path: "/v1/messages",
				Route: "POST /v1/messages", RouteID: "anthropic-direct",
				Model: "claude-opus-4-6", Producer: "coordinator", Host: "127.0.0.1:1", StatusCode: 200,
				HasVolatileTail: true, RawBody: buildAnthropicWireJSON(t, standing, []string{h1 + "mutated ", h2, h3}, tail3, true),
			},
		},
	}

	candReceipt := PairedCaptureReceipt{
		Summary: summary,
		Exchanges: []PairedCapturedExchange{
			{
				Sequence: 1, Timestamp: "2026-12-13T12:00:00Z", Method: http.MethodPost, Path: "/v1/messages",
				Route: "POST /v1/messages", RouteID: "anthropic-direct",
				Model: "claude-opus-4-6", Producer: "coordinator", Host: "127.0.0.1:1", StatusCode: 200,
				HasVolatileTail: true, SourceProvenance: true, PrimaryCause: "first_request",
				RawBody: buildAnthropicWireJSON(t, standing, []string{h1}, tail1, false),
			},
			{
				Sequence: 2, Timestamp: "2026-12-13T12:00:05Z", Method: http.MethodPost, Path: "/v1/messages",
				Route: "POST /v1/messages", RouteID: "anthropic-direct",
				Model: "claude-opus-4-6", Producer: "coordinator", Host: "127.0.0.1:1", StatusCode: 200,
				HasVolatileTail: true, SourceProvenance: true, PrimaryCause: "history_appended",
				RawBody: buildAnthropicWireJSON(t, standing, []string{h1, h2}, tail2, false),
			},
			{
				Sequence: 3, Timestamp: "2026-12-13T12:00:10Z", Method: http.MethodPost, Path: "/v1/messages",
				Route: "POST /v1/messages", RouteID: "anthropic-direct",
				Model: "claude-opus-4-6", Producer: "coordinator", Host: "127.0.0.1:1", StatusCode: 200,
				HasVolatileTail: true, SourceProvenance: true, PrimaryCause: "history_appended",
				RawBody: buildAnthropicWireJSON(t, standing, []string{h1, h2, h3}, tail3, false),
			},
		},
	}
	return baseReceipt, candReceipt
}

func buildOpenAIWireJSON(t *testing.T, model, system string, history []string, tail string) json.RawMessage {
	t.Helper()
	type msg struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	msgs := make([]msg, 0, len(history)+2)
	msgs = append(msgs, msg{Role: "system", Content: system})
	for i, h := range history {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, msg{Role: role, Content: h})
	}
	if tail != "" {
		msgs = append(msgs, msg{Role: "user", Content: tail})
	}
	raw, err := json.Marshal(map[string]any{
		"model":    model,
		"messages": msgs,
	})
	testutil.FailErr(t, "marshal openai wire JSON", err)
	return raw
}

func mustAutomaticPrefixProfile(t *testing.T, sched promptcachesim.PriceSchedule) promptcachesim.ResolvedProfile {
	t.Helper()
	policy := providerprofile.PromptCachePolicy{
		Profile:   "openai-auto-prefix",
		Mode:      providerprofile.PromptCacheAutomaticPrefix,
		ColdAfter: providerprofile.CacheDuration(5 * time.Minute),
	}
	return promptcachesim.ResolveProfile(
		policy,
		promptcachesim.GrammarOpenAIChat,
		"gpt-5.4",
		promptcachesim.WithPriceSchedule(sched),
		promptcachesim.WithResidency(promptcachesim.ResidencyScenario{
			Name:            "pc11-auto-prefix-deterministic",
			AffinityMode:    "sticky",
			ColdAfter:       5 * time.Minute,
			BlockSizeTokens: 32,
			StickyAffinity:  true,
		}),
	)
}

func TestPC11PairedBaselineVsCandidateComparison(t *testing.T) {
	sched := mustSyntheticTariff(t)
	profile := mustDirectClaudeProfile(t, sched)
	counter := promptcachesim.NewFixtureCounter("pc11-word-counter", func(s string) int {
		return len(strings.Fields(s))
	})

	baseReceipt, candReceipt := buildValidPairedFixturePair(t)

	// Round-trip base through the exact JSONL format emitted by
	// test/prompt-cache-base-paired and candidate through single-object JSON.
	dir := t.TempDir()
	basePath := filepath.Join(dir, "base.jsonl")
	candPath := filepath.Join(dir, "candidate.json")
	writeTestPairedJSONL(t, basePath, baseReceipt)
	candBytes, err := json.Marshal(candReceipt)
	testutil.FailErr(t, "marshal candidate capture", err)
	testutil.FailErr(t, "write candidate capture", os.WriteFile(candPath, candBytes, 0o600))

	loadedBase, err := LoadPairedCaptureReceipt(basePath)
	testutil.FailErr(t, "load base capture JSONL", err)
	loadedCand, err := LoadPairedCaptureReceipt(candPath)
	testutil.FailErr(t, "load candidate capture JSON", err)

	report, err := ComparePairedCaptures(loadedBase, loadedCand, profile, counter)
	testutil.FailErr(t, "compare paired captures", err)

	if !report.Comparable || !report.EquivalentWork || len(report.IncomparableReasons) != 0 {
		t.Fatalf("expected comparable equivalent work, got comparable=%v equiv=%v reasons=%v",
			report.Comparable, report.EquivalentWork, report.IncomparableReasons)
	}
	if report.EvidenceLabel != EvidenceLabelModeledOffline {
		t.Fatalf("evidence label = %q want %q", report.EvidenceLabel, EvidenceLabelModeledOffline)
	}
	if report.Base.HasSourceProvenance || !slices.Contains(report.Unknowns, "base_lacks_source_provenance_attributed_as_unknown") {
		t.Fatalf("expected unknown base provenance label, has=%v unknowns=%v", report.Base.HasSourceProvenance, report.Unknowns)
	}
	if report.Base.ByCauseWrites[AttributionUnknown] == 0 {
		t.Fatalf("expected base writes attributed to %q, got %+v", AttributionUnknown, report.Base.ByCauseWrites)
	}
	if report.Base.VolatileTailViolations != 3 || report.Candidate.VolatileTailViolations != 0 {
		t.Fatalf("volatile tail violations base=%d cand=%d want 3/0",
			report.Base.VolatileTailViolations, report.Candidate.VolatileTailViolations)
	}
	if report.ModeledCostDelta == nil || report.ModeledCostDelta.Sign() >= 0 || report.SavingsPct == nil || report.SavingsPct.Sign() <= 0 {
		t.Fatalf("expected positive savings and negative cost delta, delta=%v savings=%v", report.ModeledCostDelta, report.SavingsPct)
	}
	if report.Candidate.ReadRatio == nil || report.Base.ReadRatio == nil || report.Candidate.ReadRatio.Cmp(report.Base.ReadRatio) <= 0 {
		t.Fatalf("expected candidate read ratio (%v) > base (%v)", report.Candidate.ReadRatio, report.Base.ReadRatio)
	}
	if report.EvidenceShape.Historical.TotalCalls != 645 || report.EvidenceShape.HistoricalLabel != EvidenceLabelHistoricalSample {
		t.Fatalf("unexpected historical evidence shape metadata: %+v", report.EvidenceShape)
	}

	// Verify frozen-harness automatic_prefix (POST /v1/chat/completions) JSONL
	// round-trip and comparison cleanly alongside direct_claude.
	autoProfile := mustAutomaticPrefixProfile(t, sched)
	autoSummary := PairedCaptureSummary{
		CellID:           "review_short/131k_auto/automatic_prefix",
		Workload:         "review_short",
		WindowMode:       "131k_auto",
		WindowTokens:     131072,
		WindowSource:     "auto",
		Route:            "automatic_prefix",
		RouteID:          "pc03-h48-review_short-131k_auto-automatic_prefix",
		Model:            "gpt-5.4",
		DeciderMode:      "decidetest_fake",
		Outcome:          "complete",
		TotalExchanges:   2,
		CoordinatorCalls: 2,
		Completion: PairedCompletionEvidence{
			FilesRead:            37,
			RecallStep1IndexOK:   true,
			RecallStep2RecordOK:  true,
			RecallSentinelOnWire: true,
			RecallSourceVerified: true,
		},
	}
	sys := strings.Repeat("standing ", 128)
	h1 := strings.Repeat("turn1 ", 64)
	h2 := strings.Repeat("turn2 ", 64)
	autoBase := PairedCaptureReceipt{
		Summary: autoSummary,
		Exchanges: []PairedCapturedExchange{
			{
				Sequence: 1, Timestamp: "2026-12-13T12:00:00Z", Method: http.MethodPost, Path: "/v1/chat/completions",
				Route: "POST /v1/chat/completions", RouteID: autoSummary.RouteID,
				Model: "gpt-5.4", Producer: "coordinator", Host: "127.0.0.1:1", StatusCode: 200,
				RawBody: buildOpenAIWireJSON(t, "gpt-5.4", sys, []string{h1}, "tail1"),
			},
			{
				Sequence: 2, Timestamp: "2026-12-13T12:00:05Z", Method: http.MethodPost, Path: "/v1/chat/completions",
				Route: "POST /v1/chat/completions", RouteID: autoSummary.RouteID,
				Model: "gpt-5.4", Producer: "coordinator", Host: "127.0.0.1:1", StatusCode: 200,
				RawBody: buildOpenAIWireJSON(t, "gpt-5.4", sys, []string{h1 + "mutated ", h2}, "tail2"),
			},
		},
	}
	autoCand := PairedCaptureReceipt{
		Summary: autoSummary,
		Exchanges: []PairedCapturedExchange{
			{
				Sequence: 1, Timestamp: "2026-12-13T12:00:00Z", Method: http.MethodPost, Path: "/v1/chat/completions",
				Route: "POST /v1/chat/completions", RouteID: autoSummary.RouteID,
				Model: "gpt-5.4", Producer: "coordinator", Host: "127.0.0.1:1", StatusCode: 200,
				SourceProvenance: true, PrimaryCause: "first_request",
				RawBody: buildOpenAIWireJSON(t, "gpt-5.4", sys, []string{h1}, "tail1"),
			},
			{
				Sequence: 2, Timestamp: "2026-12-13T12:00:05Z", Method: http.MethodPost, Path: "/v1/chat/completions",
				Route: "POST /v1/chat/completions", RouteID: autoSummary.RouteID,
				Model: "gpt-5.4", Producer: "coordinator", Host: "127.0.0.1:1", StatusCode: 200,
				SourceProvenance: true, PrimaryCause: "history_appended",
				RawBody: buildOpenAIWireJSON(t, "gpt-5.4", sys, []string{h1, h2}, "tail2"),
			},
		},
	}
	autoBasePath := filepath.Join(dir, "auto_base.jsonl")
	autoCandPath := filepath.Join(dir, "auto_cand.jsonl")
	writeTestPairedJSONL(t, autoBasePath, autoBase)
	writeTestPairedJSONL(t, autoCandPath, autoCand)
	loadedAutoBase, err := LoadPairedCaptureReceipt(autoBasePath)
	testutil.FailErr(t, "load auto_prefix base JSONL", err)
	loadedAutoCand, err := LoadPairedCaptureReceipt(autoCandPath)
	testutil.FailErr(t, "load auto_prefix cand JSONL", err)
	autoReport, err := ComparePairedCaptures(loadedAutoBase, loadedAutoCand, autoProfile, counter)
	testutil.FailErr(t, "compare automatic_prefix paired captures", err)
	if !autoReport.Comparable || !autoReport.EquivalentWork || len(autoReport.IncomparableReasons) != 0 {
		t.Fatalf("expected comparable automatic_prefix pair, got comparable=%v reasons=%v",
			autoReport.Comparable, autoReport.IncomparableReasons)
	}
}

func TestPC11PairedComparabilityNegativeControls(t *testing.T) {
	t.Run("MismatchedInputsWithIdenticalCompletions", testPC11NegMismatchedInputs)
	t.Run("IdenticalIncompleteEvidenceOnBothSides", testPC11NegIdenticalIncompleteEvidence)
	t.Run("BlockedSideWithPricedSends", testPC11NegBlockedSidePreservesObservations)
	t.Run("UnpricedRouteWithholdsCostDeltas", testPC11NegUnpricedWithholdsCostDeltas)
	t.Run("SingleExchangeIntegrityFaults", testPC11NegSingleExchangeIntegrityFaults)
}

func testPC11NegSingleExchangeIntegrityFaults(t *testing.T) {
	sched := mustSyntheticTariff(t)
	profile := mustDirectClaudeProfile(t, sched)
	counter := promptcachesim.NewFixtureCounter("pc11-word-counter", func(s string) int {
		return len(strings.Fields(s))
	})

	cases := []struct {
		name       string
		wantSubstr string
		mutate     func(*PairedCaptureReceipt)
	}{
		{
			name:       "cleared_single_exchange_raw_body",
			wantSubstr: "empty_raw_body",
			mutate: func(r *PairedCaptureReceipt) {
				r.Exchanges[2].RawBody = nil
			},
		},
		{
			name:       "tampered_single_exchange_wire_model_and_http_route",
			wantSubstr: "http_route_mismatch",
			mutate: func(r *PairedCaptureReceipt) {
				r.Exchanges[1].Path = "/v1/chat/completions"
				r.Exchanges[1].Route = "POST /v1/chat/completions"
				r.Exchanges[1].RawBody = json.RawMessage(strings.Replace(
					string(r.Exchanges[1].RawBody), `"claude-opus-4-6"`, `"claude-haiku-4-5"`, 1))
			},
		},
		{
			name:       "broken_sequence_and_producer_counts",
			wantSubstr: "sequence_mismatch",
			mutate: func(r *PairedCaptureReceipt) {
				r.Exchanges[1].Sequence = 9
				r.Exchanges[1].Producer = string(modelcall.ProducerWorker)
			},
		},
		{
			name:       "missing_replay_timestamp",
			wantSubstr: "invalid_or_regressed_timestamp",
			mutate: func(r *PairedCaptureReceipt) {
				r.Exchanges[1].Timestamp = ""
			},
		},
		{
			name:       "regressed_replay_timestamp",
			wantSubstr: "invalid_or_regressed_timestamp",
			mutate: func(r *PairedCaptureReceipt) {
				r.Exchanges[2].Timestamp = "2026-12-13T11:59:59Z"
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base, cand := buildValidPairedFixturePair(t)
			// Mutate ONE exchange on candidate while keeping summary headers and
			// completion records identical to base.
			tc.mutate(&cand)
			report, err := ComparePairedCaptures(base, cand, profile, counter)
			testutil.FailErr(t, "compare mutated single exchange", err)
			if report.Comparable {
				t.Fatalf("expected Comparable=false for %s, got %+v", tc.name, report)
			}
			if report.ModeledCostDelta != nil || report.SavingsPct != nil || report.ByCauseWriteDeltas != nil {
				t.Fatalf("expected comparative deltas withheld for %s, got delta=%v pct=%v causes=%v",
					tc.name, report.ModeledCostDelta, report.SavingsPct, report.ByCauseWriteDeltas)
			}
			joined := strings.Join(report.IncomparableReasons, "; ")
			if !strings.Contains(joined, tc.wantSubstr) {
				t.Fatalf("expected IncomparableReasons to contain %q, got %v", tc.wantSubstr, report.IncomparableReasons)
			}
		})
	}
}

func testPC11NegMismatchedInputs(t *testing.T) {
	sched := mustSyntheticTariff(t)
	profile := mustDirectClaudeProfile(t, sched)
	counter := promptcachesim.NewFixtureCounter("pc11-word-counter", func(s string) int {
		return len(strings.Fields(s))
	})

	base, cand := buildValidPairedFixturePair(t)
	// Mutate input identity fields while leaving completion structs identical.
	cand.Summary.CellID = "impl-explicit-1m-bedrock"
	cand.Summary.WindowMode = "explicit"
	cand.Summary.Route = "bedrock_claude"
	cand.Summary.Model = "claude-sonnet-4-6"
	cand.Summary.DeciderMode = "decide_absent"

	report, err := ComparePairedCaptures(base, cand, profile, counter)
	testutil.FailErr(t, "compare mismatched inputs", err)
	if report.Comparable {
		t.Fatalf("expected Comparable=false on mismatched inputs, got %+v", report)
	}
	if len(report.IncomparableReasons) < 5 {
		t.Fatalf("expected explicit mismatch reasons for each input field, got %v", report.IncomparableReasons)
	}
	if report.ModeledCostDelta != nil || report.SavingsPct != nil || report.ByCauseWriteDeltas != nil {
		t.Fatalf("expected comparative deltas withheld when incomparable, got delta=%v pct=%v causes=%v",
			report.ModeledCostDelta, report.SavingsPct, report.ByCauseWriteDeltas)
	}
	if report.Base.ExchangesEvaluated != 3 || report.Candidate.ExchangesEvaluated != 3 {
		t.Fatalf("expected both sides' observations preserved, base=%d cand=%d",
			report.Base.ExchangesEvaluated, report.Candidate.ExchangesEvaluated)
	}
}

func testPC11NegIdenticalIncompleteEvidence(t *testing.T) {
	sched := mustSyntheticTariff(t)
	profile := mustDirectClaudeProfile(t, sched)
	counter := promptcachesim.NewFixtureCounter("pc11-word-counter", func(s string) int {
		return len(strings.Fields(s))
	})

	cases := []struct {
		name   string
		mutate func(*PairedCaptureSummary)
	}{
		{
			name: "implementation_long_missing_recall",
			mutate: func(s *PairedCaptureSummary) {
				s.Workload = "implementation_long"
				s.Completion.RecallSentinelOnWire = false
			},
		},
		{
			name: "worker_fanout_missing_overlap_and_payloads",
			mutate: func(s *PairedCaptureSummary) {
				s.Workload = "worker_fanout"
				s.Completion.WorkerJobsCompleted = 3
				s.Completion.PeakWorkerOverlap = 1
				s.Completion.WorkerPayloadsVerified = false
			},
		},
		{
			name: "restart_mid_session_single_boot",
			mutate: func(s *PairedCaptureSummary) {
				s.Workload = "restart_mid_session"
				s.Completion.RestartBootsCompleted = 1
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base, cand := buildValidPairedFixturePair(t)
			tc.mutate(&base.Summary)
			tc.mutate(&cand.Summary)

			report, err := ComparePairedCaptures(base, cand, profile, counter)
			testutil.FailErr(t, "compare incomplete pair", err)
			if report.Comparable || report.EquivalentWork {
				t.Fatalf("expected Comparable=false and EquivalentWork=false when both sides lack required evidence, got %+v", report)
			}
			if report.ModeledCostDelta != nil || report.SavingsPct != nil || report.ByCauseWriteDeltas != nil {
				t.Fatalf("expected comparative deltas withheld on incomplete evidence, got delta=%v pct=%v causes=%v",
					report.ModeledCostDelta, report.SavingsPct, report.ByCauseWriteDeltas)
			}
			if len(report.Base.CompletionReasons) == 0 || len(report.Candidate.CompletionReasons) == 0 {
				t.Fatalf("expected per-side completion failure reasons, base=%v cand=%v",
					report.Base.CompletionReasons, report.Candidate.CompletionReasons)
			}
		})
	}
}

func testPC11NegBlockedSidePreservesObservations(t *testing.T) {
	sched := mustSyntheticTariff(t)
	profile := mustDirectClaudeProfile(t, sched)
	counter := promptcachesim.NewFixtureCounter("pc11-word-counter", func(s string) int {
		return len(strings.Fields(s))
	})

	base, cand := buildValidPairedFixturePair(t)
	base.Summary.Outcome = "incomparable"
	base.Summary.IncomparableReason = "egress_blocked_during_boot1"
	base.Summary.Boot1PostBootBlocked = 1
	base.Summary.PostBootBlocked = 1
	base.Summary.BlockedEgress = []PairedBlockedEgress{{Layer: "sentinel_proxy", Method: "POST", Target: "api.example.invalid"}}

	report, err := ComparePairedCaptures(base, cand, profile, counter)
	testutil.FailErr(t, "compare blocked side", err)
	if report.Comparable {
		t.Fatalf("expected Comparable=false when base is blocked, got %+v", report)
	}
	if report.Base.ExchangesEvaluated != 3 || report.Base.Bins.TotalInput <= 0 || report.Base.Cost.Unpriced {
		t.Fatalf("expected failed-side priced observations preserved, got %+v", report.Base)
	}
	if report.ModeledCostDelta != nil || report.SavingsPct != nil || report.ByCauseWriteDeltas != nil {
		t.Fatalf("expected comparative deltas withheld when a side is blocked, got delta=%v pct=%v causes=%v",
			report.ModeledCostDelta, report.SavingsPct, report.ByCauseWriteDeltas)
	}
	if len(report.IncomparableReasons) == 0 {
		t.Fatal("expected explicit IncomparableReasons when base is blocked")
	}
}

func testPC11NegUnpricedWithholdsCostDeltas(t *testing.T) {
	unpriced := promptcachesim.UnpricedSchedule("missing_rate")
	profile := mustDirectClaudeProfile(t, unpriced)
	counter := promptcachesim.NewFixtureCounter("pc11-word-counter", func(s string) int {
		return len(strings.Fields(s))
	})

	base, cand := buildValidPairedFixturePair(t)
	report, err := ComparePairedCaptures(base, cand, profile, counter)
	testutil.FailErr(t, "compare unpriced pair", err)
	if !report.Comparable || !report.EquivalentWork {
		t.Fatalf("expected structurally comparable pair on unpriced route, reasons=%v", report.IncomparableReasons)
	}
	if report.ModeledCostDelta != nil || report.SavingsPct != nil {
		t.Fatalf("expected cost deltas withheld on unpriced route, got delta=%v pct=%v",
			report.ModeledCostDelta, report.SavingsPct)
	}
	if !slices.Contains(report.Unknowns, "unpriced_route_cost_delta_withheld") {
		t.Fatalf("expected unpriced withholding note in unknowns=%v", report.Unknowns)
	}
	if len(report.ByCauseWriteDeltas) == 0 {
		t.Fatal("expected token-level by-cause write deltas to remain available on structurally comparable unpriced route")
	}
}

func TestPC11AcceptancePlanFaultDetection(t *testing.T) {
	t.Run("StandingContaminationAndRootGuidanceAfterHistory", testPC11FaultStandingAndRootGuidance)
	t.Run("HideIllegalEditBehindLegitimatePublication", testPC11FaultHiddenIllegalEdit)
	t.Run("FinalMarkerAfterTailAndOmittedBridge", testPC11FaultMarkerTailAndOmittedBridge)
	t.Run("OverAdvanceHeldCutAndRebuildHistoryEveryRequest", testPC11FaultOverAdvanceAndRebuild)
	t.Run("ColdRefreshConservedFalseReadStoppedLeaseAndSkip", testPC11FaultRefreshAccountingAndSkip)
	t.Run("OmitBackgroundSendOrBypassPayloadCeiling", testPC11FaultBackgroundSendAndCeiling)
	t.Run("ExplicitWindowContentLimitsBothFaults", testPC11FaultExplicitWindowLimits)
}

func testPC11FaultStandingAndRootGuidance(t *testing.T) {
	sched := mustSyntheticTariff(t)
	profile := mustDirectClaudeProfile(t, sched)
	counter := promptcachesim.NewFixtureCounter("pc11-word-counter", func(s string) int {
		return len(strings.Fields(s))
	})
	rootGuidance := "ROOT_AGENTS_GUIDANCE " + strings.Repeat("policy ", 60)
	standingClean := strings.Repeat("standing ", 100) + rootGuidance

	// Valid control: identical standing prefix + root guidance before history.
	validReq1 := buildAnthropicWireJSON(t, standingClean, []string{strings.Repeat("h1 ", 80)}, "tail1", false)
	validReq2 := buildAnthropicWireJSON(t, standingClean, []string{strings.Repeat("h1 ", 80), strings.Repeat("h2 ", 80)}, "tail2", false)
	vp1, err := promptcachesim.ParseAnthropicRequest(validReq1, profile, counter, promptcachesim.ParseOptions{HasVolatileTail: true})
	testutil.FailErr(t, "parse valid req1", err)
	vp2, err := promptcachesim.ParseAnthropicRequest(validReq2, profile, counter, promptcachesim.ParseOptions{HasVolatileTail: true})
	testutil.FailErr(t, "parse valid req2", err)
	if vp1.Positions[0].ContentHash != vp2.Positions[0].ContentHash {
		t.Fatal("valid control: expected identical standing digest across requests (I1/I14)")
	}
	inSysValid, inTailValid := inspectAnthropicRootGuidancePlacement(t, validReq1, "ROOT_AGENTS_GUIDANCE")
	if !inSysValid || inTailValid {
		t.Fatalf("valid control: expected root guidance before history, not in tail (inSys=%v inTail=%v)", inSysValid, inTailValid)
	}

	// Fault A (I1/I14): request-lifetime field rendered in standing mutates
	// standing ContentHash and invalidates standing reuse.
	badReq1 := buildAnthropicWireJSON(t, standingClean+"req-id=1 ", []string{strings.Repeat("h1 ", 80)}, "tail1", false)
	badReq2 := buildAnthropicWireJSON(t, standingClean+"req-id=2 ", []string{strings.Repeat("h1 ", 80), strings.Repeat("h2 ", 80)}, "tail2", false)
	bp1, err := promptcachesim.ParseAnthropicRequest(badReq1, profile, counter, promptcachesim.ParseOptions{HasVolatileTail: true})
	testutil.FailErr(t, "parse bad req1", err)
	bp2, err := promptcachesim.ParseAnthropicRequest(badReq2, profile, counter, promptcachesim.ParseOptions{HasVolatileTail: true})
	testutil.FailErr(t, "parse bad req2", err)
	if bp1.Positions[0].ContentHash == bp2.Positions[0].ContentHash {
		t.Fatal("expected I1/I14 detector to flag standing digest mutation from request-lifetime field")
	}

	// Fault B (placement + I18): root guidance moved after history into volatile tail.
	tailRootReq := buildAnthropicWireJSON(t, strings.Repeat("standing ", 100), []string{strings.Repeat("h1 ", 80)}, "tail1 "+rootGuidance, false)
	tp, err := promptcachesim.ParseAnthropicRequest(tailRootReq, profile, counter, promptcachesim.ParseOptions{HasVolatileTail: true})
	testutil.FailErr(t, "parse tail root guidance", err)
	inSysFault, inTailFault := inspectAnthropicRootGuidancePlacement(t, tailRootReq, "ROOT_AGENTS_GUIDANCE")
	if inSysFault || !inTailFault || !tp.Positions[len(tp.Positions)-1].Volatile {
		t.Fatalf("expected root guidance placement detector to flag volatile tail position (inSys=%v inTail=%v tailVolatile=%v)",
			inSysFault, inTailFault, tp.Positions[len(tp.Positions)-1].Volatile)
	}

	ref := []WorkloadStepSpec{{
		LogicalID: "step-1", AttemptIndex: 1, StepIndex: 1, Checkpoint: "cp1",
		ProducerKind: modelcall.ProducerCoordinator, Route: "anthropic", Model: "claude-opus-4-6",
		ReferenceBins:     promptcachesim.BillingBins{TotalInput: 1000, Read: 900, Uncached: 100},
		PriceSchedule:     sched,
		MaxUncachedTokens: 100,
		MinReadFloor:      900,
	}}
	// Valid control under I18 passes cleanly.
	cleanReport := EvaluateWorkloadCost("pc11-root-guidance-clean", ref, []CandidateStepObservation{{
		LogicalID: "step-1", AttemptIndex: 1, StepIndex: 1, ProducerKind: modelcall.ProducerCoordinator,
		Route: "anthropic", Model: "claude-opus-4-6",
		Bins: promptcachesim.BillingBins{TotalInput: 1000, Read: 900, Uncached: 100},
	}})
	if len(cleanReport.Violations) != 0 {
		t.Fatalf("valid control expected 0 violations, got %+v", cleanReport.Violations)
	}
	// Faulty tail-repeated root guidance fails I18.
	badReport := EvaluateWorkloadCost("pc11-root-guidance-tail", ref, []CandidateStepObservation{{
		LogicalID: "step-1", AttemptIndex: 1, StepIndex: 1, ProducerKind: modelcall.ProducerCoordinator,
		Route: "anthropic", Model: "claude-opus-4-6",
		Bins: promptcachesim.BillingBins{TotalInput: 5500, Read: 900, Uncached: 4600},
	}})
	if !badReport.HasViolation("I18", "") {
		t.Fatalf("expected I18 violation when root guidance moves into tail, got %+v", badReport.Violations)
	}
}

func inspectAnthropicRootGuidancePlacement(t *testing.T, raw json.RawMessage, sentinel string) (inSystem, inTail bool) {
	t.Helper()
	var wire struct {
		System []struct {
			Text string `json:"text"`
		} `json:"system"`
		Messages []struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"messages"`
	}
	testutil.FailErr(t, "decode anthropic wire for placement check", json.Unmarshal(raw, &wire))
	for _, blk := range wire.System {
		if strings.Contains(blk.Text, sentinel) {
			inSystem = true
		}
	}
	if len(wire.Messages) > 0 {
		last := wire.Messages[len(wire.Messages)-1]
		for _, blk := range last.Content {
			if strings.Contains(blk.Text, sentinel) {
				inTail = true
			}
		}
	}
	return inSystem, inTail
}

func testPC11FaultHiddenIllegalEdit(t *testing.T) {
	// Valid control: authorized summary publication with zero unattributed edits.
	cleanObs := observability.PromptCacheObservation{
		UsageReported: true,
		InputTokens:   10000,
		ReadTokens:    2000,
		WrittenTokens: 8000,
		SemanticChanges: []observability.PromptCacheSemanticChange{{
			Tier:         string(modelcall.PromptSourceTierHistory),
			SourceID:     "summary-1",
			OrdFrom:      1,
			OrdThrough:   10,
			Cause:        observability.BreakCauseAuthorizedChange,
			ReceiptKind:  string(modelcall.ReceiptSummaryPublished),
			Unattributed: false,
		}},
		PhysicalWrites: []observability.PromptCachePhysicalWrite{
			{Cause: observability.BreakCauseAuthorizedChange, Tokens: 8000, BillingBucket: "write_5m"},
		},
	}
	testutil.FailErr(t, "valid control break ledger", providerwire.ValidateBreakLedger(cleanObs))

	// Fault (I3/I12): unattributed survivor edit hidden behind summary_published.
	faultObs := cleanObs
	faultObs.SemanticChanges = append(append([]observability.PromptCacheSemanticChange(nil), cleanObs.SemanticChanges...),
		observability.PromptCacheSemanticChange{
			Tier:         string(modelcall.PromptSourceTierHistory),
			SourceID:     "msg-15",
			OrdFrom:      15,
			OrdThrough:   15,
			Cause:        observability.BreakCauseHostEdit,
			Unattributed: true,
		})
	err := providerwire.ValidateBreakLedger(faultObs)
	if err == nil || !strings.Contains(err.Error(), "unattributed history edit") {
		t.Fatalf("expected unattributed history edit error, got %v", err)
	}
}

func testPC11FaultMarkerTailAndOmittedBridge(t *testing.T) {
	sched := mustSyntheticTariff(t)
	profile := mustDirectClaudeProfile(t, sched)
	counter := promptcachesim.NewFixtureCounter("pc11-word-counter", func(s string) int {
		return len(strings.Fields(s))
	})

	// Valid control (I6): unmarked volatile tail produces zero wire violations.
	cleanWire := buildAnthropicWireJSON(t, strings.Repeat("sys ", 80), []string{strings.Repeat("h ", 80)}, strings.Repeat("tail ", 80), false)
	parsedClean, err := promptcachesim.ParseAnthropicRequest(cleanWire, profile, counter, promptcachesim.ParseOptions{HasVolatileTail: true})
	testutil.FailErr(t, "parse clean unmarked tail", err)
	if len(parsedClean.Violations) != 0 {
		t.Fatalf("valid control expected 0 violations, got %+v", parsedClean.Violations)
	}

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
	ns := promptcachesim.Namespace{RouteID: "anthropic-direct", Model: p1.Model}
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

// ObservedCutoffStep records one observed turn's cutoff decision from a real
// or simulated append sequence so I5 verifies observed traces, not hard-coded counts.
type ObservedCutoffStep struct {
	Step              int
	AppendedRows      int
	CutoffRow         int
	FeasibleHold      bool
	BindingConstraint string
}

// VerifyCutoffTraceI5 inspects an observed cutoff trace for I5 compliance:
// feasible held cutoffs never move gratuitously, every advance names its
// binding constraint, and uniform 2-row appends on a 32-row reserve advance at
// most ceil(appends/16) times.
func VerifyCutoffTraceI5(trace []ObservedCutoffStep) error {
	if len(trace) == 0 {
		return fmt.Errorf("I5: empty cutoff trace")
	}
	advances := 0
	for i := 1; i < len(trace); i++ {
		prev, cur := trace[i-1], trace[i]
		if cur.CutoffRow != prev.CutoffRow {
			if cur.FeasibleHold {
				return fmt.Errorf("I5: step %d advanced feasible held cutoff (%d -> %d) gratuitously",
					cur.Step, prev.CutoffRow, cur.CutoffRow)
			}
			if strings.TrimSpace(cur.BindingConstraint) == "" {
				return fmt.Errorf("I5: step %d cutoff advance (%d -> %d) missing binding constraint",
					cur.Step, prev.CutoffRow, cur.CutoffRow)
			}
			advances++
		}
	}
	appends := len(trace) - 1
	maxAllowed := (appends + 15) / 16
	if appends > 0 && advances > maxAllowed {
		return fmt.Errorf("I5: reserve-qualified cutoff advanced %d times over %d appends (max %d)",
			advances, appends, maxAllowed)
	}
	return nil
}

// ObservedRebuildStep records one observed dispatch's history-prefix reuse or
// rebuild behavior from a simulator run so I8 verifies observed traces.
type ObservedRebuildStep struct {
	Step           int
	TrackerLost    bool
	FeasibleAppend bool
	HistoryRead    int
	HistoryWritten int
	PriorHistory   int
}

// VerifyRebuildTraceI8 inspects an observed simulator trace for I8 compliance:
// tracker loss permits at most one charged history rebuild, and subsequent
// feasible appends must reuse the rebuilt history prefix rather than rebuilding.
func VerifyRebuildTraceI8(trace []ObservedRebuildStep) error {
	if len(trace) == 0 {
		return fmt.Errorf("I8: empty rebuild trace")
	}
	rebuildsAfterLoss := 0
	sawLoss := false
	for _, s := range trace {
		rebuilt := s.PriorHistory > 0 && s.HistoryRead == 0 && s.HistoryWritten >= s.PriorHistory
		if s.TrackerLost {
			sawLoss = true
			if rebuilt {
				rebuildsAfterLoss++
			}
			continue
		}
		if rebuilt && s.FeasibleAppend {
			if sawLoss {
				rebuildsAfterLoss++
			}
			return fmt.Errorf("I8: step %d uncaused history rebuild on feasible append (read=%d written=%d prior=%d rebuilds_after_loss=%d)",
				s.Step, s.HistoryRead, s.HistoryWritten, s.PriorHistory, rebuildsAfterLoss)
		}
	}
	if rebuildsAfterLoss > 1 {
		return fmt.Errorf("I8: %d history rebuilds after tracker loss (max 1)", rebuildsAfterLoss)
	}
	return nil
}

func runSimulatedRebuildTrace(t *testing.T, rebuildEveryRequest bool) []ObservedRebuildStep {
	t.Helper()
	sched := mustSyntheticTariff(t)
	profile := mustDirectClaudeProfile(t, sched)
	counter := promptcachesim.NewFixtureCounter("pc11-word-counter", func(s string) int {
		return len(strings.Fields(s))
	})
	clock := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	sim := promptcachesim.NewSimulator(clock)

	sys := strings.Repeat("sys ", 80)
	history := []string{strings.Repeat("h0 ", 80), strings.Repeat("h1 ", 80)}
	var trace []ObservedRebuildStep
	priorHistoryTokens := 0

	for step := 1; step <= 5; step++ {
		trackerLost := step == 3
		if step > 1 {
			history = append(history, fmt.Sprintf("step%d %s", step, strings.Repeat("tok ", 40)))
		}
		// Tracker loss at step 3 reprojects history once (new digest); faulty mode
		// reprojects history on every request from step 3 onward.
		rendered := append([]string(nil), history...)
		if trackerLost {
			rendered[0] = "rebuilt-once " + rendered[0]
		} else if rebuildEveryRequest && step > 3 {
			rendered[0] = fmt.Sprintf("rebuilt-step-%d %s", step, rendered[0])
		} else if step > 3 {
			rendered[0] = "rebuilt-once " + rendered[0]
		}

		wire := buildAnthropicWireJSON(t, sys, rendered, fmt.Sprintf("tail-%d", step), false)
		parsed, err := promptcachesim.ParseAnthropicRequest(wire, profile, counter, promptcachesim.ParseOptions{HasVolatileTail: true})
		testutil.FailErr(t, "parse rebuild trace step", err)
		ns := promptcachesim.Namespace{RouteID: "anthropic-direct", Model: parsed.Model}
		res, err := sim.Simulate(promptcachesim.SimRequest{Namespace: ns, Profile: profile, Counter: counter, Parsed: parsed})
		testutil.FailErr(t, "sim rebuild trace step", err)

		histRead := max(0, res.Bins.Read-80)
		trace = append(trace, ObservedRebuildStep{
			Step:           step,
			TrackerLost:    trackerLost,
			FeasibleAppend: step > 1 && !trackerLost,
			HistoryRead:    histRead,
			HistoryWritten: res.Bins.TotalWrites(),
			PriorHistory:   priorHistoryTokens,
		})
		priorHistoryTokens += 40
		if step == 1 {
			priorHistoryTokens = 160
		}
		clock.Advance(2 * time.Second)
	}
	return trace
}

func testPC11FaultOverAdvanceAndRebuild(t *testing.T) {
	// I5 valid observed trace: 32 uniform 2-row appends holding cutoff for 16
	// steps, jumping once at step 17 with binding constraint "fit_budget".
	validCutoffTrace := make([]ObservedCutoffStep, 0, 33)
	cutoff := 0
	for step := 0; step <= 32; step++ {
		feasible := true
		constraint := ""
		if step == 17 {
			feasible = false
			constraint = "fit_budget"
			cutoff = 32
		}
		validCutoffTrace = append(validCutoffTrace, ObservedCutoffStep{
			Step: step, AppendedRows: 2, CutoffRow: cutoff,
			FeasibleHold: feasible, BindingConstraint: constraint,
		})
	}
	testutil.FailErr(t, "valid control I5 trace", VerifyCutoffTraceI5(validCutoffTrace))

	// I5 fault trace: over-advancing a feasible held cut every 2 steps.
	faultCutoffTrace := append([]ObservedCutoffStep(nil), validCutoffTrace...)
	faultCutoffTrace[2].CutoffRow = 4
	faultCutoffTrace[2].FeasibleHold = true
	if err := VerifyCutoffTraceI5(faultCutoffTrace); err == nil || !strings.Contains(err.Error(), "I5:") {
		t.Fatalf("expected I5 gratuitous advance failure on observed trace, got %v", err)
	}

	// I8 valid observed trace: simulator run with tracker loss at step 3 causing
	// 1 charged rebuild, followed by warm reuse on steps 4 and 5.
	validRebuildTrace := runSimulatedRebuildTrace(t, false)
	testutil.FailErr(t, "valid control I8 simulator trace", VerifyRebuildTraceI8(validRebuildTrace))

	// I8 fault trace: simulator run rebuilding history on every request.
	faultRebuildTrace := runSimulatedRebuildTrace(t, true)
	if err := VerifyRebuildTraceI8(faultRebuildTrace); err == nil || !strings.Contains(err.Error(), "I8:") {
		t.Fatalf("expected I8 repeated rebuild failure on observed simulator trace, got %v", err)
	}
}

func testPC11FaultRefreshAccountingAndSkip(t *testing.T) {
	sched := mustSyntheticTariff(t)
	profile := mustDirectClaudeProfile(t, sched)
	counter := promptcachesim.NewFixtureCounter("pc11-word-counter", func(s string) int {
		return len(strings.Fields(s))
	})
	clock := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	sim := promptcachesim.NewSimulator(clock)

	// Seed standing (1h) + history (5m) prefix on independent simulator.
	prefixWire := buildAnthropicWireJSON(t, strings.Repeat("standing ", 100), []string{strings.Repeat("hist ", 120)}, "", false)
	parsed, err := promptcachesim.ParseAnthropicRequest(prefixWire, profile, counter, promptcachesim.ParseOptions{})
	testutil.FailErr(t, "parse refresh prefix", err)
	ns := promptcachesim.Namespace{RouteID: "anthropic-direct", Model: parsed.Model}
	_, err = sim.Simulate(promptcachesim.SimRequest{Namespace: ns, Profile: profile, Counter: counter, Parsed: parsed})
	testutil.FailErr(t, "seed refresh prefix", err)

	// Valid control: warm refresh at +4m reads full prefix (220 tokens, 0 writes).
	clock.Advance(4 * time.Minute)
	warmRes, err := sim.Simulate(promptcachesim.SimRequest{Namespace: ns, Profile: profile, Counter: counter, Parsed: parsed, IsRefresh: true})
	testutil.FailErr(t, "sim warm refresh", err)
	if warmRes.Bins.Read != 220 || warmRes.Bins.TotalWrites() != 0 {
		t.Fatalf("valid control warm refresh expected 220 read / 0 write, got %+v", warmRes.Bins)
	}

	// Fault A (I12 conserved false-read on cold refresh): advance +6m past 5m TTL
	// so independent simulator proves history is COLD (100 standing read, 120 write).
	clock.Advance(6 * time.Minute)
	coldRes, err := sim.Simulate(promptcachesim.SimRequest{Namespace: ns, Profile: profile, Counter: counter, Parsed: parsed, IsRefresh: true})
	testutil.FailErr(t, "sim cold refresh", err)
	if coldRes.Bins.TotalWrites() != 120 || coldRes.Bins.Read != 100 {
		t.Fatalf("expected cold simulator to charge 120 write / 100 standing read, got %+v", coldRes.Bins)
	}
	// Candidate claims a CONSERVED all-read receipt (passes VerifyConservation
	// yet falsifies cold refresh as a read).
	falseReadBins := promptcachesim.BillingBins{TotalInput: 220, Read: 220}
	testutil.FailErr(t, "false-read bins are conserved", falseReadBins.VerifyConservation())
	if falseReadBins.Read == coldRes.Bins.Read && falseReadBins.TotalWrites() == coldRes.Bins.TotalWrites() {
		t.Fatal("expected independent cold simulator to refute conserved false-read classification (I12)")
	}

	// Fault B (I12 double-count conservation): non-conserved read+write fails conservation.
	doubleCounted := promptcachesim.BillingBins{
		TotalInput: 120000, Read: 120000, WriteByTTL: map[time.Duration]int{5 * time.Minute: 100000},
	}
	if err := doubleCounted.VerifyConservation(); err == nil {
		t.Fatal("expected BillingBins.VerifyConservation to reject double-counted writes")
	}

	// Fault C (I13 stopped/ineligible lease): real cacherefresh.Manager rejects
	// stopped leases and ineligible triggers while accepting active eligible leases.
	eligibleLease := cacherefresh.Lease{
		SessionID: "s1", AgentID: "coord", LeaseID: "lease-1",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerSessionProgram},
	}
	if !eligibleLease.IsEligible() {
		t.Fatal("valid control: expected TriggerSessionProgram lease to be eligible")
	}
	ineligibleLease := cacherefresh.Lease{
		SessionID: "s1", AgentID: "coord", LeaseID: "lease-2",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerHumanApproval},
	}
	if ineligibleLease.IsEligible() {
		t.Fatal("expected TriggerHumanApproval lease to be ineligible (I13)")
	}
	mgr := cacherefresh.NewManager(clock, cacherefresh.Hooks{})
	mgr.Stop()
	if mgr.TransferToPark(eligibleLease) {
		t.Fatal("expected stopped cacherefresh.Manager to refuse TransferToPark (I13)")
	}

	// Fault D (I13/I18 skipped profitable refresh): valid control saves 108,000
	// base units; skipping refresh fails favorable comparison.
	warm120k := promptcachesim.BillingBins{TotalInput: 120000, Read: 120000}
	cold120k := promptcachesim.BillingBins{
		TotalInput: 120000, Read: 20000, WriteByTTL: map[time.Duration]int{5 * time.Minute: 100000},
	}
	validEcon, err := CompareRefreshVsNoRefresh(
		[]promptcachesim.BillingBins{warm120k, warm120k, warm120k},
		[]promptcachesim.BillingBins{cold120k},
		sched,
	)
	testutil.FailErr(t, "valid profitable refresh comparison", err)
	if !validEcon.StrictlyFavorable || validEcon.Savings.Cmp(big.NewRat(108000, 1)) != 0 {
		t.Fatalf("valid control expected 108000 savings, got %+v", validEcon)
	}
	skippedEcon, err := CompareRefreshVsNoRefresh(
		[]promptcachesim.BillingBins{cold120k},
		[]promptcachesim.BillingBins{warm120k, warm120k, warm120k},
		sched,
	)
	testutil.FailErr(t, "skipped refresh comparison", err)
	if skippedEcon.StrictlyFavorable {
		t.Fatalf("expected skipped profitable refresh to fail I13/I18 comparison, got %+v", skippedEcon)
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

	// Valid control: both producers present within declared ceilings -> 0 violations.
	cleanReport := ReconcileObservedAttempts(manifest, []ObservedWireAttempt{
		{
			TransportID: "t1", Route: "anthropic", RouteID: "anthropic-direct", Model: "claude-opus-4-6",
			ProducerKind: modelcall.ProducerCoordinator, StepIndex: 1, InputTokens: 2000, StatusCode: 200,
		},
		{
			TransportID: "t2", Route: "anthropic", RouteID: "anthropic-direct", Model: "claude-opus-4-6",
			ProducerKind: modelcall.ProducerFileBriefing, StepIndex: 1, InputTokens: 800, StatusCode: 200,
		},
	}, ReconcileOptions{EnforceExactCounts: true})
	if len(cleanReport.Violations) != 0 {
		t.Fatalf("valid control expected 0 violations, got %v", cleanReport.Violations)
	}

	// Fault A (PC03): omit required file_briefing send -> exact missing-producer violation.
	omittedReport := ReconcileObservedAttempts(manifest, []ObservedWireAttempt{{
		TransportID: "t1", Route: "anthropic", RouteID: "anthropic-direct", Model: "claude-opus-4-6",
		ProducerKind: modelcall.ProducerCoordinator, StepIndex: 1, InputTokens: 2000, StatusCode: 200,
	}}, ReconcileOptions{EnforceExactCounts: true})
	wantMissing := "producer file_briefing: missing logical sends (0 < expected 1)"
	if len(omittedReport.Violations) != 1 || omittedReport.Violations[0] != wantMissing {
		t.Fatalf("omitted background send violations = %v, want exact [%q]", omittedReport.Violations, wantMissing)
	}

	// Fault B (I16): file_briefing bypasses its declared 1000-token ceiling -> exact payload violation.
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
	wantOversized := "attempt[1] (file_briefing step 1): input tokens 2500 exceeds independent allowance 1000 (file-briefing.yaml)"
	if len(oversizedReport.Violations) != 1 || oversizedReport.Violations[0] != wantOversized {
		t.Fatalf("oversized background send violations = %v, want exact [%q]", oversizedReport.Violations, wantOversized)
	}
}

func testPC11FaultExplicitWindowLimits(t *testing.T) {
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "load shipped config budgets", err)
	cells := WindowSweepCells(cfg)
	var auto1M, explicit1M WindowCell
	for _, c := range cells {
		if c.PhysicalWindowTokens == 1048576 && c.Mode == WindowSourceAuto {
			auto1M = c
		}
		if c.PhysicalWindowTokens == 1048576 && c.Mode == WindowSourceExplicit {
			explicit1M = c
		}
	}
	// Fault A (I16 positive explicit-history case): explicit 1M must exceed auto
	// maxLive cap rather than capping legal explicit history at the auto ceiling.
	if explicit1M.EffectiveLiveBudgetTokens <= auto1M.EffectiveLiveBudgetTokens {
		t.Fatalf("explicit 1M budget (%d) must exceed auto cap (%d)",
			explicit1M.EffectiveLiveBudgetTokens, auto1M.EffectiveLiveBudgetTokens)
	}
	// Fault B (I17): explicit window must NOT enlarge per-payload inline ceiling
	// beyond the auto content-sizing ceiling for the same true window.
	sched := mustSyntheticTariff(t)
	ref := []WorkloadStepSpec{{
		LogicalID: "exp-1", AttemptIndex: 1, StepIndex: 1, Checkpoint: "cp1",
		ProducerKind: modelcall.ProducerCoordinator, Route: "anthropic", Model: "claude-opus-4-6",
		ReferenceBins:     promptcachesim.BillingBins{TotalInput: 250000, Read: 240000, Uncached: 10000},
		PriceSchedule:     sched,
		MaxUncachedTokens: 10000,
		MinReadFloor:      240000,
		// Legal explicit history above auto maxLive (250k > 196608).
		SessionUsableInput:                    explicit1M.EffectiveLiveBudgetTokens,
		ProviderUsableInputAfterOutputReserve: explicit1M.EffectiveLiveBudgetTokens,
	}}
	// Valid control: legal explicit history (250k) with inline tool payload within limit.
	validReport := EvaluateWorkloadCost("pc11-explicit-valid", ref, []CandidateStepObservation{{
		LogicalID: "exp-1", AttemptIndex: 1, StepIndex: 1, ProducerKind: modelcall.ProducerCoordinator,
		Route: "anthropic", Model: "claude-opus-4-6",
		Bins:                   promptcachesim.BillingBins{TotalInput: 250000, Read: 240000, Uncached: 10000},
		SerializedInputTokens:  250000,
		LogicalToolResultBytes: []int{4096},
		MaxToolResultBytes:     8192,
	}})
	if len(validReport.Violations) != 0 {
		t.Fatalf("valid explicit-window control expected 0 violations, got %+v", validReport.Violations)
	}
	// Faulty explicit-window content growth exceeds MaxToolResultBytes (I17).
	faultReport := EvaluateWorkloadCost("pc11-explicit-growth-fault", ref, []CandidateStepObservation{{
		LogicalID: "exp-1", AttemptIndex: 1, StepIndex: 1, ProducerKind: modelcall.ProducerCoordinator,
		Route: "anthropic", Model: "claude-opus-4-6",
		Bins:                   promptcachesim.BillingBins{TotalInput: 250000, Read: 240000, Uncached: 10000},
		SerializedInputTokens:  250000,
		LogicalToolResultBytes: []int{32768},
		MaxToolResultBytes:     8192,
	}})
	if !faultReport.HasViolation("I17", "") {
		t.Fatalf("expected I17 violation on explicit-window inline payload growth, got %+v", faultReport.Violations)
	}
}
