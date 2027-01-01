package wiring

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lycaon/lycaon/internal/api/contractfixture"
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
	"github.com/lycaon/lycaon/internal/progress/progresstest"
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
	if o.maxToolResultBytes > 0 {
		lim := settings.DefaultSessionLimits()
		if cfg.TestSessionLimits != nil {
			lim = *cfg.TestSessionLimits
		}
		lim.MaxToolResultBytes = o.maxToolResultBytes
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
		got, err := contractfixture.ForceRemoval(ctx, h.Server, projectID, wire.ProjectRemovalRequest{RootID: rootID})
		if err != nil || got.RootState != "removed" {
			t.Errorf("detach project root = %+v, %v", got, err)
		}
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
	h.WritePlan(t, ctx, sessionID, "- [ ] wiring test plan")
}

// WritePlan gives the session the plan that checklist lines state. It changes
// the items there in place and adds or removes the rest.
func (h *Harness) WritePlan(t *testing.T, ctx context.Context, sessionID, content string) {
	t.Helper()
	plans := progresstest.Over(h.DB, progress.NewSQLStore(h.DB, store.NewSQL(h.DB)))
	current, err := plans.Snapshot(ctx, sessionID)
	testutil.FailErr(t, "read plan", err)
	desired := parseHarnessProgressLines(content)
	shared := min(len(current.Rows), len(desired))
	edit := progresstest.Edit{Add: desired[shared:]}
	for i, item := range desired[:shared] {
		edit.Update = append(edit.Update, progresstest.Change{ID: current.Rows[i].ID, Label: &item.Label, State: &item.State})
	}
	for _, row := range current.Rows[shared:] {
		edit.Remove = append(edit.Remove, row.ID)
	}
	_, err = plans.Apply(ctx, sessionID, edit, progresstest.Turn{})
	testutil.FailErr(t, "write plan", err)
}

// PlanCommand is the command that writes the plan which checklist lines state
// and acknowledges the results.
func (h *Harness) PlanCommand(t *testing.T, ctx context.Context, sessionID, content string, results ...string) map[string]any {
	t.Helper()
	current, err := progress.NewSQLStore(h.DB, store.NewSQL(h.DB)).Snapshot(ctx, sessionID)
	testutil.FailErr(t, "read plan", err)
	desired := parseHarnessProgressLines(content)
	shared := min(len(current.Rows), len(desired))
	quote := func(text string) string { return "'" + strings.ReplaceAll(text, "'", "''") + "'" }
	statements := []string{"BEGIN"}
	for i, item := range desired[:shared] {
		statements = append(statements, "UPDATE plan SET label = "+quote(item.Label)+", state = "+quote(item.State)+" WHERE id = "+current.Rows[i].ID[1:])
	}
	for _, row := range current.Rows[shared:] {
		statements = append(statements, "DELETE FROM plan WHERE id = "+row.ID[1:])
	}
	for _, item := range desired[shared:] {
		statements = append(statements, "INSERT INTO plan(label, state) VALUES ("+quote(item.Label)+", "+quote(item.State)+")")
	}
	for _, result := range results {
		statements = append(statements, "INSERT INTO result_acknowledgements(result_ref) VALUES ("+quote(result)+")")
	}
	return RowsCommand(strings.Join(append(statements, "COMMIT"), "; "))
}

// PlanItemDone is the statement that finishes plan item 1.
const PlanItemDone = "UPDATE plan SET state = 'done' WHERE id = 1"

// RowsCommand is the command that runs sql on the session's records. The SQL
// may hold no double quote.
func RowsCommand(sql string) map[string]any {
	return map[string]any{"command": `sqlite3 "$db/records.db" "` + sql + `"`}
}

// WaitForWorkers is the command that waits until none of the session's workers
// has work left.
func WaitForWorkers() map[string]any {
	return map[string]any{"command": `wait "$db/records.db" "SELECT 1 WHERE NOT EXISTS (SELECT 1 FROM workers WHERE state IN ('planned', 'waiting', 'working', 'asking'))"`}
}

func parseHarnessProgressLines(content string) []progresstest.Item {
	var out []progresstest.Item
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(line, "- [ ] "):
			out = append(out, progresstest.Item{State: "pending", Label: strings.TrimSpace(line[6:])})
		case strings.HasPrefix(line, "- [x] "), strings.HasPrefix(line, "- [X] "):
			out = append(out, progresstest.Item{State: "done", Label: strings.TrimSpace(line[6:])})
		case strings.HasPrefix(line, "- [~] "):
			out = append(out, progresstest.Item{State: "na", Label: strings.TrimSpace(line[6:])})
		case strings.HasPrefix(line, "- [>] "):
			out = append(out, progresstest.Item{State: "optional", Label: strings.TrimSpace(line[6:])})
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
