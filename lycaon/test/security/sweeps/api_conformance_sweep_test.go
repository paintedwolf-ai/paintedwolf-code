package sweeps

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/mcp/mcptest"
	"github.com/lycaon/lycaon/internal/presence"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/usernotice"
	wire "github.com/lycaon/lycaon/pkg/api"
	openapi "github.com/lycaon/lycaon/test/openapi"
	"github.com/lycaon/lycaon/test/security"
	"github.com/lycaon/lycaon/test/wiring"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// conformanceRule names one runtime invariant of the sweep.
type conformanceRule string

const (
	ruleResponsesConform             conformanceRule = "responses_conform"
	ruleUnknownResources             conformanceRule = "unknown_resources_answer_not_found"
	ruleRequestBodies                conformanceRule = "request_bodies_are_validated"
	rulePagination                   conformanceRule = "page_inputs_are_validated"
	ruleReadsHaveNoEffects           conformanceRule = "reads_have_no_side_effects"
	ruleNoSecretMaterial             conformanceRule = "no_secret_material_escapes"
	ruleMessageIsNoticeCopy          conformanceRule = "error_message_is_notice_copy"
	ruleDetailsAreDeclared           conformanceRule = "error_details_are_declared"
	ruleEventScopesAreHostIDs        conformanceRule = "event_scopes_name_host_resources"
	ruleEventPayloadsMatchSchemas    conformanceRule = "event_payloads_match_their_schemas"
	ruleOperationsSucceed            conformanceRule = "every_operation_succeeds"
	ruleKeyedOperationsAreIdempotent conformanceRule = "keyed_operations_are_idempotent"
	ruleCorpusIsCurrent              conformanceRule = "host_corpus_is_current"
	ruleRequestsNeedTheBearer        conformanceRule = "requests_need_the_bearer"
)

var conformanceRules = []conformanceRule{
	ruleResponsesConform, ruleUnknownResources, ruleRequestBodies, rulePagination,
	ruleReadsHaveNoEffects, ruleNoSecretMaterial, ruleMessageIsNoticeCopy,
	ruleDetailsAreDeclared, ruleEventScopesAreHostIDs, ruleEventPayloadsMatchSchemas,
	ruleOperationsSucceed, ruleKeyedOperationsAreIdempotent, ruleCorpusIsCurrent,
	ruleRequestsNeedTheBearer,
}

// conformanceRequestBudget bounds one request so a handler that never returns
// fails the sweep instead of hanging it.
const conformanceRequestBudget = time.Minute

