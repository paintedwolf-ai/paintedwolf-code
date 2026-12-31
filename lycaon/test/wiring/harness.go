package wiring

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lycaon/lycaon/internal/app"
	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/mcp/mcptest"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	bundleddriver "github.com/lycaon/lycaon/internal/scan/drivers/bundled"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	scannerfixture "github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/testutil/scantest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workertopology"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Harness holds a production-wired ServeApp for E2E tests.
type Harness struct {
	*app.ServeApp
	Recording       *llmtest.RecordingClient
	Store           *store.Repositories
	testDir         string
	dbPath          string
	settlesTopology bool
	startup         *ServeStartup
}

// BuildForTest assembles a host in a temporary directory.
func BuildForTest(t *testing.T, opts ...Option) *Harness {
	t.Helper()
	dir := t.TempDir()
	CleanupBundledRuntime(t, filepath.Join(dir, "config"))
	return BuildForTestAt(t, dir, opts...)
}

// CleanupBundledRuntime removes sealed engine directories before t.TempDir cleanup.
// Register it for a test-owned config root before starting the scanner host.
func CleanupBundledRuntime(t *testing.T, configDir string) {
	t.Helper()
	root := enginepaths.OpengrepRuntimeRootUnder(configDir)
	t.Cleanup(func() {
		testutil.FailErr(t, "clean bundled scanner runtime", bundleddriver.RemoveOfflineRuntimeTree(root))
	})
}

