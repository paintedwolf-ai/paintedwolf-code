package promptcache

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

const candidatePairedDeciderMode = "decidetest_fake"

// candidatePairedRecorder captures sanitized wire exchanges during a
// TestPC03Host48CellWorkloadMatrix cell and exports them in the exact
// PairedCaptureReceipt JSONL format when PW_CANDIDATE_PAIRED_CAPTURE_DIR is set.
type candidatePairedRecorder struct {
	mu              sync.Mutex
	enabled         bool
	outDir          string
	cellID          string
	workload        string
	winSpec         host48WindowSpec
	routeKind       string
	routeID         string
	modelID         string
	hasVolatileTail bool
	lastTS          time.Time
	exchanges       []PairedCapturedExchange
	coordCalls      int
	workerCalls     int
	utilityCalls    int
	firstCoordTools int
}

func newCandidatePairedRecorder(
	cellID, workload string,
	winSpec host48WindowSpec,
	routeKind, routeID, modelID string,
) *candidatePairedRecorder {
	outDir := strings.TrimSpace(os.Getenv("PW_CANDIDATE_PAIRED_CAPTURE_DIR"))
	return newCandidatePairedRecorderAt(outDir, cellID, workload, winSpec, routeKind, routeID, modelID)
}

func newCandidatePairedRecorderAt(
	outDir, cellID, workload string,
	winSpec host48WindowSpec,
	routeKind, routeID, modelID string,
) *candidatePairedRecorder {
	return &candidatePairedRecorder{
		enabled:         strings.TrimSpace(outDir) != "",
		outDir:          strings.TrimSpace(outDir),
		cellID:          cellID,
		workload:        workload,
		winSpec:         winSpec,
		routeKind:       routeKind,
		routeID:         routeID,
		modelID:         modelID,
		hasVolatileTail: routeKind == "direct_claude",
	}
}