// TestAPIConformance drives every operation in docs/openapi.yaml against one
// production-wired server and reports each runtime invariant as a subtest.
// Every violation is `<operationId|topic>: <probe>: <detail>`.
func TestAPIConformance(t *testing.T) {
	for _, key := range []string{
		"LYCAON_RATE_SESSIONS_PER_MIN", "LYCAON_RATE_PROMPTS_PER_MIN", "LYCAON_RATE_WRITES_PER_MIN",
		"LYCAON_RATE_SOURCE_PER_MIN", "LYCAON_RATE_EDITOR_PER_MIN", "LYCAON_RATE_PRESENCE_PER_MIN",
	} {
		// Admission limits are their own contract; the sweep sends many writes.
		t.Setenv(key, "100000000")
	}
	// The sweep signs presence proofs as the desktop shell would.
	presencePublic, presenceKey, err := ed25519.GenerateKey(rand.Reader)
	testutil.FailErr(t, "generate a presence key", err)
	t.Setenv(presence.PublicKeyEnv, base64.RawURLEncoding.EncodeToString(presencePublic))

	validator, err := openapi.Bundled()
	testutil.FailErr(t, "load the bundled OpenAPI document", err)
	doc, err := openapi.Document()
	testutil.FailErr(t, "load the bundled OpenAPI document", err)
	root, err := openapi.RepoRoot()
	testutil.FailErr(t, "find the repository root", err)
	sweep := newConformanceSweep(doc, validator, nil, nil)
	sweep.eventSchemas = openapi.NewEventSchemas(filepath.Join(root, "docs"))
	sweep.fixture = conformanceFixture{t: t, presenceKey: presenceKey}
	// A host's construction sets process-wide configuration, so the terminal
	// hosts are built before the host every other operation runs against.
	sweep.runTerminal(t)

	sweep.hold = newConformanceHold()
	// Editor presence is held still: a participant's expiry is host work on a
	// timer, and on wall time it would land in whichever read is measured then.
	h := wiring.BuildForTest(t, wiring.WithChangeDebounce(conformanceDebounce), wiring.WithFileOperationHold(sweep.hold.wait),
		wiring.WithInstalledPack(filepath.Join("testdata", "conformance-pack")),
		wiring.WithMCPConnector(conformanceMCP()), wiring.WithModelFeedFixture(),
		wiring.WithUtilityCallsPolicy(llm.UtilityCallsEnabled), wiring.WithPresenceClock(programtest.NewManualClock()))
	hub := h.MemoryHub()
	if hub == nil {
		t.Fatal("conformance sweep needs the in-memory event hub")
	}
	capture := startConformanceEventCapture(t, hub)

	projectDir := h.ProjectDir(t, "conformance")
	testutil.FailErr(t, "write fixture file", os.WriteFile(filepath.Join(projectDir, "README.md"), []byte("conformance\n"), 0o644))
	project := security.CreateTestProjectHTTP(t, h.Server, projectDir)
	if len(project.Roots) > 0 && project.Roots[0].Path != "" {
		projectDir = project.Roots[0].Path
	}
	// The sweep reads as an open window does; without a claim the host parks
	// the project and stops watching its files.
	t.Cleanup(h.ProjectLiveness.ClaimWorkspace(project.ID))
	sess := security.CreateSessionForProjectHTTP(t, h.Server, project.ID, wire.SessionPostureBuild)
	provider := createConformanceProvider(t, h.Server)
	createConformanceMCPProvider(t, h.Server)

	sweep.handler, sweep.notices = h.Server, conformanceNotices(t)
	settleSourceWatcher(t, h.Server.WaitForBackground, hub, projectDir)
	effects := openConformanceEffects(t, h, hub, projectDir, conformanceDebounce)
	sweep.effects, sweep.keyRows = effects, effects
	bindConformanceFixtures(sweep.values, project, sess, "README.md")
	sweep.values.bind("/v1/providers/{provider_id}", "", provider)
	// A keyed web research provider.
	sweep.values.bind("/v1/web-research/providers/{provider_id}", "", string(wire.WebSearchProviderTavily))
	sweep.host = h
	sweep.fixture = conformanceFixture{t: t, presenceKey: presenceKey, projectDir: projectDir, project: project, session: sess}
	hostIDs := conformanceHostLookup(t, h)
	sweep.beforeDeletes = hostIDs.remember
	sweep.runAll(t.Context())

	hub.FlushDebounced()
	events := capture.stop(t)
	sweep.checkEventScopes(events, hostIDs)
	sweep.checkEventPayloads(events)
	sweep.checkCorpus(sweep.corpus.corpus(events), filepath.Join(root, openapi.HostCorpusPath), os.Getenv("UPDATE_HOST_CORPUS") == "1")
	sweep.secrets.scanEvents(sweep.findings, events)
	sweep.report(t)
}

// conformanceNotices is the notice catalog of the host built last.
func conformanceNotices(t *testing.T) *usernotice.Catalog {
	t.Helper()
	cfg, err := usernotice.LoadEffectiveUserNotices(extpacks.Active())
	testutil.FailErr(t, "load the server's notice catalog", err)
	return usernotice.NewCatalog(cfg)
}

// bindConformanceFixtures binds the fixture project and chat by their
// addresses (host contract §11: /v1/projects/{id}, /v1/sessions/{id}) and the
// semantic query and property values that name them.
func bindConformanceFixtures(values *conformanceValues, project wire.Project, sess wire.Session, file string) {
	values.bind("/v1/projects/{id}", "project_id", project.ID)
	values.bind("/v1/sessions/{id}", "session_id", sess.ID)
	if len(project.Roots) > 0 {
		values.bind("", "root_id", project.Roots[0].ID)
	}
	values.bind("", "path", file)
}