// BuildForTestAt boots on a caller-owned directory, including an existing store.
func BuildForTestAt(t *testing.T, dir string, opts ...Option) *Harness {
	t.Helper()
	requirePreparedHostProcess(t)
	configDir := filepath.Join(dir, "config")
	testutil.FailErr(t, "create device configuration", os.MkdirAll(configDir, 0o700))
	t.Setenv("LYCAON_CONFIG_DIR", configDir)
	// Retire process-wide cached trees before removing their directory.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		testutil.FailErr(t, "clear source catalog", sourcecatalog.Process().Trees.ClearTreeStores(ctx, nil))
	})

	o := defaultOptions()
	for _, opt := range opts {
		opt(&o)
	}
	startup := NewServeStartup()
	cfg := configuration.Config{
		Startup:                 startup,
		TestUtilityCalls:        o.utilityCallsPolicy,
		WebResearchExchange:     o.webResearchExchange,
		TestChangeDebounce:      o.changeDebounce,
		TestFileOperationHold:   o.fileOperationHold,
		TestProgramClock:        o.programClock,
		TestPresenceClock:       o.presenceClock,
		TestStoreCommitObserver: o.storeCommitObserver,
		TestGitStartSSH:         o.gitStartSSH,
	}
	cfg.ConfigRoot = configlayout.FindModuleRoot()
	if o.configRoot != nil {
		cfg.ConfigRoot = *o.configRoot
	}
	// Install packs before the builder resolves the catalog.
	installHarnessPacks(t, o.installedPackDirs)
	testDir := dir
	// Restore read-only snapshots before the directory is removed.
	t.Cleanup(func() { restoreTreePermissions(filepath.Join(testDir, "source-snapshots")) })
	dbPath := filepath.Join(testDir, "wiring-test.db")
	if _, err := os.Stat(dbPath); errors.Is(err, fs.ErrNotExist) {
		CloneDatabaseBaseline(t, dbPath)
	} else {
		testutil.FailErr(t, "inspect store", err)
	}
	cfg.DBPath = dbPath
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.MockLLMPath = mockLLMConfigPath(t)
	cfg.TestMCPGlobalOverridePath = filepath.Join(testDir, "mcp-test.yaml")
	if o.mcpConnector != nil {
		cfg.TestMCPConnector = o.mcpConnector
	} else {
		cfg.TestMCPConnector = &mcptest.Connector{Tools: map[string][]*sdkmcp.Tool{
			"svca": {{Name: "do", Description: "do"}},
		}}
	}
	if o.secretMatcher != nil {
		cfg.TestSecretMatcher = o.secretMatcher
	}
	cfg.TestDecider = o.decider
	if o.coordinatorLoopDisabled {
		lim := settings.DefaultSessionLimits()
		loop := false
		lim.CoordinatorLoop = &loop
		cfg.TestSessionLimits = &lim
	}
	switch {
	case o.scanRegistry != nil:
		cfg.TestScanRegistry = o.scanRegistry
	case o.useBundledScanners:
		cfg.TestAdvisoryDatabase = scantest.OSVExport(t)
	case o.scanner != nil:
		cfg.TestScanRegistry = &scannerfixture.MockRegistry{Scanner: o.scanner}
	default:
		cfg.TestScanRegistry = &scannerfixture.MockRegistry{Scanner: &scannerfixture.MockScanner{
			// Match the bundled secret scanner categories.
			CategoryList: []wire.ScanCategory{wire.ScanCategorySecret, wire.ScanCategorySecurity, wire.ScanCategorySCA},
			Result:       &scanoutput.Result{FindingsCount: 0},
		}}
	}
	if !o.productionCostPricer {
		cfg.TestCostPricer = testCostPricer{}
	} else {
		cfg.TestPricingGetBytes = func(_ context.Context, rawURL string) ([]byte, error) {
			t.Errorf("unexpected live pricing feed fetch: %s", rawURL)
			return nil, fmt.Errorf("pricing feed network fetch disabled in wiring test: %s", rawURL)
		}
	}
	if o.modelFeedFixture {
		cfg.TestModelFeedDocument = filepath.Join(configlayout.FindModuleRoot(), "internal", "pricing", "testdata", "models-dev", "api.json")
	}
	if o.failLegs {
		cfg.TestOrchestrator = failingLegsOrchestrator
	} else if o.autoFailLegs {
		cfg.TestOrchestrator = autoFailOrchestrator
	} else if o.autoCompleteLegs {
		cfg.TestOrchestrator = autoCompleteOrchestrator
	}
	var recording *llmtest.RecordingClient
	var sa *app.ServeApp
	switch {
	case o.llmClient != nil:
		cfg.TestLLMClient = o.llmClient
	case o.recording:
		// Mock routing bypasses the provider registry, so the recorder sits behind
		// the registry's outbound screen as a provider request would.
		script := o.recordedScript
		if script == nil {
			script = loadMockConfig(t)
		}
		recording = llmtest.NewRecordingClient(llm.NewMockProvider(script))
		cfg.TestLLMClient = &screenedClient{next: recording, registry: func() *llm.Registry {
			return sa.Sessions.Manager.Coordinator.Model.LLMService.Registry
		}}
	default:
		cfg.TestLLMClient = llm.NewMockProvider(loadMockConfig(t))
	}

	var err error
	sa, err = app.Build(t.Context(), cfg)
	testutil.FailErr(t, "build app", err)
	t.Cleanup(func() { testutil.FailErr(t, "close test app", sa.Close()) })

	if o.replaceManifests != nil {
		sa.Workflows.Manager.Resolver.Overlay = workflowdef.NewRegistry(o.replaceManifests)
	}
	if o.globalApprovalPosture != "" {
		testutil.FailErr(t, "set approval posture", sa.Server.Admin.Settings.Service.Approvals.PutGlobal(settings.ApprovalConfig{Posture: o.globalApprovalPosture}))
	}

	trackHost(t.Name(), sa)

	harnessStore := sa.Sessions.Store
	// Seeded and runtime evidence share the same content directory.
	harnessStore.SetDataDir(testDir)
	h := &Harness{
		ServeApp:        sa,
		Recording:       recording,
		Store:           harnessStore,
		testDir:         testDir,
		dbPath:          dbPath,
		settlesTopology: o.autoCompleteLegs || o.autoFailLegs,
		startup:         startup,
	}
	return h
}