func (rec *candidatePairedRecorder) Record(
	r *http.Request,
	raw []byte,
	lid string,
	prod modelcall.SessionProducerKind,
	stepIdx int,
	gotRouteID, sessionID, ep string,
	statusCode int,
	res *promptcachesim.SimResult,
) {
	if rec == nil || !rec.enabled {
		return
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()

	seq := len(rec.exchanges) + 1
	producer, purpose := classifyCandidateProducer(prod)
	switch prod {
	case modelcall.ProducerCoordinator:
		rec.coordCalls++
		if rec.coordCalls == 1 {
			rec.firstCoordTools = countCandidateWireTools(raw)
		}
	case modelcall.ProducerWorker:
		rec.workerCalls++
	default:
		rec.utilityCalls++
	}

	now := time.Now().UTC()
	if !rec.lastTS.IsZero() && !now.After(rec.lastTS) {
		now = rec.lastTS.Add(time.Nanosecond)
	}
	rec.lastTS = now

	routeID := strings.TrimSpace(gotRouteID)
	if routeID == "" {
		routeID = rec.routeID
	}
	modelID := rec.modelID
	if res != nil && strings.TrimSpace(res.Model) != "" {
		modelID = res.Model
	}
	ex := PairedCapturedExchange{
		Sequence:         seq,
		Timestamp:        now.Format(time.RFC3339Nano),
		Method:           r.Method,
		Path:             ep,
		Route:            r.Method + " " + ep,
		RouteID:          routeID,
		Model:            modelID,
		Producer:         producer,
		Purpose:          purpose,
		LogicalID:        lid,
		SessionID:        sessionID,
		StepIndex:        stepIdx,
		Host:             r.Host,
		RemoteAddr:       r.RemoteAddr,
		Headers:          sanitizeCandidateHeaders(r.Header),
		BodySHA256:       hashCandidateRawBody(raw),
		StatusCode:       statusCode,
		PrimaryCause:     deriveCandidatePrimaryCause(res, seq == 1),
		HasVolatileTail:  rec.hasVolatileTail,
		SourceProvenance: true,
	}
	if json.Valid(raw) {
		ex.RawBody = append(json.RawMessage(nil), raw...)
	}
	rec.exchanges = append(rec.exchanges, ex)
}

func (rec *candidatePairedRecorder) Export(
	t *testing.T,
	inv HostWorkloadCellInventory,
	completion PairedCompletionEvidence,
) string {
	t.Helper()
	if rec == nil || !rec.enabled {
		return ""
	}
	rec.mu.Lock()
	exchanges := append([]PairedCapturedExchange(nil), rec.exchanges...)
	coordCalls := rec.coordCalls
	workerCalls := rec.workerCalls
	utilityCalls := rec.utilityCalls
	firstCoordTools := rec.firstCoordTools
	rec.mu.Unlock()

	outcome := "complete"
	incomparableReason := ""
	if inv.Outcome != HostCellOutcomePassedPositive {
		outcome = "incomparable"
		incomparableReason = inv.RefusalReason
		if incomparableReason == "" {
			incomparableReason = string(inv.Outcome)
		}
	}

	receipt := PairedCaptureReceipt{
		Summary: PairedCaptureSummary{
			CellID:               rec.cellID,
			Workload:             rec.workload,
			WindowMode:           rec.winSpec.ID,
			WindowTokens:         rec.winSpec.WindowTokens,
			WindowSource:         rec.winSpec.WindowSource,
			Route:                rec.routeKind,
			RouteID:              rec.routeID,
			Model:                rec.modelID,
			DeciderMode:          candidatePairedDeciderMode,
			Outcome:              outcome,
			IncomparableReason:   incomparableReason,
			TotalExchanges:       len(exchanges),
			CoordinatorCalls:     coordCalls,
			WorkerCalls:          workerCalls,
			UtilityCalls:         utilityCalls,
			FirstCoordTools:      firstCoordTools,
			Boot1PostBootBlocked: 0,
			Boot2PostBootBlocked: 0,
			PostBootBlocked:      0,
			ExplicitCapProven:    inv.ExplicitCapProven,
			Completion:           completion,
		},
		Exchanges: exchanges,
	}
	if rec.workload == "implementation_long" && rec.winSpec.ID == "1m_explicit" && outcome == "complete" {
		if !receipt.Summary.ExplicitCapProven || len(receipt.Exchanges) == 0 {
			t.Fatalf("%s: 1m_explicit export missing explicit cap evidence (proven=%v exchanges=%d)",
				rec.cellID, receipt.Summary.ExplicitCapProven, len(receipt.Exchanges))
		}
	}

	fileName := pairedCaptureFileName(rec.workload, rec.winSpec.ID, rec.routeKind)
	outPath := filepath.Join(rec.outDir, fileName)
	writeCandidateCaptureJSONL(t, outPath, receipt)
	assertCandidateExportSanitized(t, outPath)
	return outPath
}

func pairedCaptureFileName(workload, windowMode, routeKind string) string {
	return fmt.Sprintf("%s__%s__%s__%s.jsonl", workload, windowMode, routeKind, candidatePairedDeciderMode)
}

func classifyCandidateProducer(prod modelcall.SessionProducerKind) (producer, purpose string) {
	switch prod {
	case modelcall.ProducerCoordinator:
		return string(modelcall.ProducerCoordinator), ""
	case modelcall.ProducerWorker:
		return string(modelcall.ProducerWorker), ""
	default:
		p := strings.TrimSpace(string(prod))
		if p == "" {
			p = "unknown"
		}
		return p, p
	}
}

func deriveCandidatePrimaryCause(res *promptcachesim.SimResult, isFirst bool) string {
	if res != nil {
		bestWriteTokens := -1
		var bestWriteCause promptcachesim.EntryCause
		for _, iv := range res.Intervals {
			if iv.Bin == "write" && iv.PrimaryCause != "" {
				span := iv.EndTokens - iv.StartTokens
				if span > bestWriteTokens {
					bestWriteTokens = span
					bestWriteCause = iv.PrimaryCause
				}
			}
		}
		if bestWriteCause != "" {
			return string(bestWriteCause)
		}
		for _, iv := range res.Intervals {
			if iv.Bin == "uncached" && iv.PrimaryCause != "" && iv.PrimaryCause != promptcachesim.CauseCacheHit {
				return string(iv.PrimaryCause)
			}
		}
		for _, iv := range res.Intervals {
			if iv.PrimaryCause != "" {
				return string(iv.PrimaryCause)
			}
		}
	}
	if isFirst {
		return string(promptcachesim.CauseCold)
	}
	return string(promptcachesim.CauseCacheHit)
}

func sanitizeCandidateHeaders(in http.Header) map[string][]string {
	out := make(map[string][]string, len(in))
	for k, vals := range in {
		if isCandidateSensitiveHeader(k) {
			continue
		}
		cp := make([]string, 0, len(vals))
		for _, v := range vals {
			if containsCandidateSecretToken(v) {
				continue
			}
			cp = append(cp, v)
		}
		if len(cp) > 0 {
			out[k] = cp
		}
	}
	return out
}

func isCandidateSensitiveHeader(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "authorization", "x-api-key", "proxy-authorization", "cookie", "set-cookie", "x-auth-token",
		strings.ToLower(hdrTestCorrelation):
		return true
	default:
		return false
	}
}

