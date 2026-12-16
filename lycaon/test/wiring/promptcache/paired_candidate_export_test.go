package promptcache

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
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

	"github.com/lycaon/lycaon/internal/llm/modelcall"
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
// egress guard windows during TestHostWorkloadMatrix, exporting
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
	// compactionWindows holds each distinct compaction window the host
	// resolved for the cell's session.
	compactionWindows []int
	// finished counts responses the loopback provider has finished writing.
	finished int
}

// causalSlot carries one request's arrival order from Wrap to Record and the
// index of its recorded exchange back.
type causalSlot struct {
	sentAfter int
	index     int
}

type causalSlotKey struct{}

// Wrap records, for every request the loopback provider serves, how many
// responses had finished when it arrived and when its own response finished,
// so replay orders cache publication causally rather than by wall clock.
func (rec *candidatePairedRecorder) Wrap(next http.HandlerFunc) http.Handler {
	if rec == nil || !rec.enabled {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		slot := &causalSlot{sentAfter: rec.finished, index: -1}
		rec.mu.Unlock()
		next(w, r.WithContext(context.WithValue(r.Context(), causalSlotKey{}, slot)))
		rec.mu.Lock()
		defer rec.mu.Unlock()
		if slot.index >= 0 {
			rec.finished++
			rec.exchanges[slot.index].ResponseRank = rec.finished
		}
	})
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

// ObserveCompactionWindow records the compaction window the host resolved for
// the cell's session.
func (rec *candidatePairedRecorder) ObserveCompactionWindow(window int) {
	if rec == nil || !rec.enabled {
		return
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if !slices.Contains(rec.compactionWindows, window) {
		rec.compactionWindows = append(rec.compactionWindows, window)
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
	facts *hostSendFacts,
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
		HostFacts:        facts,
	}
	if json.Valid(raw) {
		ex.RawBody = append(json.RawMessage(nil), raw...)
	}
	if slot, ok := r.Context().Value(causalSlotKey{}).(*causalSlot); ok {
		ex.SentAfterResponses = slot.sentAfter
		slot.index = len(rec.exchanges)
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
		reasons = append(reasons, string(inv.Outcome))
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
			CompactionWindows:    slices.Clone(rec.compactionWindows),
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

const (
	// AttributionUnknown labels base-capture writes whose source provenance is
	// absent on the baseline branch.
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
	// SentAfterResponses is how many responses the loopback provider had
	// finished when this request arrived; ResponseRank is when its own
	// response finished, from 1, or zero if it never did.
	SentAfterResponses int `json:"sent_after_responses"`
	ResponseRank       int `json:"response_rank"`

	// Optional candidate-side provenance fields; absent on baseline captures.
	PrimaryCause     string            `json:"primary_cause,omitempty"`
	HasVolatileTail  bool              `json:"has_volatile_tail,omitempty"`
	SourceProvenance bool              `json:"source_provenance,omitempty"`
	WriteSpans       []PairedWriteSpan `json:"write_spans,omitempty"`
	// HostFacts is the host's layout of the request and the session's recorded
	// compaction adoptions when it arrived; absent for one-shot utility calls.
	HostFacts *hostSendFacts `json:"host_facts,omitempty"`
}

// PairedCaptureSummary mirrors the summary header persisted by
// test/prompt-cache-base-paired.
type PairedCaptureSummary struct {
	CellID               string                   `json:"cell_id"`
	Workload             string                   `json:"workload"`
	WindowMode           string                   `json:"window_mode"`
	WindowTokens         int                      `json:"window_tokens"`
	WindowSource         string                   `json:"window_source"`
	CompactionWindows    []int                    `json:"observed_compaction_windows"`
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