// ProjectDir creates a fixture under the harness teardown root.
func (h *Harness) ProjectDir(t *testing.T, name string) string {
	t.Helper()
	if h == nil || strings.TrimSpace(h.testDir) == "" {
		t.Fatal("harness test dir not configured")
	}
	dir := filepath.Join(h.testDir, name)
	testutil.FailErr(t, "create project directory", os.MkdirAll(dir, 0o755))
	return dir
}

// DatabasePath is the harness's durable store file.
func (h *Harness) DatabasePath() string {
	return h.dbPath
}

// HostProjectDir returns the sidecar host-data tree for projectID (evidence JSONL root).
func (h *Harness) HostProjectDir(t *testing.T, projectID string) string {
	t.Helper()
	if h == nil || strings.TrimSpace(h.testDir) == "" {
		t.Fatal("harness test dir not configured")
	}
	dir, err := project.EnsureHostDataDir(h.testDir, projectID)
	testutil.FailErr(t, "ensure host project directory", err)
	return dir
}

// RegisterManifest adds or overrides a workflow manifest on the built registry.
func (h *Harness) RegisterManifest(manifest workflowdef.Manifest) {
	if h == nil || h.Workflows.Manager == nil {
		return
	}
	m := workflowdef.FinalizeManifest(manifest)
	key := m.ID + "@" + m.Version
	all := h.Workflows.Manager.Resolver.Overlay.All()
	if all == nil {
		all = map[string]workflowdef.Manifest{}
	}
	all[key] = m
	h.Workflows.Manager.Resolver.Overlay = workflowdef.NewRegistry(all)
}

// AttachProjectRoot attaches dir to projectID for the rest of the test, then
// detaches it through the host's root removal, so roots attached one per case
// on a shared host release their watches and pins as a user's detach would.
func (h *Harness) AttachProjectRoot(t *testing.T, projectID, dir string) string {
	t.Helper()
	rootID := testdbseed.InsertProjectRoot(t, h.DB, projectID, dir)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		url := "/v1/projects/" + projectID + "/roots/" + rootID + "?force=true"
		for range 3 {
			req := httptest.NewRequestWithContext(ctx, http.MethodDelete, url, nil)
			req.Header.Set("Authorization", "Bearer "+h.APIToken)
			w := httptest.NewRecorder()
			h.Server.ServeHTTP(w, req)
			if w.Code == http.StatusNoContent {
				return
			}
			if w.Code == http.StatusConflict {
				var busy wire.ErrorResponse
				if json.Unmarshal(w.Body.Bytes(), &busy) == nil {
					if digest, _ := busy.Details["dependents_digest"].(string); digest != "" {
						url = "/v1/projects/" + projectID + "/roots/" + rootID + "?force=true&dependents_digest=" + digest
						continue
					}
				}
			}
			t.Errorf("detach project root: status %d: %s", w.Code, w.Body.String())
			return
		}
		t.Errorf("detach project root: dependents kept changing during cleanup")
	})
	return rootID
}

// CreateHarnessSession seeds project registry rows and creates a SQL-backed session for wiring tests.
func (h *Harness) CreateHarnessSession(t *testing.T, req wire.CreateSessionRequest, dir string) (*wire.Session, error) {
	t.Helper()
	if h == nil || h.Store == nil || h.DB == nil {
		t.Fatal("harness store missing")
	}
	testdbseed.InsertProjectRoot(t, h.DB, testdbseed.DefaultProjectID, dir)
	if strings.TrimSpace(req.ProjectID) == "" {
		req.ProjectID = testdbseed.DefaultProjectID
	}
	return h.Store.Sessions.Create(t.Context(), req, testdbseed.DefaultProjectID)
}

// SetAgentType makes a stored session run as the named agent.
func (h *Harness) SetAgentType(t *testing.T, sessionID, agentType string) {
	t.Helper()
	testutil.FailErr(t, "set agent type", h.Store.Sessions.UpdateSession(t.Context(), sessionID, func(sess *wire.Session) {
		sess.AgentType = agentType
	}))
}