func containsCandidateSecretToken(s string) bool {
	for _, secret := range candidateForbiddenSecretTokens {
		if strings.Contains(s, secret) {
			return true
		}
	}
	return false
}

var candidateForbiddenSecretTokens = []string{
	"fixture-openai-key",
	"fixture-anthropic-key",
	corrTokenPrefix,
	"pw-base-paired-corr:",
}

func countCandidateWireTools(raw []byte) int {
	var wire struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return 0
	}
	return len(wire.Tools)
}

func hashCandidateRawBody(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func writeCandidateCaptureJSONL(t *testing.T, path string, receipt PairedCaptureReceipt) {
	t.Helper()
	testutil.FailErr(t, "mkdir candidate paired capture dir", os.MkdirAll(filepath.Dir(path), 0o755))
	f, err := os.Create(path)
	testutil.FailErr(t, "create candidate paired capture jsonl", err)
	defer func() { testutil.FailErr(t, "close candidate paired capture jsonl", f.Close()) }()

	bw := bufio.NewWriter(f)
	enc := json.NewEncoder(bw)
	for _, ex := range receipt.Exchanges {
		testutil.FailErr(t, "encode candidate capture exchange", enc.Encode(map[string]any{
			"record_type": "exchange",
			"exchange":    ex,
		}))
	}
	testutil.FailErr(t, "encode candidate capture summary", enc.Encode(map[string]any{
		"record_type": "summary",
		"summary":     receipt.Summary,
	}))
	testutil.FailErr(t, "flush candidate paired capture jsonl", bw.Flush())
}

func assertCandidateExportSanitized(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read candidate paired capture jsonl", err)
	exported := string(raw)
	for _, secret := range candidateForbiddenSecretTokens {
		if strings.Contains(exported, secret) {
			t.Fatalf("exported candidate capture JSONL %q leaked sensitive token %q", path, secret)
		}
	}
	scanner := bufio.NewScanner(strings.NewReader(exported))
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var rec struct {
			RecordType string                 `json:"record_type"`
			Exchange   PairedCapturedExchange `json:"exchange"`
		}
		testutil.FailErr(t, "unmarshal candidate capture jsonl line", json.Unmarshal([]byte(line), &rec))
		if rec.RecordType == "exchange" {
			for k := range rec.Exchange.Headers {
				if isCandidateSensitiveHeader(k) {
					t.Fatalf("exported exchange %d leaked sensitive header %q", rec.Exchange.Sequence, k)
				}
			}
		}
	}
	testutil.FailErr(t, "scan candidate capture jsonl", scanner.Err())
}