// createConformanceProvider registers a model provider that takes an API key,
// so the credential route has a real provider to hold a secret for.
func createConformanceProvider(t *testing.T, srv http.Handler) string {
	t.Helper()
	const id = "conformance-provider"
	req := security.AuthedRequest(t, http.MethodPost, "/v1/providers",
		strings.NewReader(`{"id":"`+id+`","kind":"openai-compatible","base_url":"https://example.invalid/v1","requires_api_key":true}`))
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create provider fixture status = %d body = %s", w.Code, w.Body.String())
	}
	return id
}

// conformanceSweep holds one spec, one server, and the findings of every rule.
type conformanceSweep struct {
	ops       []*conformanceOp
	validator *openapi.Validator
	handler   http.Handler
	notices   *usernotice.Catalog
	values    *conformanceValues
	effects   conformanceEffects
	// readEffects are the effects a read may declare with x-read-starts-work.
	readEffects map[string]readEffect
	// hold keeps a file operation cancelable for the cancel recipe.
	hold *conformanceHold
	// memo keeps what recipes made, once per sweep.
	memo *sweepMemo
	// firstUseOp is the side-effecting keyed operation whose first use races.
	firstUseOp string
	keyRows    conformanceKeyRows
	// readObserved names reads whose answered request has already been checked for effects.
	readObserved map[string]bool
	secrets      *conformanceSecrets
	eventSchemas *openapi.EventSchemas
	// host and fixture serve recipes that seed what no operation creates;
	// both are empty for the sweep's own fixture API.
	host    *wiring.Harness
	fixture conformanceFixture
	// beforeDeletes runs once the resources every later probe needs exist,
	// before the delete stage removes them.
	beforeDeletes func(context.Context)
	// lastMutation names the latest success request, for diagnostics.
	lastMutation string
	corpus       *corpusRecorder
	findings     *conformanceFindings
	// children maps a collection path to the path parameters addressed below it.
	children map[string][]string
	// outcomes is shared by every sweep of one run, terminal hosts included.
	outcomes *conformanceOutcomes
}

// conformanceOutcomes records, per operation, whether a validated success
// was seen and the last answer otherwise, and what the walks covered.
type conformanceOutcomes struct {
	mu         sync.Mutex
	succeeded  map[string]bool
	lastAnswer map[string]string
	// replayed counts keyed operations whose success was replayed.
	replayed int
	// replayedOps records each keyed operation whose replay check actually ran.
	replayedOps map[string]bool
	// concurrentFirstUseOps records each operation whose concurrent first-use check ran.
	concurrentFirstUseOps map[string]bool
	// paged counts lists walked one row at a time.
	paged int
	// created holds the project and chat ids the host answered from a create.
	created map[string]bool
}

func newConformanceSweep(doc *openapi3.T, validator *openapi.Validator, handler http.Handler, notices *usernotice.Catalog) *conformanceSweep {
	s := &conformanceSweep{
		ops: conformanceOperations(doc), validator: validator, handler: handler, notices: notices,
		values: newConformanceValues(), secrets: &conformanceSecrets{}, findings: newConformanceFindings(), readEffects: hostReadEffects, memo: &sweepMemo{},
		// A file operation admits through one durable request row per key.
		firstUseOp: "createProjectSourceEntry",
		children:   map[string][]string{}, readObserved: map[string]bool{},
		outcomes: &conformanceOutcomes{
			succeeded:             map[string]bool{},
			lastAnswer:            map[string]string{},
			replayedOps:           map[string]bool{},
			concurrentFirstUseOps: map[string]bool{},
			created:               map[string]bool{},
		},
		corpus: newCorpusRecorder(corpusRead),
	}
	seen := map[string]bool{}
	for _, op := range s.ops {
		for i, p := range op.PathParams {
			collection := strings.TrimSuffix(op.prefix(i), "/{"+p.Name+"}")
			if key := collection + "\x00" + p.Name; !seen[key] {
				seen[key] = true
				s.children[collection] = append(s.children[collection], p.Name)
			}
		}
	}
	return s
}