// OwnerCtx binds the harness host owner to ctx as the deciding caller.
func (h *Harness) OwnerCtx(t testing.TB, ctx context.Context) context.Context {
	t.Helper()
	return testdbseed.OwnerCaller(t, ctx, h.DB)
}

// CoordinatorToolContext builds a coordinator ToolContext bound to sess and dir.
func (h *Harness) CoordinatorToolContext(t *testing.T, ctx context.Context, sess *wire.Session, dir string) tools.ToolContext {
	t.Helper()
	var activeRootID string
	testutil.FailErr(t, "resolve primary root", h.DB.QueryRowContext(
		ctx,
		"SELECT id FROM project_roots WHERE project_id = ? AND is_primary = 1",
		sess.ProjectID,
	).Scan(&activeRootID))
	return tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID:  sess.ID,
			ProjectID:  sess.ProjectID,
			Agent:      "coordinator",
			ToolCallID: uuid.NewString(),
		},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: activeRootID, Label: "root", Path: dir, IsPrimary: true}},
			ActiveRootID: activeRootID,
		},
		Host: tools.InvocationHost{
			SessionOutputDir:  t.TempDir(),
			SessionScratchDir: t.TempDir(),
		},
	}
}

// SeedProgress supplies a pending checklist that survives turn bootstrap. It binds
// the session's workflow first, as a user request does before any plan write.
func (h *Harness) SeedProgress(t *testing.T, ctx context.Context, sessionID string) {
	t.Helper()
	if h == nil || h.ToolRegistry == nil {
		t.Fatal("harness tool registry missing")
	}
	if h.Workflows.Manager == nil {
		t.Fatal("harness has no workflow manager; a plan needs a workflow run")
	}
	_, err := h.Workflows.Manager.Ambient.EnsureSessionWorkflow(ctx, sessionID)
	testutil.FailErr(t, "bind session workflow", err)
	args := map[string]any{
		"replace": []any{map[string]any{"label": "wiring test plan", "state": "pending"}},
	}
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sessionID}}
	if _, err := h.ToolRegistry.Run(ctx, "update_progress", args, tc); err != nil {
		t.Fatalf("SeedProgress: %v", err)
	}
}

// ProgressUpdateArgs builds row-DML update_progress arguments from checklist lines,
// updating existing row IDs in place and appending or removing rows as needed.
func (h *Harness) ProgressUpdateArgs(t *testing.T, ctx context.Context, sessionID, content string) map[string]any {
	t.Helper()
	current, err := progress.NewSQLStore(h.DB, store.NewSQL(h.DB)).Snapshot(ctx, sessionID)
	testutil.FailErr(t, "read progress snapshot", err)
	desired := parseHarnessProgressLines(content)
	if len(current.Rows) == 0 {
		rows := make([]any, len(desired))
		for i, r := range desired {
			rows[i] = map[string]any{"label": r.Label, "state": r.State}
		}
		return map[string]any{"replace": rows}
	}
	args := map[string]any{}
	shared := min(len(current.Rows), len(desired))
	if shared > 0 {
		updates := make([]any, 0, shared)
		for i := range shared {
			updates = append(updates, map[string]any{
				"id":    current.Rows[i].ID,
				"state": desired[i].State,
				"label": desired[i].Label,
			})
		}
		args["update"] = updates
	}
	if len(desired) > len(current.Rows) {
		adds := make([]any, 0, len(desired)-len(current.Rows))
		for _, r := range desired[len(current.Rows):] {
			adds = append(adds, map[string]any{"label": r.Label, "state": r.State})
		}
		args["add"] = adds
	}
	if len(current.Rows) > len(desired) {
		removes := make([]any, 0, len(current.Rows)-len(desired))
		for _, r := range current.Rows[len(desired):] {
			removes = append(removes, r.ID)
		}
		args["remove"] = removes
	}
	return args
}