// PairedReplayCellResult is one cell's structured outcome in the PC11
// env-driven 48-cell paired comparison report. Cost deltas are omitted unless
// Comparable is true and both sides are priced.
type PairedReplayCellResult struct {
	CellID                     string         `json:"cell_id"`
	Workload                   string         `json:"workload"`
	WindowMode                 string         `json:"window_mode"`
	Route                      string         `json:"route"`
	Model                      string         `json:"model,omitempty"`
	Status                     string         `json:"status"`
	Comparable                 bool           `json:"comparable"`
	EquivalentWork             bool           `json:"equivalent_work"`
	BaseOutcome                string         `json:"base_outcome,omitempty"`
	CandidateOutcome           string         `json:"candidate_outcome,omitempty"`
	BaseExchanges              int            `json:"base_exchanges,omitempty"`
	CandidateExchanges         int            `json:"candidate_exchanges,omitempty"`
	BaseTotalInput             int            `json:"base_total_input,omitempty"`
	CandidateTotalInput        int            `json:"candidate_total_input,omitempty"`
	BaseReadTokens             int            `json:"base_read_tokens,omitempty"`
	CandidateReadTokens        int            `json:"candidate_read_tokens,omitempty"`
	BaseWriteTokens            int            `json:"base_write_tokens,omitempty"`
	CandidateWriteTokens       int            `json:"candidate_write_tokens,omitempty"`
	BaseReadRatio              string         `json:"base_read_ratio,omitempty"`
	CandidateReadRatio         string         `json:"candidate_read_ratio,omitempty"`
	BaseVolatileViolations     int            `json:"base_volatile_tail_violations,omitempty"`
	CandVolatileViolations     int            `json:"candidate_volatile_tail_violations,omitempty"`
	ExplicitCapProven          bool           `json:"explicit_cap_proven,omitempty"`
	ModeledCostDelta           string         `json:"modeled_cost_delta,omitempty"`
	SavingsPct                 string         `json:"savings_pct,omitempty"`
	ByCauseWriteDeltas         map[string]int `json:"by_cause_write_deltas,omitempty"`
	IncomparableOrErrorReasons []string       `json:"incomparable_or_error_reasons,omitempty"`
	Unknowns                   []string       `json:"unknowns,omitempty"`
}

// PairedReplaySummaryReport separates comparable/priced cells from unpriced,
// incomparable, and failed/unmatched cells explicitly.
type PairedReplaySummaryReport struct {
	EvidenceLabel           string                   `json:"evidence_label"`
	CounterIdentity         string                   `json:"counter_identity"`
	PriceScheduleName       string                   `json:"price_schedule_name"`
	BaseDir                 string                   `json:"base_dir"`
	CandidateDir            string                   `json:"candidate_dir"`
	ExpectedCells           int                      `json:"expected_cells"`
	ComparablePricedCount   int                      `json:"comparable_priced_count"`
	ComparableUnpricedCount int                      `json:"comparable_unpriced_count"`
	IncomparableCount       int                      `json:"incomparable_count"`
	FailedOrUnmatchedCount  int                      `json:"failed_or_unmatched_count"`
	ComparablePricedCells   []PairedReplayCellResult `json:"comparable_priced_cells"`
	ComparableUnpricedCells []PairedReplayCellResult `json:"comparable_unpriced_cells"`
	IncomparableCells       []PairedReplayCellResult `json:"incomparable_cells"`
	FailedOrUnmatchedCells  []PairedReplayCellResult `json:"failed_or_unmatched_cells"`
}

func resolvePairedReplayProfile(
	routeKind, modelID string,
	sched promptcachesim.PriceSchedule,
) promptcachesim.ResolvedProfile {
	if routeKind == "direct_claude" {
		if strings.TrimSpace(modelID) == "" {
			modelID = "claude-sonnet-4-6"
		}
		policy := providerprofile.PromptCachePolicy{
			Profile: "anthropic",
			Mode:    providerprofile.PromptCacheExplicitBreakpoints,
			Lifetime: providerprofile.PromptCacheLifetime{
				Standing: providerprofile.CacheDuration(time.Hour),
				History:  providerprofile.CacheDuration(5 * time.Minute),
			},
		}
		return promptcachesim.ResolveProfile(
			policy,
			promptcachesim.GrammarAnthropicMessages,
			modelID,
			promptcachesim.WithPriceSchedule(sched),
		)
	}
	if strings.TrimSpace(modelID) == "" {
		modelID = "gpt-5.4"
	}
	policy := providerprofile.PromptCachePolicy{
		Mode: providerprofile.PromptCacheAutomaticPrefix,
	}
	return promptcachesim.ResolveProfile(
		policy,
		promptcachesim.GrammarOpenAIChat,
		modelID,
		promptcachesim.WithPriceSchedule(sched),
		promptcachesim.WithResidency(pc03OpenAIResidency()),
	)
}