// runAll runs every phase in dependency order: reads discover fixtures and
// prove read purity; secrets are seeded and reads repeated so every later
// response is scanned for them; the probes then run against real fixtures,
// unauthenticated ones last so a route that acts without a credential cannot
// disturb the others.
func (s *conformanceSweep) runAll(ctx context.Context) {
	s.sweepReads(ctx)
	s.seedSecrets(ctx)
	s.sweepReads(ctx)
	s.probePagination(ctx)
	s.probeUnknownResources(ctx)
	s.probeRequestBodies(ctx)
	s.probeCredentials(ctx)
	s.probeSuccessPaths(ctx, stageCreate, stageChange)
	s.sweepReads(ctx)
	s.walkPages(ctx)
	if s.beforeDeletes != nil {
		s.beforeDeletes(ctx)
	}
	s.probeSuccessPaths(ctx, stageDelete, stageHostWide)
	s.checkCoverage()
}

// report prints each rule's violations, sorted, as its own subtest.
func (s *conformanceSweep) report(t *testing.T) {
	t.Helper()
	for _, note := range s.findings.notes() {
		t.Log(note)
	}
	for _, rule := range conformanceRules {
		t.Run(string(rule), func(t *testing.T) {
			violations := s.findings.list(rule)
			for _, v := range violations {
				t.Errorf("%s", v)
			}
			if len(violations) > 0 {
				t.Logf("%s: %d violations", rule, len(violations))
			}
		})
	}
}

// conformanceRequest is one request the sweep sends.
type conformanceRequest struct {
	op     *conformanceOp
	probe  string
	params map[string]string
	query  url.Values
	// body is sent when non-nil; stream replaces it for oversized bodies.
	body   []byte
	stream io.Reader
	// announcedLength, when positive, is the Content-Length the request declares.
	announcedLength     int64
	contentType         string
	credential          requestCredential
	disconnectAfterBody bool
}

// conformanceExchange is one observed response.
type conformanceExchange struct {
	req    conformanceRequest
	status int
	header http.Header
	body   []byte
	// apiErr is the decoded error envelope of a 4xx/5xx JSON body.
	apiErr *conformanceAPIError
}

type conformanceAPIError struct {
	Code            wire.ApiErrorCode `json:"code"`
	Message         string            `json:"message"`
	Title           string            `json:"title"`
	SuggestedAction string            `json:"suggested_action"`
	Details         map[string]any    `json:"details"`
}

func (ex conformanceExchange) code() string {
	if ex.apiErr == nil {
		return ""
	}
	return string(ex.apiErr.Code)
}

// outcome is how a violation names the response.
func (ex conformanceExchange) outcome() string {
	if code := ex.code(); code != "" {
		return fmt.Sprintf("%d %s", ex.status, code)
	}
	return fmt.Sprintf("%d", ex.status)
}

func jsonRequest(op *conformanceOp, probe string, params map[string]string, query url.Values, body any) conformanceRequest {
	raw, err := json.Marshal(body)
	if err != nil {
		panic(fmt.Sprintf("encode synthesized body for %s: %v", op.ID, err))
	}
	return conformanceRequest{op: op, probe: probe, params: params, query: query, body: raw, contentType: "application/json"}
}