func parseHarnessProgressLines(content string) []progress.RowSpec {
	var out []progress.RowSpec
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(line, "- [ ] "):
			out = append(out, progress.RowSpec{State: "pending", Label: strings.TrimSpace(line[6:])})
		case strings.HasPrefix(line, "- [x] "), strings.HasPrefix(line, "- [X] "):
			out = append(out, progress.RowSpec{State: "done", Label: strings.TrimSpace(line[6:])})
		case strings.HasPrefix(line, "- [~] "):
			out = append(out, progress.RowSpec{State: "na", Label: strings.TrimSpace(line[6:])})
		case strings.HasPrefix(line, "- [>] "):
			out = append(out, progress.RowSpec{State: "optional", Label: strings.TrimSpace(line[6:])})
		}
	}
	return out
}

// MemoryHub returns the event hub when backed by MemoryHub, unwrapping publishers.
func (h *Harness) MemoryHub() *events.MemoryHub {
	if h == nil {
		return nil
	}
	hub := h.Events
	for hub != nil {
		if memory, ok := hub.(*events.MemoryHub); ok {
			return memory
		}
		unwrap, ok := hub.(interface{ Unwrap() events.ReplayHub })
		if !ok {
			return nil
		}
		hub = unwrap.Unwrap()
	}
	return nil
}

func mockLLMConfigPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(configlayout.FindModuleRoot(), "config", "fixtures", "mock_llm.yaml")
}

type testCostPricer struct{}

// NoCharge: the fixture prices every provider, so none is local-free.
func (testCostPricer) NoCharge(_, _ string) bool { return false }

func (testCostPricer) EstimateCost(_, _ string, usage cost.TokenUsage) (cost.CostEstimate, error) {
	usd := (float64(usage.PromptTokens)/1000)*0.005 + (float64(usage.CompletionTokens)/1000)*0.015
	if usd <= 0 {
		usd = 0.01
	}
	asOf := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	return cost.CostEstimate{
		EstimatedUSD:  usd,
		Currency:      "USD",
		PricingSource: "fixture",
		PricedAsOf:    asOf,
	}, nil
}

// autoCompleteOrchestrator dispatches legs that complete immediately.
func autoCompleteOrchestrator(deps orchestration.OrchestratorDeps) orchestration.Orchestrator {
	runtime := deps.Workers.(*workertopology.Runtime)
	deps.Workers = &autoCompleteTopologyWorkers{TopologyWorkers: runtime, queue: runtime.Queue, tasks: runtime.Tasks}
	return orchestration.NewOrchestratorImpl(deps)
}

func autoFailOrchestrator(deps orchestration.OrchestratorDeps) orchestration.Orchestrator {
	runtime := deps.Workers.(*workertopology.Runtime)
	deps.Workers = &autoFailTopologyWorkers{TopologyWorkers: runtime, queue: runtime.Queue, tasks: runtime.Tasks}
	return orchestration.NewOrchestratorImpl(deps)
}

// restoreTreePermissions makes a materialized snapshot tree removable again.
func restoreTreePermissions(root string) {
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			_ = os.Chmod(path, 0o700)
		}
		return nil
	})
}

// screenedClient screens each request with the built host's outbound screen
// before the next client sees it.
type screenedClient struct {
	next     modelcall.LLMClient
	registry func() *llm.Registry
}

// mockDestination is the screen destination the harness model stands for.
var mockDestination = llm.ScreenDestination{ID: "mock", Label: "Mock model"}

func (c *screenedClient) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	screened, err := c.registry().ScreenOutbound(ctx, mockDestination, req)
	if err != nil {
		return nil, err
	}
	return c.next.Complete(ctx, screened)
}

func (c *screenedClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	screened, err := c.registry().ScreenOutbound(ctx, mockDestination, req)
	if err != nil {
		return nil, err
	}
	return c.next.Stream(ctx, screened)
}