func formatRatPct(r *big.Rat) string {
	if r == nil {
		return ""
	}
	f, _ := r.Float64()
	return fmt.Sprintf("%.2f%%", f)
}

func formatRatFloat(r *big.Rat) string {
	if r == nil {
		return ""
	}
	f, _ := r.Float64()
	return fmt.Sprintf("%.4f", f)
}

func replayOnePairedCell(
	baseDir, candDir, workload string,
	winSpec host48WindowSpec,
	routeKind string,
	sched promptcachesim.PriceSchedule,
	counter promptcachesim.UnitCounter,
) PairedReplayCellResult {
	cellID := fmt.Sprintf("%s/%s/%s", workload, winSpec.ID, routeKind)
	fileName := pairedCaptureFileName(workload, winSpec.ID, routeKind)
	basePath := filepath.Join(baseDir, fileName)
	candPath := filepath.Join(candDir, fileName)

	baseReceipt, baseErr := LoadPairedCaptureReceipt(basePath)
	candReceipt, candErr := LoadPairedCaptureReceipt(candPath)
	if baseErr != nil || candErr != nil {
		var reasons []string
		if baseErr != nil {
			reasons = append(reasons, "base_load_error:"+baseErr.Error())
		}
		if candErr != nil {
			reasons = append(reasons, "candidate_load_error:"+candErr.Error())
		}
		return PairedReplayCellResult{
			CellID:                     cellID,
			Workload:                   workload,
			WindowMode:                 winSpec.ID,
			Route:                      routeKind,
			Status:                     "failed_or_unmatched",
			IncomparableOrErrorReasons: reasons,
		}
	}

	modelID := strings.TrimSpace(candReceipt.Summary.Model)
	if modelID == "" {
		modelID = strings.TrimSpace(baseReceipt.Summary.Model)
	}
	profile := resolvePairedReplayProfile(routeKind, modelID, sched)
	rep, err := ComparePairedCaptures(baseReceipt, candReceipt, profile, counter)
	if err != nil {
		return PairedReplayCellResult{
			CellID:                     cellID,
			Workload:                   workload,
			WindowMode:                 winSpec.ID,
			Route:                      routeKind,
			Model:                      modelID,
			Status:                     "failed_or_unmatched",
			BaseOutcome:                baseReceipt.Summary.Outcome,
			CandidateOutcome:           candReceipt.Summary.Outcome,
			IncomparableOrErrorReasons: []string{"compare_error:" + err.Error()},
		}
	}

	cell := PairedReplayCellResult{
		CellID:                 cellID,
		Workload:               workload,
		WindowMode:             winSpec.ID,
		Route:                  routeKind,
		Model:                  modelID,
		Comparable:             rep.Comparable,
		EquivalentWork:         rep.EquivalentWork,
		BaseOutcome:            baseReceipt.Summary.Outcome,
		CandidateOutcome:       candReceipt.Summary.Outcome,
		BaseExchanges:          rep.Base.ExchangesEvaluated,
		CandidateExchanges:     rep.Candidate.ExchangesEvaluated,
		BaseTotalInput:         rep.Base.Bins.TotalInput,
		CandidateTotalInput:    rep.Candidate.Bins.TotalInput,
		BaseReadTokens:         rep.Base.Bins.Read,
		CandidateReadTokens:    rep.Candidate.Bins.Read,
		BaseWriteTokens:        rep.Base.Bins.TotalWrites(),
		CandidateWriteTokens:   rep.Candidate.Bins.TotalWrites(),
		BaseReadRatio:          formatRatFloat(rep.Base.ReadRatio),
		CandidateReadRatio:     formatRatFloat(rep.Candidate.ReadRatio),
		BaseVolatileViolations: rep.Base.VolatileTailViolations,
		CandVolatileViolations: rep.Candidate.VolatileTailViolations,
		ExplicitCapProven:      candReceipt.Summary.ExplicitCapProven,
		Unknowns:               rep.Unknowns,
	}
	switch {
	case rep.Comparable && rep.ModeledCostDelta != nil:
		cell.Status = "comparable_priced"
		cell.ModeledCostDelta = formatRatFloat(rep.ModeledCostDelta)
		cell.SavingsPct = formatRatPct(rep.SavingsPct)
		cell.ByCauseWriteDeltas = rep.ByCauseWriteDeltas
	case rep.Comparable:
		cell.Status = "comparable_unpriced"
		cell.ByCauseWriteDeltas = rep.ByCauseWriteDeltas
	default:
		cell.Status = "incomparable"
		cell.IncomparableOrErrorReasons = rep.IncomparableReasons
	}
	return cell
}

