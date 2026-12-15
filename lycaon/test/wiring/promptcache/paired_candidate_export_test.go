package promptcache

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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

const (
	candidatePairedDeciderMode = "decidetest_fake"
	replayEvidenceLabel        = "modeled_offline"
	replayTariffLabel          = "synthetic_tariff"
	replayCounterLabel         = "char4_fixture_counter"
)

// candidateLoopbackGuard enforces fail-closed loopback egress via an in-process
// sentinel proxy and a DialContext guard on http.DefaultTransport.
type candidateLoopbackGuard struct {
	proxySrv *httptest.Server
	mu       sync.Mutex
	blocked  []PairedBlockedEgress
}

func (g *candidateLoopbackGuard) record(layer, method, target string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.blocked = append(g.blocked, PairedBlockedEgress{Layer: layer, Method: method, Target: target})
}

func (g *candidateLoopbackGuard) Blocked() []PairedBlockedEgress {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]PairedBlockedEgress, len(g.blocked))
	copy(out, g.blocked)
	return out
}

func installCandidateLoopbackGuard(t *testing.T) *candidateLoopbackGuard {
	t.Helper()
	g := &candidateLoopbackGuard{}
	g.proxySrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.Host
		if target == "" && r.URL != nil {
			target = r.URL.Host
		}
		g.record("sentinel_proxy", r.Method, target)
		w.Header().Set("X-PW-FailClosed-Guard", "blocked-non-loopback")
		http.Error(w, fmt.Sprintf("fail-closed loopback guard blocked non-loopback target %q", target), http.StatusForbidden)
	}))
	t.Cleanup(g.proxySrv.Close)

	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		t.Setenv(key, g.proxySrv.URL)
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	origTransport := http.DefaultTransport
	base, ok := origTransport.(*http.Transport)
	if !ok {
		t.Fatalf("http.DefaultTransport is %T, want *http.Transport", origTransport)
	}
	guarded := base.Clone()
	baseDial := guarded.DialContext
	if baseDial == nil {
		baseDial = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	}
	guarded.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if !isCandidateLoopbackHostPort(addr) {
			g.record("default_transport_dial", network, addr)
			return nil, fmt.Errorf("fail-closed loopback guard rejected non-loopback dial to %q", addr)
		}
		return baseDial(ctx, network, addr)
	}
	http.DefaultTransport = guarded
	t.Cleanup(func() { http.DefaultTransport = origTransport })
	return g
}

func isCandidateLoopbackHostPort(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	host = strings.Trim(strings.TrimSuffix(strings.TrimSpace(host), "."), "[]")
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return strings.EqualFold(host, "localhost")
}

// candidateBootEgressWindow captures the [Start, End) slice indices into
// guard.Blocked() for one boot's post-registration dispatch interval.
type candidateBootEgressWindow struct {
	Start int
	End   int
	Used  bool
}