// send executes one request and applies the rules every response obeys.
func (s *conformanceSweep) send(ctx context.Context, req conformanceRequest) conformanceExchange {
	target := req.op.Path
	for name, value := range req.params {
		target = strings.ReplaceAll(target, "{"+name+"}", url.PathEscape(value))
	}
	if len(req.query) > 0 {
		target += "?" + req.query.Encode()
	}
	var body io.Reader
	switch {
	case req.stream != nil:
		body = req.stream
	case req.body != nil:
		body = bytes.NewReader(req.body)
	}
	reqCtx, cancel := context.WithTimeout(ctx, conformanceRequestBudget)
	defer cancel()
	r := httptest.NewRequestWithContext(reqCtx, req.op.Method, target, body)
	if req.disconnectAfterBody {
		r.Body = &disconnectAfterRead{ReadCloser: r.Body, cancel: cancel}
	}
	switch req.credential {
	case credentialValid:
		r.Header.Set("Authorization", "Bearer "+os.Getenv("LYCAON_API_TOKEN"))
	case credentialWrong:
		r.Header.Set("Authorization", "Bearer not-"+api.TestAPIToken)
	case credentialNone:
	}
	if req.announcedLength > 0 {
		r.ContentLength = req.announcedLength
	}
	if req.contentType != "" {
		r.Header.Set("Content-Type", req.contentType)
	}
	rec := &conformanceRecorder{ResponseRecorder: httptest.NewRecorder()}
	if req.op.Streams {
		// A stream ends when its client leaves; the first flush is the answer.
		rec.onFlush = cancel
	}
	s.handler.ServeHTTP(rec, r)
	ex := conformanceExchange{req: req, status: rec.Code, header: rec.Header().Clone(), body: bytes.Clone(rec.Body.Bytes())}
	if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
		s.findings.add(ruleResponsesConform, req.op.ID, req.probe, "no answer within %s", conformanceRequestBudget)
	}
	s.observe(ctx, &ex)
	return ex
}

// sendAll sends requests one at a time, in order. Concurrent probes would
// race each other's mutation fences and make answers depend on scheduling.
func (s *conformanceSweep) sendAll(ctx context.Context, reqs []conformanceRequest) []conformanceExchange {
	out := make([]conformanceExchange, len(reqs))
	for i, req := range reqs {
		out[i] = s.send(ctx, req)
	}
	return out
}

// observe applies the rules every response obeys: it is declared and matches
// its schema, an error is the envelope with host copy, and no secret escapes.
func (s *conformanceSweep) observe(ctx context.Context, ex *conformanceExchange) {
	if ex.status >= 400 && strings.HasPrefix(ex.header.Get("Content-Type"), "application/json") {
		var apiErr conformanceAPIError
		dec := json.NewDecoder(bytes.NewReader(ex.body))
		dec.UseNumber()
		if err := dec.Decode(&apiErr); err == nil && apiErr.Code != "" {
			ex.apiErr = &apiErr
		}
	}
	valid := s.checkResponse(ctx, *ex)
	s.recordOutcome(ctx, *ex, valid)
	s.checkErrorCopy(*ex)
	s.secrets.scanExchange(s.findings, *ex)
}

// disconnectAfterRead closes the client after the handler receives its complete request.
type disconnectAfterRead struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (r *disconnectAfterRead) Read(buffer []byte) (int, error) {
	count, err := r.ReadCloser.Read(buffer)
	if err == io.EOF {
		r.cancel()
	}
	return count, err
}

// conformanceRecorder cancels a stream on its first flush.
type conformanceRecorder struct {
	*httptest.ResponseRecorder
	onFlush func()
}

func (r *conformanceRecorder) Flush() {
	r.ResponseRecorder.Flush()
	if r.onFlush != nil {
		r.onFlush()
	}
}

// conformanceFindings collects violations by rule; safe for concurrent use.
type conformanceFindings struct {
	mu     sync.Mutex
	byRule map[conformanceRule]map[string]bool
	info   []string
}

func newConformanceFindings() *conformanceFindings {
	return &conformanceFindings{byRule: map[conformanceRule]map[string]bool{}}
}

func (f *conformanceFindings) add(rule conformanceRule, subject, probe, format string, args ...any) {
	line := subject + ": " + probe + ": " + fmt.Sprintf(format, args...)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.byRule[rule] == nil {
		f.byRule[rule] = map[string]bool{}
	}
	f.byRule[rule][line] = true
}

// note records sweep coverage that is not a violation, such as a fixture the
// sweep could not create.
func (f *conformanceFindings) note(format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.info = append(f.info, fmt.Sprintf(format, args...))
}

func (f *conformanceFindings) list(rule conformanceRule) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.byRule[rule]))
	for line := range f.byRule[rule] {
		out = append(out, line)
	}
	sort.Strings(out)
	return out
}