// TestPC11ReplayPairedCapturesFromEnv replays matching 48-cell baseline and
// candidate JSONL wire captures when PW_PAIRED_BASE_DIR and
// PW_PAIRED_CANDIDATE_DIR are set. When unset, it returns cleanly with 0 skips.
func TestPC11ReplayPairedCapturesFromEnv(t *testing.T) {
	baseDir := strings.TrimSpace(os.Getenv("PW_PAIRED_BASE_DIR"))
	candDir := strings.TrimSpace(os.Getenv("PW_PAIRED_CANDIDATE_DIR"))
	if baseDir == "" || candDir == "" {
		return
	}

	sched := mustSyntheticTariff(t)
	counter := promptcachesim.NewFixtureCounter("pc11-paired-replay-char4", func(s string) int {
		return max(1, len(s)/4)
	})
	summary := PairedReplaySummaryReport{
		EvidenceLabel:           EvidenceLabelModeledOffline,
		CounterIdentity:         counter.Identity,
		PriceScheduleName:       sched.Name,
		BaseDir:                 baseDir,
		CandidateDir:            candDir,
		ExpectedCells:           len(host48Workloads) * len(host48WindowSpecs) * len(host48Routes),
		ComparablePricedCells:   make([]PairedReplayCellResult, 0, 48),
		ComparableUnpricedCells: make([]PairedReplayCellResult, 0),
		IncomparableCells:       make([]PairedReplayCellResult, 0),
		FailedOrUnmatchedCells:  make([]PairedReplayCellResult, 0),
	}

	var table strings.Builder
	table.WriteString("CELL | STATUS | BASE_RD/WR | CAND_RD/WR | VOLATILE(B/C) | SAVINGS | REASONS\n")
	for _, workload := range host48Workloads {
		for _, winSpec := range host48WindowSpecs {
			for _, routeKind := range host48Routes {
				cell := replayOnePairedCell(baseDir, candDir, workload, winSpec, routeKind, sched, counter)
				switch cell.Status {
				case "comparable_priced":
					summary.ComparablePricedCells = append(summary.ComparablePricedCells, cell)
				case "comparable_unpriced":
					summary.ComparableUnpricedCells = append(summary.ComparableUnpricedCells, cell)
				case "incomparable":
					summary.IncomparableCells = append(summary.IncomparableCells, cell)
				default:
					summary.FailedOrUnmatchedCells = append(summary.FailedOrUnmatchedCells, cell)
				}
				savings := cell.SavingsPct
				if savings == "" {
					savings = "WITHHELD"
				}
				fmt.Fprintf(&table, "%s | %s | %d/%d | %d/%d | %d/%d | %s | %s\n",
					cell.CellID, cell.Status,
					cell.BaseReadTokens, cell.BaseWriteTokens,
					cell.CandidateReadTokens, cell.CandidateWriteTokens,
					cell.BaseVolatileViolations, cell.CandVolatileViolations,
					savings, strings.Join(cell.IncomparableOrErrorReasons, "; "))
			}
		}
	}
	summary.ComparablePricedCount = len(summary.ComparablePricedCells)
	summary.ComparableUnpricedCount = len(summary.ComparableUnpricedCells)
	summary.IncomparableCount = len(summary.IncomparableCells)
	summary.FailedOrUnmatchedCount = len(summary.FailedOrUnmatchedCells)

	t.Logf("PC11 Paired Replay Summary (priced=%d unpriced=%d incomparable=%d failed_or_unmatched=%d):\n%s",
		summary.ComparablePricedCount, summary.ComparableUnpricedCount,
		summary.IncomparableCount, summary.FailedOrUnmatchedCount, table.String())

	if outPath := strings.TrimSpace(os.Getenv("PW_PAIRED_REPORT_OUT")); outPath != "" {
		testutil.FailErr(t, "mkdir PW_PAIRED_REPORT_OUT", os.MkdirAll(filepath.Dir(outPath), 0o755))
		raw, err := json.MarshalIndent(summary, "", "  ")
		testutil.FailErr(t, "marshal paired replay report", err)
		testutil.FailErr(t, "write PW_PAIRED_REPORT_OUT", os.WriteFile(outPath, append(raw, '\n'), 0o600))
	}
}