// evaluateCandidateBootEgress checks Boot 1 and Boot 2 dispatch intervals
// independently so a clean Boot 2 can never mask a blocked attempt during Boot 1.
func evaluateCandidateBootEgress(
	all []PairedBlockedEgress,
	boot1, boot2 candidateBootEgressWindow,
) (boot1Count, boot2Count int, err error) {
	var errs []string
	if boot1.Used {
		start := max(0, min(boot1.Start, len(all)))
		end := max(start, min(boot1.End, len(all)))
		if end > start {
			boot1Count = end - start
			errs = append(errs, fmt.Sprintf("boot1 dispatch blocked %d non-loopback egress attempt(s): %+v",
				boot1Count, all[start:end]))
		}
	}
	if boot2.Used {
		start := max(0, min(boot2.Start, len(all)))
		end := max(start, min(boot2.End, len(all)))
		if end > start {
			boot2Count = end - start
			errs = append(errs, fmt.Sprintf("boot2 dispatch blocked %d non-loopback egress attempt(s): %+v",
				boot2Count, all[start:end]))
		}
	}
	if len(errs) > 0 {
		return boot1Count, boot2Count, fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return 0, 0, nil
}

// candidatePairedRecorder captures sanitized wire exchanges and real per-boot
// egress guard windows during TestPC03Host48CellWorkloadMatrix, exporting
// PairedCaptureReceipt JSONL when PW_CANDIDATE_PAIRED_CAPTURE_DIR is set.
type candidatePairedRecorder struct {
	mu              sync.Mutex
	enabled         bool
	outDir          string
	guard           *candidateLoopbackGuard
	boot1Window     candidateBootEgressWindow
	boot2Window     candidateBootEgressWindow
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
	t *testing.T,
	cellID, workload string,
	winSpec host48WindowSpec,
	routeKind, routeID, modelID string,
) *candidatePairedRecorder {
	t.Helper()
	outDir := strings.TrimSpace(os.Getenv("PW_CANDIDATE_PAIRED_CAPTURE_DIR"))
	var guard *candidateLoopbackGuard
	if outDir != "" {
		guard = installCandidateLoopbackGuard(t)
	}
	return newCandidatePairedRecorderWithGuard(outDir, guard, cellID, workload, winSpec, routeKind, routeID, modelID)
}

func newCandidatePairedRecorderWithGuard(
	outDir string,
	guard *candidateLoopbackGuard,
	cellID, workload string,
	winSpec host48WindowSpec,
	routeKind, routeID, modelID string,
) *candidatePairedRecorder {
	return &candidatePairedRecorder{
		enabled:         strings.TrimSpace(outDir) != "",
		outDir:          strings.TrimSpace(outDir),
		guard:           guard,
		cellID:          cellID,
		workload:        workload,
		winSpec:         winSpec,
		routeKind:       routeKind,
		routeID:         routeID,
		modelID:         modelID,
		hasVolatileTail: routeKind == "direct_claude",
	}
}

func (rec *candidatePairedRecorder) BeginBoot1() {
	if rec == nil || !rec.enabled {
		return
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.boot1Window = candidateBootEgressWindow{Start: len(rec.guard.Blocked()), Used: true}
}

func (rec *candidatePairedRecorder) EndBoot1() {
	if rec == nil || !rec.enabled {
		return
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.boot1Window.Used {
		rec.boot1Window.End = len(rec.guard.Blocked())
	}
}

func (rec *candidatePairedRecorder) BeginBoot2() {
	if rec == nil || !rec.enabled {
		return
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.boot2Window = candidateBootEgressWindow{Start: len(rec.guard.Blocked()), Used: true}
}

func (rec *candidatePairedRecorder) EndBoot2() {
	if rec == nil || !rec.enabled {
		return
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.boot2Window.Used {
		rec.boot2Window.End = len(rec.guard.Blocked())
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
	// Loopback simulator intervals are simulated causes (Observed=false), never
	// impersonating observed host source provenance.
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
		HasVolatileTail:  rec.hasVolatileTail,
		SourceProvenance: false,
		WriteSpans:       buildCandidateWriteSpans(res),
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
	outPath, err := rec.ExportToFile(t, inv, completion)
	if err != nil {
		t.Fatalf("%s candidate paired export rejected: %v", rec.cellID, err)
	}
	return outPath
}

// ExportToFile persists the sanitized JSONL receipt (preserving contamination
// evidence before failing) and returns an error if post-boot egress was blocked
// or 1m_explicit cap evidence is missing.
func (rec *candidatePairedRecorder) ExportToFile(
	t *testing.T,
	inv HostWorkloadCellInventory,
	completion PairedCompletionEvidence,
) (string, error) {
	t.Helper()
	if rec == nil || !rec.enabled {
		return "", nil
	}
	rec.mu.Lock()
	exchanges := append([]PairedCapturedExchange(nil), rec.exchanges...)
	coordCalls := rec.coordCalls
	workerCalls := rec.workerCalls
	utilityCalls := rec.utilityCalls
	firstCoordTools := rec.firstCoordTools
	boot1Win := rec.boot1Window
	boot2Win := rec.boot2Window
	rec.mu.Unlock()

	allBlocked := rec.guard.Blocked()
	boot1Blocked, boot2Blocked, egressErr := evaluateCandidateBootEgress(allBlocked, boot1Win, boot2Win)
	postBootBlocked := boot1Blocked + boot2Blocked
	contaminated := egressErr != nil || boot1Blocked > 0 || boot2Blocked > 0 || postBootBlocked > 0 || len(allBlocked) > 0

	outcome := "complete"
	var reasons []string
	if inv.Outcome != HostCellOutcomePassedPositive {
		outcome = "incomparable"
		if inv.RefusalReason != "" {
			reasons = append(reasons, inv.RefusalReason)
		} else {
			reasons = append(reasons, string(inv.Outcome))
		}
	}
	if contaminated {
		outcome = "incomparable"
		if egressErr != nil {
			reasons = append(reasons, "blocked_egress:"+egressErr.Error())
		} else {
			reasons = append(reasons, fmt.Sprintf("blocked_egress:records=%d", len(allBlocked)))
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
			IncomparableReason:   strings.Join(reasons, "; "),
			TotalExchanges:       len(exchanges),
			CoordinatorCalls:     coordCalls,
			WorkerCalls:          workerCalls,
			UtilityCalls:         utilityCalls,
			FirstCoordTools:      firstCoordTools,
			Boot1PostBootBlocked: boot1Blocked,
			Boot2PostBootBlocked: boot2Blocked,
			PostBootBlocked:      postBootBlocked,
			BlockedEgress:        allBlocked,
			ExplicitCapProven:    inv.ExplicitCapProven,
			Completion:           completion,
		},
		Exchanges: exchanges,
	}

	fileName := pairedCaptureFileName(rec.workload, rec.winSpec.ID, rec.routeKind)
	outPath := filepath.Join(rec.outDir, fileName)
	writeCandidateCaptureJSONL(t, outPath, receipt)
	assertCandidateExportSanitized(t, outPath)

	if contaminated {
		if egressErr != nil {
			return outPath, fmt.Errorf("contaminated capture (boot1=%d boot2=%d total=%d): %w",
				boot1Blocked, boot2Blocked, len(allBlocked), egressErr)
		}
		return outPath, fmt.Errorf("contaminated capture (boot1=%d boot2=%d total=%d)",
			boot1Blocked, boot2Blocked, len(allBlocked))
	}
	if rec.workload == "implementation_long" && rec.winSpec.ID == "1m_explicit" && outcome == "complete" {
		if !receipt.Summary.ExplicitCapProven || len(receipt.Exchanges) == 0 {
			return outPath, fmt.Errorf("1m_explicit export missing explicit cap evidence (proven=%v exchanges=%d)",
				receipt.Summary.ExplicitCapProven, len(receipt.Exchanges))
		}
	}
	return outPath, nil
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

// buildCandidateWriteSpans extracts interval-level simulated write ownership
// from promptcachesim without collapsing mixed-cause requests into one cause.
func buildCandidateWriteSpans(res *promptcachesim.SimResult) []PairedWriteSpan {
	if res == nil {
		return nil
	}
	totalWrites := res.Bins.TotalWrites()
	if totalWrites <= 0 {
		return nil
	}
	var spans []PairedWriteSpan
	attributed := 0
	for _, iv := range res.Intervals {
		if iv.Bin != "write" {
			continue
		}
		tokens := iv.EndTokens - iv.StartTokens
		if tokens <= 0 {
			continue
		}
		cause := AttributionUnknown
		if iv.PrimaryCause != "" {
			cause = SimulatedCausePrefix + string(iv.PrimaryCause)
		}
		spans = append(spans, PairedWriteSpan{
			Cause:    cause,
			Tokens:   tokens,
			Observed: false,
		})
		attributed += tokens
	}
	if attributed < totalWrites {
		spans = append(spans, PairedWriteSpan{
			Cause:    AttributionUnknown,
			Tokens:   totalWrites - attributed,
			Observed: false,
		})
	}
	return spans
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

// PairedReplayRational preserves exact rational numerator/denominator alongside
// a human-readable decimal rendering.
type PairedReplayRational struct {
	Numerator   string `json:"numerator"`
	Denominator string `json:"denominator"`
	Rational    string `json:"rational"`
	Decimal     string `json:"decimal"`
}

// PairedReplayTokenBins archives raw per-tier token totals from promptcachesim.
type PairedReplayTokenBins struct {
	TotalInput int            `json:"total_input"`
	Read       int            `json:"read"`
	WriteTotal int            `json:"write_total"`
	WriteByTTL map[string]int `json:"write_by_ttl,omitempty"`
	Uncached   int            `json:"uncached"`
}

// PairedReplaySideReport archives complete offline accounting for one side.
type PairedReplaySideReport struct {
	Outcome                string                   `json:"outcome"`
	TotalExchanges         int                      `json:"total_exchanges"`
	ExchangesEvaluated     int                      `json:"exchanges_evaluated"`
	CoordinatorCalls       int                      `json:"coordinator_calls"`
	WorkerCalls            int                      `json:"worker_calls"`
	UtilityCalls           int                      `json:"utility_calls"`
	Bins                   PairedReplayTokenBins    `json:"bins"`
	ReadRatioNumerator     int                      `json:"read_ratio_numerator"`
	ReadRatioDenominator   int                      `json:"read_ratio_denominator"`
	ReadRatio              string                   `json:"read_ratio,omitempty"`
	WriteAmpNumerator      int                      `json:"write_amp_numerator"`
	WriteAmpDenominator    int                      `json:"write_amp_denominator"`
	WriteAmpRatio          string                   `json:"write_amp_ratio,omitempty"`
	ModeledCost            *PairedReplayRational    `json:"modeled_cost,omitempty"`
	CostUnpriced           bool                     `json:"cost_unpriced,omitempty"`
	ByCauseWrites          map[string]int           `json:"by_cause_writes,omitempty"`
	ByCauseCalls           map[string]int           `json:"by_cause_calls,omitempty"`
	VolatileTailViolations int                      `json:"volatile_tail_violations"`
	HasSourceProvenance    bool                     `json:"has_source_provenance"`
	Boot1PostBootBlocked   int                      `json:"boot1_post_boot_blocked"`
	Boot2PostBootBlocked   int                      `json:"boot2_post_boot_blocked"`
	PostBootBlocked        int                      `json:"post_boot_blocked"`
	SemanticCorrectnessOK  bool                     `json:"semantic_correctness_ok"`
	IntegrityReasons       []string                 `json:"integrity_reasons,omitempty"`
	Completion             PairedCompletionEvidence `json:"completion"`
}

// PairedReplayCellResult is one cell's structured outcome in the PC11
// env-driven 48-cell paired comparison report. ModeledCostDelta and SavingsPct
// are populated ONLY on comparable priced cells.
type PairedReplayCellResult struct {
	CellID                     string                  `json:"cell_id"`
	Workload                   string                  `json:"workload"`
	WindowMode                 string                  `json:"window_mode"`
	Route                      string                  `json:"route"`
	Model                      string                  `json:"model,omitempty"`
	Status                     string                  `json:"status"`
	Comparable                 bool                    `json:"comparable"`
	EquivalentWork             bool                    `json:"equivalent_work"`
	Contaminated               bool                    `json:"contaminated,omitempty"`
	UnexpectedFailure          bool                    `json:"unexpected_failure,omitempty"`
	ExplicitCapProven          bool                    `json:"explicit_cap_proven,omitempty"`
	Base                       *PairedReplaySideReport `json:"base,omitempty"`
	Candidate                  *PairedReplaySideReport `json:"candidate,omitempty"`
	ModeledCostDelta           *PairedReplayRational   `json:"modeled_cost_delta,omitempty"`
	SavingsPct                 *PairedReplayRational   `json:"savings_pct,omitempty"`
	ByCauseWriteDeltas         map[string]int          `json:"by_cause_write_deltas,omitempty"`
	IncomparableOrErrorReasons []string                `json:"incomparable_or_error_reasons,omitempty"`
	Unknowns                   []string                `json:"unknowns,omitempty"`
}

// PairedReplaySummaryReport separates comparable/priced cells from unpriced,
// incomparable, and failed/unmatched cells explicitly.
type PairedReplaySummaryReport struct {
	EvidenceLabel           string                   `json:"evidence_label"`
	TariffLabel             string                   `json:"tariff_label"`
	CounterLabel            string                   `json:"counter_label"`
	CounterIdentity         string                   `json:"counter_identity"`
	PriceScheduleName       string                   `json:"price_schedule_name"`
	AcceptanceMode          string                   `json:"acceptance_mode"`
	BaseDir                 string                   `json:"base_dir"`
	CandidateDir            string                   `json:"candidate_dir"`
	ExpectedCells           int                      `json:"expected_cells"`
	ComparablePricedCount   int                      `json:"comparable_priced_count"`
	ComparableUnpricedCount int                      `json:"comparable_unpriced_count"`
	IncomparableCount       int                      `json:"incomparable_count"`
	FailedOrUnmatchedCount  int                      `json:"failed_or_unmatched_count"`
	ContaminatedCount       int                      `json:"contaminated_count"`
	UnexpectedFailureCount  int                      `json:"unexpected_failure_count"`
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

func encodeReplayRational(r *big.Rat, decimals int) *PairedReplayRational {
	if r == nil {
		return nil
	}
	f, _ := r.Float64()
	return &PairedReplayRational{
		Numerator:   r.Num().String(),
		Denominator: r.Denom().String(),
		Rational:    r.RatString(),
		Decimal:     fmt.Sprintf("%.*f", decimals, f),
	}
}

func formatRatFloat(r *big.Rat) string {
	if r == nil {
		return ""
	}
	f, _ := r.Float64()
	return fmt.Sprintf("%.4f", f)
}

func isSummaryContaminated(s PairedCaptureSummary) bool {
	return s.Boot1PostBootBlocked > 0 ||
		s.Boot2PostBootBlocked > 0 ||
		s.PostBootBlocked > 0 ||
		len(s.BlockedEgress) > 0
}

func buildReplaySideReport(s PairedCaptureSummary, m PairedSideMetrics) *PairedReplaySideReport {
	writeByTTL := make(map[string]int, len(m.Bins.WriteByTTL))
	for ttl, n := range m.Bins.WriteByTTL {
		if n > 0 {
			writeByTTL[ttl.String()] = n
		}
	}
	var cost *PairedReplayRational
	if !m.Cost.Unpriced && m.Cost.BaseEquivalent != nil {
		cost = encodeReplayRational(m.Cost.BaseEquivalent, 4)
	}
	return &PairedReplaySideReport{
		Outcome:            s.Outcome,
		TotalExchanges:     s.TotalExchanges,
		ExchangesEvaluated: m.ExchangesEvaluated,
		CoordinatorCalls:   m.ActualCoordinatorCalls,
		WorkerCalls:        m.ActualWorkerCalls,
		UtilityCalls:       m.ActualUtilityCalls,
		Bins: PairedReplayTokenBins{
			TotalInput: m.Bins.TotalInput,
			Read:       m.Bins.Read,
			WriteTotal: m.Bins.TotalWrites(),
			WriteByTTL: writeByTTL,
			Uncached:   m.Bins.Uncached,
		},
		ReadRatioNumerator:     m.ReadNumerator,
		ReadRatioDenominator:   m.ReadDenominator,
		ReadRatio:              formatRatFloat(m.ReadRatio),
		WriteAmpNumerator:      m.WriteAmpNumerator,
		WriteAmpDenominator:    m.WriteAmpDenominator,
		WriteAmpRatio:          formatRatFloat(m.WriteAmpRatio),
		ModeledCost:            cost,
		CostUnpriced:           m.Cost.Unpriced,
		ByCauseWrites:          m.ByCauseWrites,
		ByCauseCalls:           m.ByCauseCalls,
		VolatileTailViolations: m.VolatileTailViolations,
		HasSourceProvenance:    m.HasSourceProvenance,
		Boot1PostBootBlocked:   s.Boot1PostBootBlocked,
		Boot2PostBootBlocked:   s.Boot2PostBootBlocked,
		PostBootBlocked:        s.PostBootBlocked,
		SemanticCorrectnessOK:  m.SemanticCorrectnessOK,
		IntegrityReasons:       m.IntegrityReasons,
		Completion:             m.CompletedWork,
	}
}

type independentWorkloadSpec struct {
	coordCalls          int
	workerCalls         int
	minUtilityCalls     int
	filesRead           int
	requireWrite        bool
	workerJobsCompleted int
	minWorkerOverlap    int
	requireWorkerCheck  bool
	restartBoots        int
	requireRecall       bool
}

func independentReplayWorkloadSpec(workload string) (independentWorkloadSpec, bool) {
	switch workload {
	case "review_short":
		return independentWorkloadSpec{
			coordCalls:      40,
			minUtilityCalls: 1,
			filesRead:       37,
			requireRecall:   true,
		}, true
	case "implementation_long":
		return independentWorkloadSpec{
			coordCalls:      300,
			minUtilityCalls: 1,
			filesRead:       296,
			requireWrite:    true,
			requireRecall:   true,
		}, true
	case "restart_mid_session":
		return independentWorkloadSpec{
			coordCalls:      300,
			minUtilityCalls: 1,
			filesRead:       296,
			restartBoots:    2,
			requireRecall:   true,
		}, true
	case "worker_fanout":
		return independentWorkloadSpec{
			coordCalls:          5,
			workerCalls:         6,
			minUtilityCalls:     1,
			filesRead:           3,
			workerJobsCompleted: 3,
			minWorkerOverlap:    2,
			requireWorkerCheck:  true,
		}, true
	default:
		return independentWorkloadSpec{}, false
	}
}

// validateReplayIndependentWorkloadCounts cross-checks actual captured
// exchanges and completion counts against independent PC03 workload script
// expectations so truncated self-consistent "complete" receipts cannot pass.
func validateReplayIndependentWorkloadCounts(
	side, workload string,
	receipt PairedCaptureReceipt,
) []string {
	spec, ok := independentReplayWorkloadSpec(workload)
	if !ok {
		return []string{fmt.Sprintf("%s:independent_counts:unknown_workload(%q)", side, workload)}
	}
	var actualCoord, actualWorker, actualUtility int
	for _, ex := range receipt.Exchanges {
		switch ex.Producer {
		case string(modelcall.ProducerCoordinator):
			actualCoord++
		case string(modelcall.ProducerWorker):
			actualWorker++
		default:
			actualUtility++
		}
	}

	var reasons []string
	minTotal := spec.coordCalls + spec.workerCalls + spec.minUtilityCalls
	if len(receipt.Exchanges) < minTotal {
		reasons = append(reasons, fmt.Sprintf("%s:independent_counts:exchanges(got=%d,want>=%d)",
			side, len(receipt.Exchanges), minTotal))
	}
	if receipt.Summary.TotalExchanges != len(receipt.Exchanges) {
		reasons = append(reasons, fmt.Sprintf("%s:independent_counts:summary_total_exchanges(got=%d,actual=%d)",
			side, receipt.Summary.TotalExchanges, len(receipt.Exchanges)))
	}
	if actualCoord != spec.coordCalls || receipt.Summary.CoordinatorCalls != spec.coordCalls {
		reasons = append(reasons, fmt.Sprintf("%s:independent_counts:coordinator_calls(actual=%d,summary=%d,want=%d)",
			side, actualCoord, receipt.Summary.CoordinatorCalls, spec.coordCalls))
	}
	if actualWorker != spec.workerCalls || receipt.Summary.WorkerCalls != spec.workerCalls {
		reasons = append(reasons, fmt.Sprintf("%s:independent_counts:worker_calls(actual=%d,summary=%d,want=%d)",
			side, actualWorker, receipt.Summary.WorkerCalls, spec.workerCalls))
	}
	if actualUtility < spec.minUtilityCalls || receipt.Summary.UtilityCalls < spec.minUtilityCalls {
		reasons = append(reasons, fmt.Sprintf("%s:independent_counts:utility_calls(actual=%d,summary=%d,want>=%d)",
			side, actualUtility, receipt.Summary.UtilityCalls, spec.minUtilityCalls))
	}

	c := receipt.Summary.Completion
	if c.FilesRead != spec.filesRead {
		reasons = append(reasons, fmt.Sprintf("%s:independent_counts:files_read(got=%d,want=%d)",
			side, c.FilesRead, spec.filesRead))
	}
	if spec.requireWrite && !c.WriteVerified {
		reasons = append(reasons, fmt.Sprintf("%s:independent_counts:missing_write_verified", side))
	}
	if c.WorkerJobsCompleted != spec.workerJobsCompleted {
		reasons = append(reasons, fmt.Sprintf("%s:independent_counts:worker_jobs_completed(got=%d,want=%d)",
			side, c.WorkerJobsCompleted, spec.workerJobsCompleted))
	}
	if spec.minWorkerOverlap > 0 && c.PeakWorkerOverlap < spec.minWorkerOverlap {
		reasons = append(reasons, fmt.Sprintf("%s:independent_counts:peak_worker_overlap(got=%d,want>=%d)",
			side, c.PeakWorkerOverlap, spec.minWorkerOverlap))
	}
	if spec.requireWorkerCheck && !c.WorkerPayloadsVerified {
		reasons = append(reasons, fmt.Sprintf("%s:independent_counts:missing_worker_payloads_verified", side))
	}
	if spec.restartBoots > 0 && c.RestartBootsCompleted != spec.restartBoots {
		reasons = append(reasons, fmt.Sprintf("%s:independent_counts:restart_boots_completed(got=%d,want=%d)",
			side, c.RestartBootsCompleted, spec.restartBoots))
	}
	if spec.requireRecall && !(c.RecallStep1IndexOK && c.RecallStep2RecordOK && c.RecallSentinelOnWire && c.RecallSourceVerified) {
		reasons = append(reasons, fmt.Sprintf("%s:independent_counts:incomplete_recall_evidence", side))
	}
	return reasons
}

func validateReplaySummaryAgainstExpectedCell(
	side string,
	s PairedCaptureSummary,
	expectedCellID, workload string,
	winSpec host48WindowSpec,
	routeKind string,
	requireExplicitCap bool,
) []string {
	var reasons []string
	checkStr := func(field, got, want string) {
		if got != want {
			reasons = append(reasons, fmt.Sprintf("%s:cell_mismatch:%s(got=%q,want=%q)", side, field, got, want))
		}
	}
	checkStr("cell_id", s.CellID, expectedCellID)
	checkStr("workload", s.Workload, workload)
	checkStr("window_mode", s.WindowMode, winSpec.ID)
	if s.WindowTokens != winSpec.WindowTokens {
		reasons = append(reasons, fmt.Sprintf("%s:cell_mismatch:window_tokens(got=%d,want=%d)",
			side, s.WindowTokens, winSpec.WindowTokens))
	}
	checkStr("window_source", s.WindowSource, winSpec.WindowSource)
	checkStr("route", s.Route, routeKind)
	checkStr("decider_mode", s.DeciderMode, candidatePairedDeciderMode)
	if requireExplicitCap && !s.ExplicitCapProven {
		reasons = append(reasons, fmt.Sprintf("%s:missing_1m_explicit_cap_proven", side))
	}
	return reasons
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

	requireExplicitCap := workload == "implementation_long" && winSpec.ID == "1m_explicit"
	cellMismatchReasons := validateReplaySummaryAgainstExpectedCell(
		"base", baseReceipt.Summary, cellID, workload, winSpec, routeKind, false,
	)
	cellMismatchReasons = append(cellMismatchReasons, validateReplaySummaryAgainstExpectedCell(
		"candidate", candReceipt.Summary, cellID, workload, winSpec, routeKind, requireExplicitCap,
	)...)
	if baseReceipt.Summary.Outcome == "complete" {
		cellMismatchReasons = append(cellMismatchReasons,
			validateReplayIndependentWorkloadCounts("base", workload, baseReceipt)...)
	}
	cellMismatchReasons = append(cellMismatchReasons,
		validateReplayIndependentWorkloadCounts("candidate", workload, candReceipt)...)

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
			UnexpectedFailure:          true,
			IncomparableOrErrorReasons: append(cellMismatchReasons, "compare_error:"+err.Error()),
		}
	}

	contaminated := isSummaryContaminated(baseReceipt.Summary) || isSummaryContaminated(candReceipt.Summary)
	candSemFail := !rep.Candidate.SemanticCorrectnessOK
	baseClaimedCompleteButSemFail := baseReceipt.Summary.Outcome == "complete" && !rep.Base.SemanticCorrectnessOK
	unexpectedFail := len(cellMismatchReasons) > 0 ||
		candReceipt.Summary.Outcome != "complete" ||
		candSemFail ||
		baseClaimedCompleteButSemFail ||
		len(rep.Base.IntegrityReasons) > 0 ||
		len(rep.Candidate.IntegrityReasons) > 0
	cell := PairedReplayCellResult{
		CellID:            cellID,
		Workload:          workload,
		WindowMode:        winSpec.ID,
		Route:             routeKind,
		Model:             modelID,
		Comparable:        rep.Comparable && !contaminated && len(cellMismatchReasons) == 0,
		EquivalentWork:    rep.EquivalentWork,
		Contaminated:      contaminated,
		UnexpectedFailure: unexpectedFail,
		ExplicitCapProven: candReceipt.Summary.ExplicitCapProven,
		Base:              buildReplaySideReport(baseReceipt.Summary, rep.Base),
		Candidate:         buildReplaySideReport(candReceipt.Summary, rep.Candidate),
		Unknowns:          rep.Unknowns,
	}
	switch {
	case len(cellMismatchReasons) > 0:
		cell.Status = "failed_or_unmatched"
		combined := make([]string, 0, len(cellMismatchReasons)+len(rep.IncomparableReasons))
		combined = append(combined, cellMismatchReasons...)
		combined = append(combined, rep.IncomparableReasons...)
		cell.IncomparableOrErrorReasons = combined
	case cell.Comparable && rep.ModeledCostDelta != nil:
		cell.Status = "comparable_priced"
		cell.ModeledCostDelta = encodeReplayRational(rep.ModeledCostDelta, 4)
		cell.SavingsPct = encodeReplayRational(rep.SavingsPct, 2)
		cell.ByCauseWriteDeltas = rep.ByCauseWriteDeltas
	case cell.Comparable:
		cell.Status = "comparable_unpriced"
		cell.ByCauseWriteDeltas = rep.ByCauseWriteDeltas
	default:
		cell.Status = "incomparable"
		cell.IncomparableOrErrorReasons = rep.IncomparableReasons
	}
	return cell
}

func runPairedReplayFromDirs(
	t *testing.T,
	baseDir, candDir string,
	allowPartial bool,
) (PairedReplaySummaryReport, string) {
	t.Helper()
	sched := mustSyntheticTariff(t)
	counter := promptcachesim.NewFixtureCounter("pc11-paired-replay-char4", func(s string) int {
		return max(1, len(s)/4)
	})
	mode := "strict_full_acceptance"
	if allowPartial {
		mode = "partial_diagnostic"
	}
	summary := PairedReplaySummaryReport{
		EvidenceLabel:           replayEvidenceLabel,
		TariffLabel:             replayTariffLabel,
		CounterLabel:            replayCounterLabel,
		CounterIdentity:         counter.Identity,
		PriceScheduleName:       sched.Name,
		AcceptanceMode:          mode,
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
				if cell.Contaminated {
					summary.ContaminatedCount++
				}
				if cell.UnexpectedFailure {
					summary.UnexpectedFailureCount++
				}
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
				appendReplayTableRow(&table, cell)
			}
		}
	}
	summary.ComparablePricedCount = len(summary.ComparablePricedCells)
	summary.ComparableUnpricedCount = len(summary.ComparableUnpricedCells)
	summary.IncomparableCount = len(summary.IncomparableCells)
	summary.FailedOrUnmatchedCount = len(summary.FailedOrUnmatchedCells)
	return summary, table.String()
}

func appendReplayTableRow(table *strings.Builder, cell PairedReplayCellResult) {
	savings := "WITHHELD"
	if cell.SavingsPct != nil {
		savings = cell.SavingsPct.Decimal + "%"
	}
	var bRd, bWr, cRd, cWr, bVol, cVol int
	if cell.Base != nil {
		bRd, bWr, bVol = cell.Base.Bins.Read, cell.Base.Bins.WriteTotal, cell.Base.VolatileTailViolations
	}
	if cell.Candidate != nil {
		cRd, cWr, cVol = cell.Candidate.Bins.Read, cell.Candidate.Bins.WriteTotal, cell.Candidate.VolatileTailViolations
	}
	fmt.Fprintf(table, "%s | %s | %d/%d | %d/%d | %d/%d | %s | %s\n",
		cell.CellID, cell.Status, bRd, bWr, cRd, cWr, bVol, cVol,
		savings, strings.Join(cell.IncomparableOrErrorReasons, "; "))
}

// TestPC11ReplayPairedCapturesFromEnv replays matching 48-cell baseline and
// candidate JSONL wire captures when PW_PAIRED_BASE_DIR and
// PW_PAIRED_CANDIDATE_DIR are set. When unset, it returns cleanly with 0 skips.
// Default mode enforces strict full acceptance; set PW_PAIRED_ALLOW_PARTIAL=1
// for partial diagnostic runs.
func TestPC11ReplayPairedCapturesFromEnv(t *testing.T) {
	baseDir := strings.TrimSpace(os.Getenv("PW_PAIRED_BASE_DIR"))
	candDir := strings.TrimSpace(os.Getenv("PW_PAIRED_CANDIDATE_DIR"))
	if baseDir == "" || candDir == "" {
		return
	}
	allowPartial := strings.TrimSpace(os.Getenv("PW_PAIRED_ALLOW_PARTIAL")) == "1"
	summary, table := runPairedReplayFromDirs(t, baseDir, candDir, allowPartial)

	t.Logf("PC11 Paired Replay [%s] (priced=%d unpriced=%d incomparable=%d failed_or_unmatched=%d contaminated=%d unexpected_fail=%d):\n%s",
		summary.AcceptanceMode, summary.ComparablePricedCount, summary.ComparableUnpricedCount,
		summary.IncomparableCount, summary.FailedOrUnmatchedCount,
		summary.ContaminatedCount, summary.UnexpectedFailureCount, table)

	if outPath := strings.TrimSpace(os.Getenv("PW_PAIRED_REPORT_OUT")); outPath != "" {
		testutil.FailErr(t, "mkdir PW_PAIRED_REPORT_OUT", os.MkdirAll(filepath.Dir(outPath), 0o755))
		raw, err := json.MarshalIndent(summary, "", "  ")
		testutil.FailErr(t, "marshal paired replay report", err)
		testutil.FailErr(t, "write PW_PAIRED_REPORT_OUT", os.WriteFile(outPath, append(raw, '\n'), 0o600))
	}

	if !allowPartial {
		if summary.FailedOrUnmatchedCount > 0 || summary.ContaminatedCount > 0 || summary.UnexpectedFailureCount > 0 {
			t.Fatalf("strict paired acceptance failed: failed_or_unmatched=%d contaminated=%d unexpected_failures=%d "+
				"(set PW_PAIRED_ALLOW_PARTIAL=1 for partial diagnostic mode)",
				summary.FailedOrUnmatchedCount, summary.ContaminatedCount, summary.UnexpectedFailureCount)
		}
	}
}

// TestPC11PairedCandidateExportRoundTrip verifies candidate JSONL export,
// header/secret sanitization, 1m_explicit cap preservation, honest simulated
// write-span attribution, and LoadPairedCaptureReceipt + ComparePairedCaptures
// round-trip in <1s.
func TestPC11PairedCandidateExportRoundTrip(t *testing.T) {
	outDir := t.TempDir()
	winSpec := host48WindowSpec{ID: "1m_explicit", WindowTokens: 1048576, WindowSource: compaction.WindowSourceExplicit}
	cellID := "implementation_long/1m_explicit/direct_claude"
	routeID := "pc03-h48-implementation_long-1m_explicit-direct_claude"
	modelID := "claude-sonnet-4-6"

	guard := installCandidateLoopbackGuard(t)
	rec := newCandidatePairedRecorderWithGuard(outDir, guard, cellID, "implementation_long", winSpec, "direct_claude", routeID, modelID)
	rec.BeginBoot1()

	standing := strings.Repeat("standing ", 2200)
	h1 := strings.Repeat("turn1 ", 120)
	h2 := strings.Repeat("turn2 ", 120)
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
		Bins:  promptcachesim.BillingBins{TotalInput: 200, WriteByTTL: map[time.Duration]int{time.Hour: 200}},
		Intervals: []promptcachesim.IntervalRecord{
			{StartTokens: 0, EndTokens: 200, Bin: "write", PrimaryCause: promptcachesim.CauseCold},
		},
	}
	res2 := &promptcachesim.SimResult{
		Model: modelID,
		Bins:  promptcachesim.BillingBins{TotalInput: 280, Read: 150, WriteByTTL: map[time.Duration]int{5 * time.Minute: 130}},
		Intervals: []promptcachesim.IntervalRecord{
			{StartTokens: 0, EndTokens: 150, Bin: "read", PrimaryCause: promptcachesim.CauseCacheHit},
			{StartTokens: 150, EndTokens: 280, Bin: "write", PrimaryCause: promptcachesim.CauseCold},
		},
	}

	rec.Record(req1, body1, "boot1:call-1", modelcall.ProducerCoordinator, 1, routeID, "sess-1", "/v1/messages", http.StatusOK, res1)
	rec.Record(req1, body2, "boot1:call-2", modelcall.ProducerCoordinator, 2, routeID, "sess-1", "/v1/messages", http.StatusOK, res2)
	rec.EndBoot1()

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
	for i, ex := range loaded.Exchanges {
		if ex.SourceProvenance {
			t.Fatalf("exchange[%d] must not claim SourceProvenance=true from simulated intervals", i)
		}
		if len(ex.WriteSpans) == 0 || ex.WriteSpans[0].Cause != SimulatedCausePrefix+string(promptcachesim.CauseCold) || ex.WriteSpans[0].Observed {
			t.Fatalf("exchange[%d] unexpected WriteSpans: %+v", i, ex.WriteSpans)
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

	baseReceipt := loaded
	baseReceipt.Exchanges = append([]PairedCapturedExchange(nil), loaded.Exchanges...)
	baseReceipt.Exchanges[0].WriteSpans = nil
	baseReceipt.Exchanges[0].RawBody = buildAnthropicWireJSONForModel(t, modelID, standing, []string{h1}, "tail1", true)
	baseReceipt.Exchanges[1].WriteSpans = nil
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
	if rep.Candidate.HasSourceProvenance {
		t.Fatal("candidate with simulated write spans must not report HasSourceProvenance=true")
	}
}

// TestPC11CandidateBoot1BlockedEgressRejected verifies that a blocked
// non-loopback egress attempt during Boot 1 is measured, persisted, and
// rejected in both ExportToFile and ComparePairedCaptures even when Boot 2 is clean.
func TestPC11CandidateBoot1BlockedEgressRejected(t *testing.T) {
	guard := installCandidateLoopbackGuard(t)
	outDir := t.TempDir()
	winSpec := host48WindowSpec{ID: "131k_auto", WindowTokens: 131072, WindowSource: compaction.WindowSourceAuto}
	cellID := "restart_mid_session/131k_auto/direct_claude"
	routeID := "pc03-h48-restart_mid_session-131k_auto-direct_claude"
	modelID := "claude-sonnet-4-6"

	rec := newCandidatePairedRecorderWithGuard(outDir, guard, cellID, "restart_mid_session", winSpec, "direct_claude", routeID, modelID)

	// Boot 1: real blocked non-loopback HTTP request through sentinel proxy.
	rec.BeginBoot1()
	client := &http.Client{Transport: http.DefaultTransport}
	resp, reqErr := client.Get("http://api.example.invalid/v1/messages")
	if resp != nil {
		_ = resp.Body.Close()
	}
	if reqErr == nil && (resp == nil || resp.StatusCode != http.StatusForbidden) {
		t.Fatalf("expected loopback guard to block non-loopback request, got resp=%v err=%v", resp, reqErr)
	}
	standing := strings.Repeat("standing ", 120)
	body := buildAnthropicWireJSONForModel(t, modelID, standing, []string{strings.Repeat("turn1 ", 80)}, "tail1", false)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9999/v1/messages", nil)
	rec.Record(req, body, "boot1:call-1", modelcall.ProducerCoordinator, 1, routeID, "sess-1", "/v1/messages", http.StatusOK, nil)
	rec.EndBoot1()

	// Boot 2: completely clean restart interval.
	rec.BeginBoot2()
	rec.EndBoot2()

	completion := PairedCompletionEvidence{
		FilesRead:             296,
		RestartBootsCompleted: 2,
		RecallStep1IndexOK:    true,
		RecallStep2RecordOK:   true,
		RecallSentinelOnWire:  true,
		RecallSourceVerified:  true,
	}
	inv := HostWorkloadCellInventory{
		CellID:     cellID,
		Workload:   "restart_mid_session",
		WindowMode: winSpec.ID,
		Route:      "direct_claude",
		Outcome:    HostCellOutcomePassedPositive,
	}
	exportedPath, exportErr := rec.ExportToFile(t, inv, completion)
	if exportErr == nil || !strings.Contains(exportErr.Error(), "boot1") {
		t.Fatalf("expected ExportToFile to reject boot1 contamination, got err=%v", exportErr)
	}

	contaminated, err := LoadPairedCaptureReceipt(exportedPath)
	testutil.FailErr(t, "load contaminated candidate receipt", err)
	if contaminated.Summary.Boot1PostBootBlocked < 1 || contaminated.Summary.Boot2PostBootBlocked != 0 ||
		contaminated.Summary.PostBootBlocked < 1 || contaminated.Summary.Outcome != "incomparable" {
		t.Fatalf("unexpected contaminated summary: %+v", contaminated.Summary)
	}

	cleanBase := contaminated
	cleanBase.Summary.Outcome = "complete"
	cleanBase.Summary.IncomparableReason = ""
	cleanBase.Summary.Boot1PostBootBlocked = 0
	cleanBase.Summary.Boot2PostBootBlocked = 0
	cleanBase.Summary.PostBootBlocked = 0
	cleanBase.Summary.BlockedEgress = nil

	sched := mustSyntheticTariff(t)
	profile := resolvePairedReplayProfile("direct_claude", modelID, sched)
	counter := promptcachesim.NewFixtureCounter("pc11-egress-word", func(s string) int {
		return len(strings.Fields(s))
	})
	rep, err := ComparePairedCaptures(cleanBase, contaminated, profile, counter)
	testutil.FailErr(t, "ComparePairedCaptures contaminated", err)
	if rep.Comparable || rep.ModeledCostDelta != nil || rep.SavingsPct != nil {
		t.Fatalf("contaminated capture must not be comparable or carry cost deltas: comparable=%v delta=%v savings=%v",
			rep.Comparable, rep.ModeledCostDelta, rep.SavingsPct)
	}
	hasBlockedReason := slices.ContainsFunc(rep.IncomparableReasons, func(r string) bool {
		return strings.Contains(r, "blocked_egress")
	})
	if !hasBlockedReason {
		t.Fatalf("expected blocked_egress in IncomparableReasons, got %v", rep.IncomparableReasons)
	}
}

// TestPC11MixedCauseWriteSpansConserveTotalWrites verifies that interval-level
// write spans charge each individual cause its exact span tokens, route any
// unclassified remainder to AttributionUnknown, and conserve total writes.
func TestPC11MixedCauseWriteSpansConserveTotalWrites(t *testing.T) {
	sched := mustSyntheticTariff(t)
	modelID := "claude-sonnet-4-6"
	profile := resolvePairedReplayProfile("direct_claude", modelID, sched)
	counter := promptcachesim.NewFixtureCounter("pc11-mixed-spans-word", func(s string) int {
		return len(strings.Fields(s))
	})

	standing := strings.Repeat("standing ", 2200)
	h1 := strings.Repeat("turn1 ", 120)
	body := buildAnthropicWireJSONForModel(t, modelID, standing, []string{h1}, "tail1", false)

	summary := PairedCaptureSummary{
		CellID:           "review_short/131k_auto/direct_claude",
		Workload:         "review_short",
		WindowMode:       "131k_auto",
		WindowTokens:     131072,
		WindowSource:     compaction.WindowSourceAuto,
		Route:            "direct_claude",
		RouteID:          "pc03-h48-review_short-131k_auto-direct_claude",
		Model:            modelID,
		DeciderMode:      candidatePairedDeciderMode,
		Outcome:          "complete",
		TotalExchanges:   1,
		CoordinatorCalls: 1,
		Completion: PairedCompletionEvidence{
			FilesRead:            37,
			RecallStep1IndexOK:   true,
			RecallStep2RecordOK:  true,
			RecallSentinelOnWire: true,
			RecallSourceVerified: true,
		},
	}

	base := PairedCaptureReceipt{
		Summary: summary,
		Exchanges: []PairedCapturedExchange{{
			Sequence: 1, Timestamp: "2026-12-13T12:00:00Z", Method: http.MethodPost, Path: "/v1/messages",
			Route: "POST /v1/messages", RouteID: summary.RouteID, Model: modelID, Producer: "coordinator",
			Host: "127.0.0.1:1", StatusCode: 200, HasVolatileTail: true, RawBody: body,
		}},
	}
	cand := PairedCaptureReceipt{
		Summary: summary,
		Exchanges: []PairedCapturedExchange{{
			Sequence: 1, Timestamp: "2026-12-13T12:00:00Z", Method: http.MethodPost, Path: "/v1/messages",
			Route: "POST /v1/messages", RouteID: summary.RouteID, Model: modelID, Producer: "coordinator",
			Host: "127.0.0.1:1", StatusCode: 200, HasVolatileTail: true, SourceProvenance: false,
			WriteSpans: []PairedWriteSpan{
				{Cause: "cold", Tokens: 100, Observed: false},
				{Cause: "prefix_changed", Tokens: 60, Observed: false},
			},
			RawBody: body,
		}},
	}

	rep, err := ComparePairedCaptures(base, cand, profile, counter)
	testutil.FailErr(t, "ComparePairedCaptures mixed write spans", err)
	totalWrites := rep.Candidate.Bins.TotalWrites()
	if totalWrites <= 160 {
		t.Fatalf("expected totalWrites > 160 so remainder is charged to unknown, got %d", totalWrites)
	}
	if rep.Candidate.ByCauseWrites[SimulatedCausePrefix+"cold"] != 100 {
		t.Fatalf("sim:cold writes = %d, want 100", rep.Candidate.ByCauseWrites[SimulatedCausePrefix+"cold"])
	}
	if rep.Candidate.ByCauseWrites[SimulatedCausePrefix+"prefix_changed"] != 60 {
		t.Fatalf("sim:prefix_changed writes = %d, want 60", rep.Candidate.ByCauseWrites[SimulatedCausePrefix+"prefix_changed"])
	}
	wantRemainder := totalWrites - 160
	if rep.Candidate.ByCauseWrites[AttributionUnknown] != wantRemainder {
		t.Fatalf("unknown remainder writes = %d, want %d (map=%+v)",
			rep.Candidate.ByCauseWrites[AttributionUnknown], wantRemainder, rep.Candidate.ByCauseWrites)
	}
	sumAttributed := 0
	for _, n := range rep.Candidate.ByCauseWrites {
		sumAttributed += n
	}
	if sumAttributed != totalWrites {
		t.Fatalf("sum(ByCauseWrites) = %d != TotalWrites %d", sumAttributed, totalWrites)
	}
	if rep.Candidate.HasSourceProvenance {
		t.Fatal("expected HasSourceProvenance=false when all write spans have Observed=false")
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

func makeValidReplayReceiptPair(
	t *testing.T,
	workload string,
	winSpec host48WindowSpec,
	routeKind string,
) (PairedCaptureReceipt, PairedCaptureReceipt) {
	t.Helper()
	spec, ok := independentReplayWorkloadSpec(workload)
	if !ok {
		t.Fatalf("unsupported workload %q", workload)
	}
	cellID := fmt.Sprintf("%s/%s/%s", workload, winSpec.ID, routeKind)
	routeID := fmt.Sprintf("pc03-h48-%s-%s-%s", workload, winSpec.ID, routeKind)
	modelID := "claude-sonnet-4-6"
	standing := strings.Repeat("standing ", 2200)
	h1 := strings.Repeat("turn1 ", 120)
	baseBody := buildAnthropicWireJSONForModel(t, modelID, standing, []string{h1}, "tail1", true)
	candBody := buildAnthropicWireJSONForModel(t, modelID, standing, []string{h1}, "tail1", false)

	comp := PairedCompletionEvidence{
		FilesRead:              spec.filesRead,
		WriteVerified:          spec.requireWrite,
		WorkerJobsCompleted:    spec.workerJobsCompleted,
		PeakWorkerOverlap:      spec.minWorkerOverlap,
		WorkerPayloadsVerified: spec.requireWorkerCheck,
		RestartBootsCompleted:  spec.restartBoots,
		RecallStep1IndexOK:     spec.requireRecall,
		RecallStep2RecordOK:    spec.requireRecall,
		RecallSentinelOnWire:   spec.requireRecall,
		RecallSourceVerified:   spec.requireRecall,
	}
	totalExchanges := spec.coordCalls + spec.workerCalls + spec.minUtilityCalls
	baseSummary := PairedCaptureSummary{
		CellID:           cellID,
		Workload:         workload,
		WindowMode:       winSpec.ID,
		WindowTokens:     winSpec.WindowTokens,
		WindowSource:     winSpec.WindowSource,
		Route:            routeKind,
		RouteID:          routeID,
		Model:            modelID,
		DeciderMode:      candidatePairedDeciderMode,
		Outcome:          "complete",
		TotalExchanges:   totalExchanges,
		CoordinatorCalls: spec.coordCalls,
		WorkerCalls:      spec.workerCalls,
		UtilityCalls:     spec.minUtilityCalls,
		Completion:       comp,
	}
	candSummary := baseSummary
	if workload == "implementation_long" && winSpec.ID == "1m_explicit" {
		candSummary.ExplicitCapProven = true
	}

	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	baseEx := make([]PairedCapturedExchange, 0, totalExchanges)
	candEx := make([]PairedCapturedExchange, 0, totalExchanges)
	appendRole := func(producer string, count int) {
		for i := 0; i < count; i++ {
			seq := len(baseEx) + 1
			ts := t0.Add(time.Duration(seq) * time.Second).Format(time.RFC3339Nano)
			common := PairedCapturedExchange{
				Sequence: seq, Timestamp: ts, Method: http.MethodPost, Path: "/v1/messages",
				Route: "POST /v1/messages", RouteID: routeID, Model: modelID, Producer: producer,
				Host: "127.0.0.1:1", StatusCode: 200, HasVolatileTail: true,
			}
			b, c := common, common
			b.RawBody = baseBody
			c.RawBody = candBody
			baseEx = append(baseEx, b)
			candEx = append(candEx, c)
		}
	}
	appendRole(string(modelcall.ProducerCoordinator), spec.coordCalls)
	appendRole(string(modelcall.ProducerWorker), spec.workerCalls)
	appendRole(string(modelcall.ProducerSessionTitle), spec.minUtilityCalls)

	return PairedCaptureReceipt{Summary: baseSummary, Exchanges: baseEx},
		PairedCaptureReceipt{Summary: candSummary, Exchanges: candEx}
}

// TestPC11ReplayRejectsRenamedPairAndMissingEvidence verifies strict replay
// rejects renamed cell captures, missing 1m_explicit cap evidence, and
// semantically broken "complete" captures while preserving documented
// baseline incomparable outcomes without savings claims.
func TestPC11ReplayRejectsRenamedPairAndMissingEvidence(t *testing.T) {
	sched := mustSyntheticTariff(t)
	counter := promptcachesim.NewFixtureCounter("pc11-replay-val-word", func(s string) int {
		return len(strings.Fields(s))
	})
	win32k := host48WindowSpec{ID: "32k_auto", WindowTokens: 32768, WindowSource: compaction.WindowSourceAuto}
	win131k := host48WindowSpec{ID: "131k_auto", WindowTokens: 131072, WindowSource: compaction.WindowSourceAuto}
	win1m := host48WindowSpec{ID: "1m_explicit", WindowTokens: 1048576, WindowSource: compaction.WindowSourceExplicit}

	t.Run("RenamedPairFailsStrictReplay", func(t *testing.T) {
		baseDir, candDir := t.TempDir(), t.TempDir()
		base32, cand32 := makeValidReplayReceiptPair(t, "review_short", win32k, "direct_claude")
		renamed := pairedCaptureFileName("review_short", win131k.ID, "direct_claude")
		writeCandidateCaptureJSONL(t, filepath.Join(baseDir, renamed), base32)
		writeCandidateCaptureJSONL(t, filepath.Join(candDir, renamed), cand32)

		cell := replayOnePairedCell(baseDir, candDir, "review_short", win131k, "direct_claude", sched, counter)
		if cell.Status != "failed_or_unmatched" || cell.Comparable || !cell.UnexpectedFailure ||
			cell.ModeledCostDelta != nil || cell.SavingsPct != nil {
			t.Fatalf("expected renamed pair failure with withheld deltas, got %+v", cell)
		}
		if !slices.ContainsFunc(cell.IncomparableOrErrorReasons, func(r string) bool {
			return strings.Contains(r, "cell_mismatch:window_mode")
		}) {
			t.Fatalf("expected window_mode cell_mismatch reason, got %v", cell.IncomparableOrErrorReasons)
		}
	})

	t.Run("Implementation1MExplicitMissingCapProvenFails", func(t *testing.T) {
		baseDir, candDir := t.TempDir(), t.TempDir()
		base1m, cand1m := makeValidReplayReceiptPair(t, "implementation_long", win1m, "direct_claude")
		cand1m.Summary.ExplicitCapProven = false
		fn := pairedCaptureFileName("implementation_long", win1m.ID, "direct_claude")
		writeCandidateCaptureJSONL(t, filepath.Join(baseDir, fn), base1m)
		writeCandidateCaptureJSONL(t, filepath.Join(candDir, fn), cand1m)

		cell := replayOnePairedCell(baseDir, candDir, "implementation_long", win1m, "direct_claude", sched, counter)
		if cell.Status != "failed_or_unmatched" || cell.Comparable || !cell.UnexpectedFailure ||
			cell.ModeledCostDelta != nil || cell.SavingsPct != nil {
			t.Fatalf("expected missing 1m_explicit cap failure, got %+v", cell)
		}
		if !slices.Contains(cell.IncomparableOrErrorReasons, "candidate:missing_1m_explicit_cap_proven") {
			t.Fatalf("expected missing_1m_explicit_cap_proven reason, got %v", cell.IncomparableOrErrorReasons)
		}
	})

	t.Run("CandidateCompleteButSemanticallyInvalidFails", func(t *testing.T) {
		baseDir, candDir := t.TempDir(), t.TempDir()
		base, cand := makeValidReplayReceiptPair(t, "review_short", win131k, "direct_claude")
		cand.Summary.Completion.RecallSentinelOnWire = false
		fn := pairedCaptureFileName("review_short", win131k.ID, "direct_claude")
		writeCandidateCaptureJSONL(t, filepath.Join(baseDir, fn), base)
		writeCandidateCaptureJSONL(t, filepath.Join(candDir, fn), cand)

		cell := replayOnePairedCell(baseDir, candDir, "review_short", win131k, "direct_claude", sched, counter)
		if cell.Comparable || !cell.UnexpectedFailure || cell.ModeledCostDelta != nil || cell.SavingsPct != nil {
			t.Fatalf("expected strict failure on semantically invalid complete candidate, got %+v", cell)
		}
		if cell.Candidate == nil || cell.Candidate.SemanticCorrectnessOK || len(cell.Candidate.IntegrityReasons) != 0 {
			t.Fatalf("expected candidate SemanticCorrectnessOK=false with empty IntegrityReasons, got %+v", cell.Candidate)
		}
	})

	t.Run("BaseCompleteSemanticallyInvalidFails_DocumentedIncomparablePreserved", func(t *testing.T) {
		baseDir, candDir := t.TempDir(), t.TempDir()
		base, cand := makeValidReplayReceiptPair(t, "review_short", win131k, "direct_claude")
		base.Summary.Completion.FilesRead = 0
		fn := pairedCaptureFileName("review_short", win131k.ID, "direct_claude")
		writeCandidateCaptureJSONL(t, filepath.Join(baseDir, fn), base)
		writeCandidateCaptureJSONL(t, filepath.Join(candDir, fn), cand)

		badBaseCell := replayOnePairedCell(baseDir, candDir, "review_short", win131k, "direct_claude", sched, counter)
		if badBaseCell.Comparable || !badBaseCell.UnexpectedFailure || badBaseCell.ModeledCostDelta != nil {
			t.Fatalf("expected strict failure on semantically invalid complete baseline, got %+v", badBaseCell)
		}

		base.Summary.Outcome = "incomparable"
		base.Summary.IncomparableReason = "baseline_prompt_limit_exceeded"
		writeCandidateCaptureJSONL(t, filepath.Join(baseDir, fn), base)

		docCell := replayOnePairedCell(baseDir, candDir, "review_short", win131k, "direct_claude", sched, counter)
		if docCell.Status != "incomparable" || docCell.Comparable || docCell.UnexpectedFailure ||
			docCell.ModeledCostDelta != nil || docCell.SavingsPct != nil {
			t.Fatalf("expected documented incomparable baseline without unexpected failure or cost deltas, got %+v", docCell)
		}
	})

	t.Run("TruncatedSelfConsistentCompletePairFails", func(t *testing.T) {
		baseDir, candDir := t.TempDir(), t.TempDir()
		base, cand := makeValidReplayReceiptPair(t, "review_short", win131k, "direct_claude")
		// Truncate both sides to 1 coordinator exchange and 0 utility calls while
		// keeping summary counts self-consistent and claiming complete with 37 FilesRead.
		truncate := func(r *PairedCaptureReceipt) {
			r.Exchanges = r.Exchanges[:1]
			r.Summary.TotalExchanges = 1
			r.Summary.CoordinatorCalls = 1
			r.Summary.WorkerCalls = 0
			r.Summary.UtilityCalls = 0
		}
		truncate(&base)
		truncate(&cand)
		fn := pairedCaptureFileName("review_short", win131k.ID, "direct_claude")
		writeCandidateCaptureJSONL(t, filepath.Join(baseDir, fn), base)
		writeCandidateCaptureJSONL(t, filepath.Join(candDir, fn), cand)

		cell := replayOnePairedCell(baseDir, candDir, "review_short", win131k, "direct_claude", sched, counter)
		if cell.Status != "failed_or_unmatched" || cell.Comparable || !cell.UnexpectedFailure ||
			cell.ModeledCostDelta != nil || cell.SavingsPct != nil {
			t.Fatalf("expected truncated self-consistent complete pair to fail strict replay, got %+v", cell)
		}
		if !slices.ContainsFunc(cell.IncomparableOrErrorReasons, func(r string) bool {
			return strings.Contains(r, "independent_counts:coordinator_calls")
		}) {
			t.Fatalf("expected independent_counts:coordinator_calls reason, got %v", cell.IncomparableOrErrorReasons)
		}
	})
}