func (f *conformanceFindings) notes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.info...)
}

func (s *conformanceSweep) recordOutcome(ctx context.Context, ex conformanceExchange, valid bool) {
	// Only the success recipe owns completion. Other probes may deliberately
	// cancel work or hold it open. A warming read needs a later ready response.
	completed := valid && ex.status/100 == 2
	if completed && ex.status == http.StatusAccepted {
		completed = false
		if ex.req.probe == "success" {
			if err := s.checkAccepted(ctx, ex); err != nil {
				s.findings.add(ruleOperationsSucceed, ex.req.op.ID, "completion", "%v", err)
			} else {
				completed = true
			}
		}
	}

	s.outcomes.mu.Lock()
	defer s.outcomes.mu.Unlock()
	id := ex.req.op.ID
	if valid {
		s.corpus.record(ex)
	}
	if completed {
		s.outcomes.succeeded[id] = true
		return
	}
	answer := ex.req.probe + " answered " + ex.outcome()
	if ex.apiErr != nil && len(ex.apiErr.Details) > 0 {
		answer += fmt.Sprintf(" %v", ex.apiErr.Details)
	}
	s.outcomes.lastAnswer[id] = answer
}

// conformanceFixture is the project and chat every sweep starts from, and
// the test that owns them, for recipes that start servers or write files.
type conformanceFixture struct {
	t           *testing.T
	presenceKey ed25519.PrivateKey
	projectDir  string
	project     wire.Project
	session     wire.Session
}

// conformanceMCPProvider serves the conformance pack's choice step, search
// source and read command.
const conformanceMCPProvider = "conformance-tracker"

func conformanceMCP() *mcptest.Connector {
	// Choice steps and search sources call only read-only tools.
	readOnly := &sdkmcp.ToolAnnotations{ReadOnlyHint: true}
	return &mcptest.Connector{
		Tools: map[string][]*sdkmcp.Tool{
			"svca": {{Name: "do", Description: "do"}},
			conformanceMCPProvider: {
				{Name: "list_items", Description: "List items", Annotations: readOnly},
				{Name: "search_items", Description: "Search items", Annotations: readOnly},
				{Name: "get_item", Description: "Read an item", Annotations: readOnly},
			},
		},
		Results: map[string]map[string]string{conformanceMCPProvider: {
			"list_items":   `{"choices":[{"id":"item-1","label":"Item one","description":"The first item"}]}`,
			"search_items": `{"results":[{"item_id":"item-1","title":"Item one","kind":"task","state":"open","activation":{"item-id":"item-1"}}]}`,
			"get_item":     `{"item_id":"item-1","title":"Item one"}`,
		}},
	}
}

// createConformanceMCPProvider enables the provider the conformance pack
// requires.
func createConformanceMCPProvider(t *testing.T, srv http.Handler) {
	t.Helper()
	req := security.AuthedRequest(t, http.MethodPost, "/v1/mcp/providers",
		strings.NewReader(`{"source":"custom","id":"`+conformanceMCPProvider+`","url":"http://127.0.0.1:9/mcp","enabled":true}`))
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create MCP provider fixture status = %d body = %s", w.Code, w.Body.String())
	}
	// Listing connects the provider, so the contribution frame the recipes
	// capture already holds its tools.
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, security.AuthedRequest(t, http.MethodGet, "/v1/mcp/providers/"+conformanceMCPProvider+"/tools", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("list MCP provider fixture tools status = %d body = %s", w.Code, w.Body.String())
	}
}

// sweepMemo is what one sweep's recipes made; it lives as long as the sweep.
type sweepMemo struct {
	mu     sync.Mutex
	values map[string]any
}

func (m *sweepMemo) load(key string) (any, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.values[key]
	return value, ok
}

func (m *sweepMemo) store(key string, value any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.values == nil {
		m.values = map[string]any{}
	}
	m.values[key] = value
}

func (m *sweepMemo) loadOrStore(key string, value any) any {
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.values[key]; ok {
		return existing
	}
	if m.values == nil {
		m.values = map[string]any{}
	}
	m.values[key] = value
	return value
}