// TestPC11PairedCandidateExportRoundTrip verifies candidate JSONL export,
// header/secret sanitization, 1m_explicit cap preservation, and
// LoadPairedCaptureReceipt + ComparePairedCaptures round-trip in <1s.
func TestPC11PairedCandidateExportRoundTrip(t *testing.T) {
	outDir := t.TempDir()
	winSpec := host48WindowSpec{ID: "1m_explicit", WindowTokens: 1048576, WindowSource: compaction.WindowSourceExplicit}
	cellID := "implementation_long/1m_explicit/direct_claude"
	routeID := "pc03-h48-implementation_long-1m_explicit-direct_claude"
	modelID := "claude-sonnet-4-6"

	rec := newCandidatePairedRecorderAt(outDir, cellID, "implementation_long", winSpec, "direct_claude", routeID, modelID)
	standing := strings.Repeat("standing ", 120)
	h1 := strings.Repeat("turn1 ", 80)
	h2 := strings.Repeat("turn2 ", 80)
	body1 := buildAnthropicWireJSONForModel(t, modelID, standing, []string{h1}, "tail1", false)
	body2 := buildAnthropicWireJSONForModel(t, modelID, standing, []string{h1, h2}, "tail2", false)

	req1 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9999/v1/messages", nil)
	req1.Header.Set("Authorization", "Bearer fixture-openai-key")
	req1.Header.Set("X-Api-Key", "fixture-anthropic-key")
	req1.Header.Set(hdrTestCorrelation, corrTokenPrefix+"call-1|coordinator|1|"+routeID+"|sess-1")
	req1.Header.Set("Cookie", "sid=secret")
	req1.Header.Set("Content-Type", "application/json")

	res1 := &promptcachesim.SimResult{
		Model: modelID,
		Intervals: []promptcachesim.IntervalRecord{
			{StartTokens: 0, EndTokens: 200, Bin: "write", PrimaryCause: promptcachesim.CauseCold},
		},
	}
	res2 := &promptcachesim.SimResult{
		Model: modelID,
		Intervals: []promptcachesim.IntervalRecord{
			{StartTokens: 0, EndTokens: 150, Bin: "read", PrimaryCause: promptcachesim.CauseCacheHit},
			{StartTokens: 150, EndTokens: 280, Bin: "write", PrimaryCause: promptcachesim.CauseCold},
		},
	}

	rec.Record(req1, body1, "boot1:call-1", modelcall.ProducerCoordinator, 1, routeID, "sess-1", "/v1/messages", http.StatusOK, res1)
	rec.Record(req1, body2, "boot1:call-2", modelcall.ProducerCoordinator, 2, routeID, "sess-1", "/v1/messages", http.StatusOK, res2)

	completion := PairedCompletionEvidence{
		FilesRead:            296,
		WriteVerified:        true,
		RecallStep1IndexOK:   true,
		RecallStep2RecordOK:  true,
		RecallSentinelOnWire: true,
		RecallSourceVerified: true,
	}
	inv := HostWorkloadCellInventory{
		CellID:            cellID,
		Workload:          "implementation_long",
		WindowMode:        winSpec.ID,
		Route:             "direct_claude",
		Outcome:           HostCellOutcomePassedPositive,
		ExplicitCapProven: true,
	}
	exportedPath := rec.Export(t, inv, completion)

	loaded, err := LoadPairedCaptureReceipt(exportedPath)
	testutil.FailErr(t, "LoadPairedCaptureReceipt round-trip", err)
	if loaded.Summary.CellID != cellID || loaded.Summary.DeciderMode != candidatePairedDeciderMode ||
		loaded.Summary.Outcome != "complete" || !loaded.Summary.ExplicitCapProven ||
		loaded.Summary.TotalExchanges != 2 || loaded.Summary.CoordinatorCalls != 2 ||
		loaded.Summary.Completion != completion {
		t.Fatalf("unexpected round-tripped summary: %+v", loaded.Summary)
	}
	if len(loaded.Exchanges) != 2 {
		t.Fatalf("expected 2 exchanges, got %d", len(loaded.Exchanges))
	}
	for i, ex := range loaded.Exchanges {
		if !ex.SourceProvenance || ex.PrimaryCause != string(promptcachesim.CauseCold) {
			t.Fatalf("exchange[%d] provenance/cause = (%v, %q), want (true, %q)",
				i, ex.SourceProvenance, ex.PrimaryCause, promptcachesim.CauseCold)
		}
		if ex.Method != http.MethodPost || ex.Path != "/v1/messages" || ex.Route != "POST /v1/messages" {
			t.Fatalf("exchange[%d] http envelope mismatch: %s %s (%s)", i, ex.Method, ex.Path, ex.Route)
		}
		if _, leaked := ex.Headers["Authorization"]; leaked {
			t.Fatalf("exchange[%d] leaked Authorization header", i)
		}
		if _, leaked := ex.Headers["X-Api-Key"]; leaked {
			t.Fatalf("exchange[%d] leaked X-Api-Key header", i)
		}
		if got := ex.Headers["Content-Type"]; len(got) != 1 || got[0] != "application/json" {
			t.Fatalf("exchange[%d] lost safe Content-Type header: %+v", i, ex.Headers)
		}
	}

	// Verify base vs candidate ComparePairedCaptures succeeds on the exported receipt.
	baseReceipt := loaded
	baseReceipt.Exchanges = append([]PairedCapturedExchange(nil), loaded.Exchanges...)
	baseReceipt.Exchanges[0].SourceProvenance = false
	baseReceipt.Exchanges[0].PrimaryCause = ""
	baseReceipt.Exchanges[0].RawBody = buildAnthropicWireJSONForModel(t, modelID, standing, []string{h1}, "tail1", true)
	baseReceipt.Exchanges[1].SourceProvenance = false
	baseReceipt.Exchanges[1].PrimaryCause = ""
	baseReceipt.Exchanges[1].RawBody = buildAnthropicWireJSONForModel(t, modelID, standing, []string{h1, h2}, "tail2", true)

	sched := mustSyntheticTariff(t)
	profile := resolvePairedReplayProfile("direct_claude", modelID, sched)
	counter := promptcachesim.NewFixtureCounter("pc11-roundtrip-word", func(s string) int {
		return len(strings.Fields(s))
	})
	rep, err := ComparePairedCaptures(baseReceipt, loaded, profile, counter)
	testutil.FailErr(t, "ComparePairedCaptures round-trip", err)
	if !rep.Comparable || !rep.EquivalentWork || len(rep.IncomparableReasons) != 0 {
		t.Fatalf("expected comparable round-trip, got comparable=%v equiv=%v reasons=%v",
			rep.Comparable, rep.EquivalentWork, rep.IncomparableReasons)
	}
	if rep.Base.VolatileTailViolations != 2 || rep.Candidate.VolatileTailViolations != 0 {
		t.Fatalf("volatile tail violations base=%d cand=%d want 2/0",
			rep.Base.VolatileTailViolations, rep.Candidate.VolatileTailViolations)
	}
}

func buildAnthropicWireJSONForModel(
	t *testing.T,
	model, standing string,
	history []string,
	tail string,
	markTail bool,
) json.RawMessage {
	t.Helper()
	raw := buildAnthropicWireJSON(t, standing, history, tail, markTail)
	var m map[string]any
	testutil.FailErr(t, "unmarshal anthropic wire fixture", json.Unmarshal(raw, &m))
	m["model"] = model
	out, err := json.Marshal(m)
	testutil.FailErr(t, "marshal anthropic wire fixture", err)
	return out
}
