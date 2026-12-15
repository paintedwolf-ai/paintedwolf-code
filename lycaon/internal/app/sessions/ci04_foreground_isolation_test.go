package sessions

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/governance"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/policytest"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/repoinfo"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/history"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	sessionlimits "github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/policyindex"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/standingpatterns"
	anchortestsetup "github.com/lycaon/lycaon/internal/testsetup/anchor"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

type ci04PolicyRoots struct {
	roots   []projectroot.RootRef
	applies bool
}

func (r ci04PolicyRoots) Applies(context.Context, string, *api.Session) bool { return r.applies }
func (r ci04PolicyRoots) Roots(context.Context, *api.Session) ([]projectroot.RootRef, error) {
	return r.roots, nil
}

type ci04FakeTimer struct {
	deadline time.Time
	ch       chan time.Time
	fired    bool
}

type ci04FakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*ci04FakeTimer
	armed  chan struct{}
}

func newCI04FakeClock(start time.Time) *ci04FakeClock {
	return &ci04FakeClock{now: start, armed: make(chan struct{}, 64)}
}

func (c *ci04FakeClock) PhaseClock() observability.PhaseClock {
	return observability.PhaseClock{
		Now: func() time.Time {
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.now
		},
		After: func(d time.Duration) <-chan time.Time {
			c.mu.Lock()
			timer := &ci04FakeTimer{deadline: c.now.Add(d), ch: make(chan time.Time, 1)}
			if d <= 0 {
				timer.fired = true
				timer.ch <- c.now
			} else {
				c.timers = append(c.timers, timer)
			}
			c.mu.Unlock()
			select {
			case c.armed <- struct{}{}:
			default:
			}
			return timer.ch
		},
	}
}

func (c *ci04FakeClock) awaitPendingTimer(t *testing.T, minDuration time.Duration, minCount int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		now := c.now
		matched := 0
		for _, timer := range c.timers {
			if !timer.fired && !timer.deadline.Before(now.Add(minDuration)) {
				matched++
			}
		}
		c.mu.Unlock()
		if matched >= minCount {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d fake clock timers >= %s", minCount, minDuration)
}

func (c *ci04FakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	for _, timer := range c.timers {
		if !timer.fired && !timer.deadline.After(now) {
			timer.fired = true
			timer.ch <- now
		}
	}
	c.mu.Unlock()
}

func startCI04AnthropicBodyRecorder(t *testing.T, onRequest func(body string)) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var count atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		count.Add(1)
		if onRequest != nil {
			onRequest(string(raw))
		}
		if strings.Contains(r.Header.Get("Accept"), "text/event-stream") || strings.Contains(string(raw), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_ci04\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-4-7\",\"usage\":{\"input_tokens\":16,\"output_tokens\":2}}}\n\n")
			_, _ = io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"CI04 ok\"}}\n\n")
			_, _ = io.WriteString(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
			_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "msg_ci04", "type": "message", "role": "assistant", "model": "claude-opus-4-7",
			"content":     []map[string]any{{"type": "text", "text": "CI04 ok"}},
			"stop_reason": "end_turn",
			"usage":       map[string]any{"input_tokens": 16, "output_tokens": 4},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, &count
}

func buildScreenedAnthropicService(t *testing.T, baseURL string, files *credentialFiles) *llm.Service {
	t.Helper()
	t.Setenv("LYCAON_LLM_MOCK", "0")
	t.Setenv("LYCAON_LLM_MANUAL", "0")
	raw := anthropic.New("anthropic", baseURL+"/v1", "test-key", []modelinfo.Entry{{
		ID: "claude-opus-4-7", ContextLength: 200000, MaxTokens: 4096,
	}})
	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	testutil.FailErr(t, "build matcher", err)
	rt := &security.Runtime{CredentialFiles: files}
	_, err = rt.LoadMatcher(t.Context(), matcher)
	testutil.FailErr(t, "load matcher", err)
	screen := llm.NewModelSecretScreen(matcher, nil)
	screen.SetManagedSecretEvidence(func(ctx context.Context, projectID, rootSessionID string) ([]secretmatch.Remembered, error) {
		return rt.ModelScreeningValuesForWait(ctx, tools.CredentialWait{
			ProjectID: projectID, SessionID: rootSessionID, ObserveRootWait: llm.CredentialRootWaitRecorder(ctx),
		})
	})
	catalog, err := llm.NewProviderCatalogAt(filepath.Join(t.TempDir(), "providers.json"))
	testutil.FailErr(t, "open provider catalog", err)
	reg, err := llm.NewRegistry(t.Context(), catalog, nil, nil)
	testutil.FailErr(t, "build provider registry", err)
	reg.SetOutboundSecretScreen(screen)
	testutil.FailErr(t, "register anthropic provider", reg.Register(raw))
	policy := policytest.New(t, llm.ModelPolicy{
		Coordinator: llm.ModelRef{ProviderID: "anthropic", Model: "claude-opus-4-7"},
	})
	return &llm.Service{
		Registry: reg,
		Router:   llm.NewStaticModelRouter(policy),
	}
}

type ci04Hold struct {
	name    string
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	relOnce sync.Once
	done    chan error
}

func newCI04Hold(name string) *ci04Hold {
	return &ci04Hold{
		name:    name,
		entered: make(chan struct{}),
		release: make(chan struct{}),
		done:    make(chan error, 1),
	}
}

func (h *ci04Hold) block(ctx context.Context) error {
	h.once.Do(func() { close(h.entered) })
	select {
	case <-h.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *ci04Hold) releaseOnce() {
	h.relOnce.Do(func() { close(h.release) })
}

func TestCI04A8OptionalEnrichmentHoldsAndDisabledTrust(t *testing.T) {
	anchortestsetup.Install()
	repochangetest.Acquire(t)

	allOptionals := []string{
		"source_inventory_gen0",
		"trust_status_refresh",
		"global_policy_listing",
		"board_enrichment",
		"title_transport",
		"background_compaction",
		"summarization",
		"nativegen_screen_preparation",
	}
	disabledTrustOptionals := []string{
		"source_inventory_gen0",
		"trust_status_refresh",
		"title_transport",
		"background_compaction",
		"summarization",
		"nativegen_screen_preparation",
	}

	type testCase struct {
		name         string
		held         []string
		trustEnabled bool
	}
	var cases []testCase
	for _, opt := range allOptionals {
		cases = append(cases, testCase{name: "single_" + opt, held: []string{opt}, trustEnabled: true})
	}
	cases = append(cases,
		testCase{name: "all_optional_combined", held: allOptionals, trustEnabled: true},
		testCase{name: "all_optional_combined_disabled_trust", held: disabledTrustOptionals, trustEnabled: false},
	)

	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runCI04OptionalEnrichmentCase(t, pe, tc.name, tc.held, tc.trustEnabled)
		})
	}
}

type ci04HoldingCompactionStore struct {
	history.Compaction
	onPutView func(ctx context.Context) error
	puts      atomic.Int64
}

func (s *ci04HoldingCompactionStore) PutCompactionView(ctx context.Context, sessionID string, view store.CompactionView) error {
	if s.onPutView != nil {
		if err := s.onPutView(ctx); err != nil {
			return err
		}
	}
	if err := s.Compaction.PutCompactionView(ctx, sessionID, view); err != nil {
		return err
	}
	s.puts.Add(1)
	return nil
}

type ci04ProjectLookup struct {
	proj project.Project
}

func (l ci04ProjectLookup) Get(_ context.Context, id string) (*project.Project, error) {
	if id != l.proj.ID {
		return nil, os.ErrNotExist
	}
	p := l.proj
	return &p, nil
}

func (l ci04ProjectLookup) List(context.Context) ([]project.Project, error) {
	return []project.Project{l.proj}, nil
}

type ci04MaterializedRepoProvider struct{}

func (ci04MaterializedRepoProvider) Brief(context.Context, string) (*repoinfo.Brief, error) {
	return &repoinfo.Brief{Materialized: true, FileCount: 8, Languages: []string{"Go"}}, nil
}
func (ci04MaterializedRepoProvider) KnownEmpty(context.Context, string) (bool, error) {
	return false, nil
}
func (ci04MaterializedRepoProvider) Warm(string)                          {}
func (ci04MaterializedRepoProvider) Changed(context.Context, string)      {}
func (ci04MaterializedRepoProvider) SetOnSettled(func(projectDir string)) {}
func (ci04MaterializedRepoProvider) Wait(context.Context) error           { return nil }
func (ci04MaterializedRepoProvider) Epoch() uint64                        { return 1 }
func (ci04MaterializedRepoProvider) Busy() bool                           { return false }
func (ci04MaterializedRepoProvider) Stop()                                {}
func (ci04MaterializedRepoProvider) Close() error                         { return nil }

type ci04OptionalSharedServices struct {
	sess             *api.Session
	polSvc           *policyindex.Service
	catalog          *sourcecatalog.Catalog
	trustInv         *projectcontrib.Inventory
	boardBuilder     *board.SnapshotBuilder
	boardLoaderCalls *atomic.Int64
	boardCompleted   *atomic.Int64
	histSvc          *history.Service
	compStore        *ci04HoldingCompactionStore
}

func startCI04OptionalHolds(
	t *testing.T,
	held []string,
	root string,
	files *credentialFiles,
	shared ci04OptionalSharedServices,
) map[string]*ci04Hold {
	t.Helper()
	activeHolds := map[string]*ci04Hold{}
	for _, name := range held {
		h := newCI04Hold(name)
		activeHolds[name] = h
		t.Cleanup(h.releaseOnce)
	}

	titleSrv, _ := startUtilityRecorder(t, func() {
		if h := activeHolds["title_transport"]; h != nil {
			_ = h.block(t.Context())
		}
	})
	summSrv, _ := startUtilityRecorder(t, func() {
		if h := activeHolds["summarization"]; h != nil {
			_ = h.block(t.Context())
		}
	})
	titleProvider := buildScreenedAnthropicProvider(t, titleSrv.URL, files)
	summProvider := buildScreenedAnthropicProvider(t, summSrv.URL, files)
	sess := shared.sess

	if h := activeHolds["global_policy_listing"]; h != nil {
		shared.polSvc.SetIndexLister(func(ctx context.Context, _ string) ([]governance.ResolvedAgentsMD, error) {
			if err := h.block(ctx); err != nil {
				return nil, err
			}
			return []governance.ResolvedAgentsMD{{Path: "AGENTS.md"}, {Path: "sub/AGENTS.md"}}, nil
		})
		go func() {
			shared.polSvc.Warm(t.Context(), sess)
			h.done <- nil
		}()
	}
	if h := activeHolds["source_inventory_gen0"]; h != nil {
		releaseScopes := shared.catalog.SetScopes(ci01HoldingScopeProvider{onCatalog: func() { _ = h.block(t.Context()) }})
		t.Cleanup(func() { _ = releaseScopes(context.Background()) })
		go func() {
			_, err := shared.catalog.Snapshot(t.Context(), "proj-1", []sourcecatalog.Root{{ID: "r1", Path: root}})
			h.done <- err
		}()
	}
	if h := activeHolds["trust_status_refresh"]; h != nil {
		shared.trustInv.SetWalk(func(ctx context.Context, _ string) ([]governance.ResolvedAgentsMD, error) {
			if err := h.block(ctx); err != nil {
				return nil, err
			}
			return []governance.ResolvedAgentsMD{{Path: "AGENTS.md"}}, nil
		})
		go func() {
			_, err := shared.trustInv.ScanRecent(t.Context(), []string{root}, 5*time.Second)
			h.done <- err
		}()
	}
	if h := activeHolds["board_enrichment"]; h != nil {
		var doneOnce sync.Once
		shared.boardBuilder.StandingFlagsLoader = func(ctx context.Context, _ string, rules []standingpatterns.Pattern) []standingpatterns.FlagCount {
			shared.boardLoaderCalls.Add(1)
			err := h.block(ctx)
			if err == nil && ctx.Err() == nil {
				shared.boardCompleted.Add(1)
			}
			doneOnce.Do(func() { h.done <- err })
			if err != nil || len(rules) == 0 {
				return nil
			}
			return []standingpatterns.FlagCount{{Label: rules[0].Label, Count: 1}}
		}
		_, err := shared.boardBuilder.Build(t.Context(), "proj-1", root, sess.ID, api.BoardDetailLevelCompact, []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}})
		testutil.FailErr(t, "trigger real board enrichment warm", err)
	}
	if h := activeHolds["background_compaction"]; h != nil {
		shared.compStore.onPutView = func(ctx context.Context) error {
			return h.block(ctx)
		}
		shared.histSvc.Schedule(t.Context(), sess)
		go func() {
			shared.histSvc.Wait()
			h.done <- nil
		}()
	}
	startCI04OptionalUtilityHolds(t, activeHolds, sess, titleProvider, summProvider)

	for _, name := range held {
		h := activeHolds[name]
		select {
		case <-h.entered:
		case err := <-h.done:
			t.Fatalf("optional hold %s exited before entering hold (err=%v)", name, err)
		case <-time.After(15 * time.Second):
			t.Fatalf("optional hold %s did not enter hold within 15s", name)
		}
	}
	return activeHolds
}

func startCI04OptionalUtilityHolds(
	t *testing.T,
	activeHolds map[string]*ci04Hold,
	sess *api.Session,
	titleProvider, summProvider modelcall.Provider,
) {
	t.Helper()
	if h := activeHolds["title_transport"]; h != nil {
		go func() {
			utilCtx, utilID := observability.WithIndependentCall(t.Context(), observability.CallRoleUtility, "session_title", sess.ID)
			_, err := titleProvider.Complete(utilCtx, modelcall.CompletionRequest{
				Model:    "claude-opus-4-7",
				Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: sess.ID, RootSessionID: sess.ID, CallID: utilID.CallID, Purpose: "session_title"},
				Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Title"}},
			})
			h.done <- err
		}()
	}
	if h := activeHolds["summarization"]; h != nil {
		go func() {
			utilCtx, utilID := observability.WithIndependentCall(t.Context(), observability.CallRoleUtility, "summarization", sess.ID)
			_, err := summProvider.Complete(utilCtx, modelcall.CompletionRequest{
				Model:    "claude-opus-4-7",
				Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: sess.ID, RootSessionID: sess.ID, CallID: utilID.CallID, Purpose: "summarization"},
				Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Summarize"}},
			})
			h.done <- err
		}()
	}
	if h := activeHolds["nativegen_screen_preparation"]; h != nil {
		prepScreen := llm.NewModelSecretScreen(&secretmatch.Matcher{}, nil)
		prepScreen.SetManagedSecretEvidence(func(ctx context.Context, _, _ string) ([]secretmatch.Remembered, error) {
			if err := h.block(ctx); err != nil {
				return nil, err
			}
			return nil, nil
		})
		go func() {
			prepCtx, _ := observability.WithIndependentCall(t.Context(), observability.CallRoleBackground, "nativegen_prepare", sess.ID)
			_, err := prepScreen.ScreenPreparation(prepCtx, modelcall.CompletionRequest{
				Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: sess.ID},
				Messages: []api.Message{{Role: api.MessageRoleUser, Content: "warm"}},
			})
			h.done <- err
		}()
	}
}

func setupCI04OptionalSharedServices(
	t *testing.T,
	pe *prompts.FileTemplateEngine,
	root string,
	trustEnabled bool,
) ci04OptionalSharedServices {
	t.Helper()
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(filepath.Join(root, ".paintedwolf"), 0o700))
	testutil.FailErr(t, "write standing-patterns.yaml", os.WriteFile(
		filepath.Join(root, ".paintedwolf", "standing-patterns.yaml"),
		[]byte("patterns:\n  - id: ci04-flag\n    label: CI04 Flag\n    pattern: ROOT_POLICY_SENTINEL_CI04\n"),
		0o600,
	))

	sessionStore := storetest.New(t, "proj-1")
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, "proj-1")
	testutil.FailErr(t, "create optional-hold session", err)
	sess.WorkspacePath = root
	sess.WorkspaceRootID = "r1"
	sess.Posture = api.SessionPostureBuild
	oversized := strings.Repeat("build output line for background compaction\n", 1000)
	testutil.FailErr(t, "seed transcript for compaction", sessionStore.Transcript.AppendMessages(t.Context(), sess.ID,
		api.Message{ID: "seed-u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, Content: "run build"},
		api.Message{
			ID: "seed-t1", Role: api.MessageRoleTool, Origin: api.MessageOriginTool, Content: oversized,
			ToolResult: &api.ToolResult{Tool: "shell", ToolCallID: "seed-c1"},
		},
		api.Message{ID: "seed-a1", Role: api.MessageRoleAssistant, Content: "done"},
	))

	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	compStore := &ci04HoldingCompactionStore{Compaction: sessionStore.Compaction}
	workspace := sessionscope.New(sessionStore.Sessions)
	lim := sessionlimits.New(settings.DefaultSessionLimits(), workspace)
	histSvc := history.New(sessionStore.Sessions, sessionStore.Transcript, compStore, lifecycle.New(sessionStore.Sessions), workspace, lim, nil, func(context.Context, *api.Session) bool { return false })
	histSvc.SetDataDir(t.TempDir())
	histSvc.SetCompactor(compaction.NewSimpleCompactor(compaction.DefaultCompactionConfig(), nil))
	t.Cleanup(histSvc.Wait)

	polSvc := policyindex.New(nil, ci04PolicyRoots{
		roots:   []projectroot.RootRef{{ID: "r1", Label: "main", Path: root, IsPrimary: true}},
		applies: trustEnabled,
	})
	polSvc.SetRenderer(pe)
	t.Cleanup(polSvc.Close)

	catalog := sourcecatalog.New()
	t.Cleanup(func() { _ = catalog.Drain(context.Background()) })
	trustInv := projectcontrib.NewInventory()
	t.Cleanup(trustInv.Close)

	trustStore, err := settings.NewTrustSurfacesStoreAt(filepath.Join(t.TempDir(), "trust-surfaces.yaml"))
	testutil.FailErr(t, "NewTrustSurfacesStoreAt", err)
	proj := project.Project{
		ID:              "proj-1",
		Roots:           []project.Root{{Path: root}},
		RootsGeneration: 1,
	}
	if !trustEnabled {
		proj.TrustEnabled = map[string]bool{projectcontrib.SurfaceProjectSettings: false}
	}
	boardLoaderCalls := &atomic.Int64{}
	boardBuilder := &board.SnapshotBuilder{
		Repo: ci04MaterializedRepoProvider{},
		OverlayGate: &settings.ProjectSurfaceGate{
			Surface:  projectcontrib.SurfaceProjectSettings,
			Surfaces: trustStore,
			Projects: ci04ProjectLookup{proj: proj},
		},
		StandingFlagsLoader: func(_ context.Context, _ string, _ []standingpatterns.Pattern) []standingpatterns.FlagCount {
			boardLoaderCalls.Add(1)
			return nil
		},
	}

	return ci04OptionalSharedServices{
		sess:             sess,
		polSvc:           polSvc,
		catalog:          catalog,
		trustInv:         trustInv,
		boardBuilder:     boardBuilder,
		boardLoaderCalls: boardLoaderCalls,
		boardCompleted:   &atomic.Int64{},
		histSvc:          histSvc,
		compStore:        compStore,
	}
}

func runCI04OptionalEnrichmentCase(t *testing.T, pe *prompts.FileTemplateEngine, name string, held []string, trustEnabled bool) {
	t.Helper()
	files := credentialFilesFixture(t)
	root := gitrepo.CanonicalDir(attachCredentialRoot(t, files))
	buildEightDirFixture(t, root)
	testutil.FailErr(t, "write root AGENTS.md", os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("ROOT_POLICY_SENTINEL_CI04\n"), 0o600))
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(filepath.Join(root, "sub"), 0o700))
	testutil.FailErr(t, "write sub AGENTS.md", os.WriteFile(filepath.Join(root, "sub", "AGENTS.md"), []byte("SUB_POLICY_SENTINEL_CI04\n"), 0o600))
	files.startCredentialIndex()
	defer func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) }()

	_, warmErr := (&security.Runtime{CredentialFiles: files}).ModelScreeningValuesForWait(t.Context(), tools.CredentialWait{ProjectID: "proj-1", SessionID: "sess-warm"})
	testutil.FailErr(t, "warm credential index", warmErr)

	var capturedBodyMu sync.Mutex
	capturedBody := ""
	coordReached := make(chan struct{})
	var coordReachedOnce sync.Once
	coordSrv, coordCount := startCI04AnthropicBodyRecorder(t, func(body string) {
		capturedBodyMu.Lock()
		capturedBody = body
		capturedBodyMu.Unlock()
		coordReachedOnce.Do(func() { close(coordReached) })
	})
	coordSvc := buildScreenedAnthropicService(t, coordSrv.URL, files)

	shared := setupCI04OptionalSharedServices(t, pe, root, trustEnabled)
	activeHolds := startCI04OptionalHolds(t, held, root, files, shared)
	sess := shared.sess
	roots := []projectroot.RootRef{{ID: "r1", Label: "main", Path: root, IsPrimary: true}}

	turnHistory := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, Content: "edit sub/file.go"},
		{
			ID: "t1", Role: api.MessageRoleTool, Origin: api.MessageOriginTool,
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{{ProjectID: "proj-1", RootID: "r1", Path: "sub/file.go", EntryKind: api.NavigationEntryKindFile}}},
			ToolResult:    &api.ToolResult{Tool: "read", ToolCallID: "c1", Invocation: &api.InvocationReceipt{Tool: "read", ToolCallID: "c1"}},
		},
	}

	deps := promptloop.PromptLoopDeps{
		Context: promptloop.ContextDeps{
			Tools:  toolstest.NewRegistry(),
			Limits: func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
			ResolveEffectiveMode: func(_ context.Context, id string) (store.RootAuthority, error) {
				return store.RootAuthority{RootSessionID: id, Mode: api.SessionModeAgent, Started: true}, nil
			},
			BuildMessages: func(ctx context.Context, s *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				_ = shared.catalog.Current(ctx, "proj-1", []sourcecatalog.Root{{ID: "r1", Path: root}})
				_, _, _ = shared.trustInv.PublishedSnapshot(ctx, []string{root})
				if _, err := shared.boardBuilder.Build(ctx, "proj-1", root, s.ID, api.BoardDetailLevelCompact, roots); err != nil {
					return nil, err
				}
				_, _ = shared.polSvc.Index(ctx, s)
				delivery, err := shared.polSvc.ResolveCurrent(ctx, s, h)
				if err != nil {
					return nil, err
				}
				out := make([]api.Message, 0, len(delivery.Messages)+len(h))
				out = append(out, delivery.Messages...)
				out = append(out, h...)
				return out, nil
			},
			PrepareAgentPolicy: func(ctx context.Context, s *api.Session, msgs []api.Message) (tools.AgentPolicyBinding, error) {
				return shared.polSvc.PrepareBinding(ctx, s, msgs)
			},
		},
		Model: promptloop.ModelDeps{
			LLMService: coordSvc,
			FitRequest: func(ctx context.Context, s *api.Session, h []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
				return shared.histSvc.FitRequest(ctx, s, h, req, ci01BudgetFunc(func(_ context.Context, _ string, _ modelcall.CompletionRequest) modelcall.RequestBudget {
					return modelcall.RequestBudget{Window: 200000, Input: 256, Output: 1024, Headroom: 512}
				}), nil)
			},
		},
		Projection: promptloop.ProjectionDeps{
			AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
			UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
		},
	}

	_, runErr := promptloop.NewPromptLoop(deps).Run(t.Context(), promptloop.PromptRunInput{
		SessionID: sess.ID, Session: sess, TurnID: "turn-" + name, AttemptID: "att-" + name,
		History:   turnHistory,
		ProfileID: "explore_readonly",
		ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
	})
	testutil.FailErr(t, "coordinator turn while optional holds active", runErr)
	testutil.AwaitClosed(t, "coordinator reached recording provider before optional release", coordReached)
	if got := coordCount.Load(); got != 1 {
		t.Fatalf("recording provider count = %d, want 1", got)
	}
	capturedBodyMu.Lock()
	body := capturedBody
	capturedBodyMu.Unlock()
	if trustEnabled {
		if !strings.Contains(body, "ROOT_POLICY_SENTINEL_CI04") || !strings.Contains(body, "SUB_POLICY_SENTINEL_CI04") {
			t.Fatalf("mandatory scoped policies missing from serialized provider body")
		}
	} else if strings.Contains(body, "ROOT_POLICY_SENTINEL_CI04") || strings.Contains(body, "SUB_POLICY_SENTINEL_CI04") {
		t.Fatalf("disabled project trust leaked project policies into serialized provider body")
	}

	// Verify every optional operation remained held through the coordinator write.
	for _, holdName := range held {
		select {
		case err := <-activeHolds[holdName].done:
			t.Fatalf("optional hold %s completed before release (err=%v)", holdName, err)
		default:
		}
	}
	if activeHolds["board_enrichment"] != nil && shared.boardCompleted.Load() != 0 {
		t.Fatalf("board_enrichment completed before release: %d", shared.boardCompleted.Load())
	}
	if activeHolds["background_compaction"] != nil && shared.compStore.puts.Load() != 0 {
		t.Fatalf("background_compaction persisted before release: %d", shared.compStore.puts.Load())
	}
	if !trustEnabled && shared.boardLoaderCalls.Load() != 0 {
		t.Fatalf("disabled-trust run invoked protected board StandingFlagsLoader %d times, want 0", shared.boardLoaderCalls.Load())
	}

	for _, holdName := range held {
		activeHolds[holdName].releaseOnce()
	}
	for _, holdName := range held {
		select {
		case err := <-activeHolds[holdName].done:
			testutil.FailErr(t, "optional hold "+holdName+" completion", err)
		case <-time.After(10 * time.Second):
			t.Fatalf("optional hold %s did not drain after release", holdName)
		}
	}
	if activeHolds["board_enrichment"] != nil && shared.boardCompleted.Load() < 1 {
		t.Fatal("real board_enrichment warm did not complete after release")
	}
	if activeHolds["background_compaction"] != nil && shared.compStore.puts.Load() < 1 {
		t.Fatal("real background_compaction did not persist compaction view after release")
	}
}

type ci04WaitEnteredEvent struct {
	rootID      string
	callID      string
	waitMode    string
	joinedJobID string
	owner       credentialJobOwner
}

func buildCI04RequiredChildDeps(
	name string,
	polSvc *policyindex.Service,
	coordSvc *llm.Service,
	hold *ci04Hold,
	holdEnabled *atomic.Bool,
) promptloop.PromptLoopDeps {
	histSvc := history.New(nil, nil, nil, nil, nil, nil, nil, nil)
	return promptloop.PromptLoopDeps{
		Context: promptloop.ContextDeps{
			Tools:  toolstest.NewRegistry(),
			Limits: func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
			ResolveEffectiveMode: func(_ context.Context, id string) (store.RootAuthority, error) {
				return store.RootAuthority{RootSessionID: id, Mode: api.SessionModeAgent, Started: true}, nil
			},
			BuildMessages: func(ctx context.Context, _ *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				if name == "history_read" && holdEnabled.Load() {
					readCtx, readSpan := observability.BeginBlockingPhase(ctx, "history_read", nil)
					err := hold.block(readCtx)
					readSpan.End(err)
					if err != nil {
						return nil, err
					}
				}
				return h, nil
			},
			PrepareAgentPolicy: func(ctx context.Context, s *api.Session, msgs []api.Message) (tools.AgentPolicyBinding, error) {
				if name == "scoped_policy" && holdEnabled.Load() {
					if err := hold.block(ctx); err != nil {
						return nil, err
					}
				}
				return polSvc.PrepareBinding(ctx, s, msgs)
			},
		},
		Model: promptloop.ModelDeps{
			LLMService: coordSvc,
			FitRequest: func(ctx context.Context, s *api.Session, h []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
				return histSvc.FitRequest(ctx, s, h, req, ci01BudgetFunc(func(bctx context.Context, _ string, _ modelcall.CompletionRequest) modelcall.RequestBudget {
					if name == "budget_calculation" && holdEnabled.Load() {
						if err := hold.block(bctx); err != nil {
							return modelcall.RequestBudget{Err: err}
						}
					}
					return modelcall.RequestBudget{Window: 200000, Input: 128, Output: 1024, Headroom: 512}
				}), nil)
			},
		},
		Projection: promptloop.ProjectionDeps{
			AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
			UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
		},
	}
}

func TestCI04A8A9RequiredChildrenHoldsStallAndCleanRetry(t *testing.T) {
	repochangetest.Acquire(t)

	requiredCases := []struct {
		name      string
		wantPhase string
	}{
		{name: "history_read", wantPhase: "history_read"},
		{name: "budget_calculation", wantPhase: "history_budget_measure"},
		{name: "scoped_policy", wantPhase: "policy_binding"},
		{name: "foreground_screen_with_basis", wantPhase: "credential_wait"},
	}

	for _, tc := range requiredCases {
		t.Run(tc.name, func(t *testing.T) {
			runCI04RequiredChildCase(t, tc.name, tc.wantPhase)
		})
	}
}

func runCI04RequiredChildCase(t *testing.T, name, wantPhase string) {
	t.Helper()
	logs := captureRedactedLogs(t)
	files := credentialFilesFixture(t)
	root := gitrepo.CanonicalDir(attachCredentialRoot(t, files))
	buildEightDirFixture(t, root)

	hold := newCI04Hold(name)
	var holdEnabled atomic.Bool
	holdEnabled.Store(true)

	waitEnteredCh := make(chan ci04WaitEnteredEvent, 4)
	if name == "foreground_screen_with_basis" {
		files.index.onScan = func(_, _ string) {
			if holdEnabled.Load() {
				_ = hold.block(t.Context())
			}
		}
		files.index.onWaitEntered = func(rootID, callID, waitMode, joinedJobID string, owner credentialJobOwner) {
			select {
			case waitEnteredCh <- ci04WaitEnteredEvent{rootID: rootID, callID: callID, waitMode: waitMode, joinedJobID: joinedJobID, owner: owner}:
			default:
			}
		}
		files.startCredentialIndex()
		defer func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) }()
		defer hold.releaseOnce()
	} else {
		files.startCredentialIndex()
		defer func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) }()
		defer hold.releaseOnce()
		_, warmErr := (&security.Runtime{CredentialFiles: files}).ModelScreeningValuesForWait(t.Context(), tools.CredentialWait{ProjectID: "proj-1", SessionID: "sess-warm-" + name})
		testutil.FailErr(t, "warm credential index", warmErr)
	}

	coordSrv, coordCount := startCI04AnthropicBodyRecorder(t, nil)
	coordSvc := buildScreenedAnthropicService(t, coordSrv.URL, files)
	sess := &api.Session{ID: "sess-req-" + name, ProjectID: "proj-1", WorkspacePath: root, WorkspaceRootID: "r1", Posture: api.SessionPostureBuild}
	polSvc := policyindex.New(nil, ci04PolicyRoots{roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}}, applies: true})
	defer polSvc.Close()

	deps := buildCI04RequiredChildDeps(name, polSvc, coordSvc, hold, &holdEnabled)
	fakeClock := newCI04FakeClock(time.Date(2026, 12, 14, 13, 0, 0, 0, time.UTC))
	deps.Model.PrepClock = fakeClock.PhaseClock()
	stalledCh := make(chan observability.PrepStallSnapshot, 2)
	runCtx := observability.WithPrepStallObserver(t.Context(), func(snap observability.PrepStallSnapshot) { stalledCh <- snap })

	turnDone := make(chan error, 1)
	go func() {
		_, err := promptloop.NewPromptLoop(deps).Run(runCtx, promptloop.PromptRunInput{
			SessionID: sess.ID, Session: sess, TurnID: "turn-req-" + name, AttemptID: "att-req-1",
			History:   []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Check required hold"}},
			ProfileID: "explore_readonly",
			ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
		})
		turnDone <- err
	}()

	testutil.AwaitClosed(t, "required child hold entered: "+name, hold.entered)
	var credWaitEv ci04WaitEnteredEvent
	if name == "foreground_screen_with_basis" {
		select {
		case credWaitEv = <-waitEnteredCh:
		case <-time.After(5 * time.Second):
			t.Fatal("foreground coordinator did not enter credential_wait via causal barrier")
		}
		if credWaitEv.joinedJobID == "" || credWaitEv.owner.jobSeq == 0 || credWaitEv.callID == "" {
			t.Fatalf("credential_wait causal barrier missing identity/job metadata: %+v", credWaitEv)
		}
	}
	fakeClock.awaitPendingTimer(t, observability.PrepStallThreshold, 1)
	if got := coordCount.Load(); got != 0 {
		t.Fatalf("required child %s dispatched %d writes before release, want 0", name, got)
	}

	fakeClock.advance(5 * time.Second)
	if got := coordCount.Load(); got != 0 {
		t.Fatalf("required child %s dispatched at 5s", name)
	}

	fakeClock.advance(25 * time.Second)
	var snap observability.PrepStallSnapshot
	select {
	case snap = <-stalledCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("required child %s did not surface stalled phase at 30s (logs=%d)", name, len(logs.records(t)))
	}
	if snap.Phase != wantPhase || snap.Cancel == nil {
		t.Fatalf("required child %s stalled snapshot = %+v, want phase %q", name, snap, wantPhase)
	}
	if name == "foreground_screen_with_basis" {
		if snap.JoinedJobID != credWaitEv.joinedJobID || snap.OwnerJobSeq != credWaitEv.owner.jobSeq || snap.OwnerCallID != credWaitEv.owner.callID || snap.OwnerRole != credWaitEv.owner.role {
			t.Fatalf("credential_wait stalled snapshot = %+v, want joined=%q owner=%+v", snap, credWaitEv.joinedJobID, credWaitEv.owner)
		}
	}
	if got := coordCount.Load(); got != 0 {
		t.Fatalf("required child %s dispatched at 30s", name)
	}

	fakeClock.advance(60 * time.Second)
	var firstErr error
	select {
	case firstErr = <-turnDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("required child %s did not cancel at 90s", name)
	}
	stalledErr, ok := observability.AsLocalPreparationStalled(firstErr)
	if !ok || !stalledErr.Retryable() || strings.Contains(strings.ToLower(firstErr.Error()), "anthropic") {
		t.Fatalf("required child %s err = %v, want retryable LocalPreparationStalledError without provider label", name, firstErr)
	}
	if got := coordCount.Load(); got != 0 {
		t.Fatalf("required child %s called provider after cancellation: %d writes", name, got)
	}

	holdEnabled.Store(false)
	hold.releaseOnce()
	deps.Model.PrepClock = observability.PhaseClock{}
	_, retryErr := promptloop.NewPromptLoop(deps).Run(t.Context(), promptloop.PromptRunInput{
		SessionID: sess.ID, Session: sess, TurnID: "turn-req-" + name, AttemptID: "att-req-2",
		History:   []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Check required hold"}},
		ProfileID: "explore_readonly",
		ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
	})
	testutil.FailErr(t, "clean retry after restoration", retryErr)
	if got := coordCount.Load(); got != 1 {
		t.Fatalf("after clean retry, provider writes = %d, want 1", got)
	}
	var sawStalled bool
	for _, rec := range logs.records(t) {
		if rec["msg"] == "host phase" && rec["phase"] == wantPhase && rec["state"] == string(observability.PhaseStateStalled) {
			sawStalled = true
		}
	}
	if !sawStalled {
		t.Fatalf("missing structured stalled log for required child %s", wantPhase)
	}
}

func TestCI04A10WarmReuseAndLeakageRejection(t *testing.T) {
	repochangetest.Acquire(t)
	logs := captureRedactedLogs(t)
	files := credentialFilesFixture(t)
	root := gitrepo.CanonicalDir(attachCredentialRoot(t, files))
	buildEightDirFixture(t, root)
	files.startCredentialIndex()
	defer func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) }()

	var scanCalls atomic.Int64
	files.index.onScan = func(_, _ string) {
		scanCalls.Add(1)
	}

	coordSrv, coordCount := startCI04AnthropicBodyRecorder(t, nil)
	utilSrv, utilCount := startUtilityRecorder(t, nil)
	coordProvider := buildScreenedAnthropicProvider(t, coordSrv.URL, files)
	utilProvider := buildScreenedAnthropicProvider(t, utilSrv.URL, files)

	sess := &api.Session{ID: "sess-a10", ProjectID: "proj-1", WorkspacePath: root, WorkspaceRootID: "r1", Posture: api.SessionPostureBuild}
	histSvc := history.New(nil, nil, nil, nil, nil, nil, nil, nil)
	reg := toolstest.NewRegistry()
	deps := promptloop.PromptLoopDeps{
		Context: promptloop.ContextDeps{
			Tools:  reg,
			Limits: func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
			ResolveEffectiveMode: func(_ context.Context, id string) (store.RootAuthority, error) {
				return store.RootAuthority{RootSessionID: id, Mode: api.SessionModeAgent, Started: true}, nil
			},
			BuildMessages: func(_ context.Context, _ *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return h, nil
			},
		},
		Model: promptloop.ModelDeps{
			LLM: &ci01RoutingClient{provider: coordProvider, model: "claude-opus-4-7"},
			FitRequest: func(ctx context.Context, s *api.Session, h []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
				return histSvc.FitRequest(ctx, s, h, req, ci01BudgetFunc(func(_ context.Context, _ string, _ modelcall.CompletionRequest) modelcall.RequestBudget {
					return modelcall.RequestBudget{Window: 200000, Input: 128, Output: 1024, Headroom: 512}
				}), nil)
			},
		},
		Projection: promptloop.ProjectionDeps{
			AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
			UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
		},
	}

	// First turn warms the credential index.
	_, err := promptloop.NewPromptLoop(deps).Run(t.Context(), promptloop.PromptRunInput{
		SessionID: sess.ID, Session: sess, TurnID: "turn-a10-1", AttemptID: "att-1",
		History:   []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "First warm turn"}},
		ProfileID: "explore_readonly",
		ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
	})
	testutil.FailErr(t, "first turn", err)
	afterFirst := scanCalls.Load()

	// Warm second turn + independent utility call on unchanged root must add ZERO discovery walks.
	_, err = promptloop.NewPromptLoop(deps).Run(t.Context(), promptloop.PromptRunInput{
		SessionID: sess.ID, Session: sess, TurnID: "turn-a10-2", AttemptID: "att-2",
		History:   []api.Message{{ID: "u2", Role: api.MessageRoleUser, Content: "Second warm turn"}},
		ProfileID: "explore_readonly",
		ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
	})
	testutil.FailErr(t, "second warm turn", err)

	utilCtx, utilID := observability.WithIndependentCall(t.Context(), observability.CallRoleUtility, "session_title", sess.ID)
	_, err = utilProvider.Complete(utilCtx, modelcall.CompletionRequest{
		Model:    "claude-opus-4-7",
		Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: sess.ID, RootSessionID: sess.ID, CallID: utilID.CallID, Purpose: "session_title"},
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Title"}},
	})
	testutil.FailErr(t, "warm utility title", err)

	if got := scanCalls.Load(); got != afterFirst {
		t.Fatalf("warm unchanged root added discovery walks: before=%d after=%d", afterFirst, got)
	}
	if coordCount.Load() != 2 || utilCount.Load() != 1 {
		t.Fatalf("unexpected recorder counts: coord=%d util=%d", coordCount.Load(), utilCount.Load())
	}

	// Verify zero synthetic secret leakage or raw host paths in structured logs.
	for _, rec := range logs.records(t) {
		raw, _ := json.Marshal(rec)
		s := string(raw)
		if strings.Contains(s, "synthetic-value-a-9901") || strings.Contains(s, root) {
			t.Fatalf("log leaked synthetic secret or raw host path: %s", s)
		}
	}
}

func TestCI04A9SnapshotCancelPreventsDispatchOnDelayedSuccessAndIgnoresStaleCallback(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	root := gitrepo.CanonicalDir(attachCredentialRoot(t, files))
	buildEightDirFixture(t, root)
	files.startCredentialIndex()
	defer func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) }()
	_, warmErr := (&security.Runtime{CredentialFiles: files}).ModelScreeningValuesForWait(t.Context(), tools.CredentialWait{ProjectID: "proj-1", SessionID: "sess-warm-snapcancel"})
	testutil.FailErr(t, "warm credential index", warmErr)

	coordSrv, coordCount := startCI04AnthropicBodyRecorder(t, nil)
	coordProvider := buildScreenedAnthropicProvider(t, coordSrv.URL, files)
	sess := &api.Session{ID: "sess-snap-cancel", ProjectID: "proj-1", WorkspacePath: root, WorkspaceRootID: "r1", Posture: api.SessionPostureBuild}
	histSvc := history.New(nil, nil, nil, nil, nil, nil, nil, nil)
	reg := toolstest.NewRegistry()

	hold := newCI04Hold("delayed_success_after_cancel")
	defer hold.releaseOnce()
	var returnNilOnCancel atomic.Bool
	returnNilOnCancel.Store(true)

	deps := promptloop.PromptLoopDeps{
		Context: promptloop.ContextDeps{
			Tools:  reg,
			Limits: func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
			ResolveEffectiveMode: func(_ context.Context, id string) (store.RootAuthority, error) {
				return store.RootAuthority{RootSessionID: id, Mode: api.SessionModeAgent, Started: true}, nil
			},
			BuildMessages: func(ctx context.Context, _ *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				if returnNilOnCancel.Load() {
					// Simulate a dependency that ignores ctx.Done and returns nil after Snapshot.Cancel.
					_ = hold.block(context.Background())
				}
				return h, nil
			},
		},
		Model: promptloop.ModelDeps{
			LLM: &ci01RoutingClient{provider: coordProvider, model: "claude-opus-4-7"},
			FitRequest: func(ctx context.Context, s *api.Session, h []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
				return histSvc.FitRequest(ctx, s, h, req, ci01BudgetFunc(func(_ context.Context, _ string, _ modelcall.CompletionRequest) modelcall.RequestBudget {
					return modelcall.RequestBudget{Window: 200000, Input: 128, Output: 1024, Headroom: 512}
				}), nil)
			},
		},
		Projection: promptloop.ProjectionDeps{
			AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
			UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
		},
	}

	fakeClock := newCI04FakeClock(time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC))
	deps.Model.PrepClock = fakeClock.PhaseClock()
	stalledCh := make(chan observability.PrepStallSnapshot, 2)
	runCtx := observability.WithPrepStallObserver(t.Context(), func(snap observability.PrepStallSnapshot) {
		stalledCh <- snap
	})

	turnDone := make(chan error, 1)
	go func() {
		_, err := promptloop.NewPromptLoop(deps).Run(runCtx, promptloop.PromptRunInput{
			SessionID: sess.ID, Session: sess, TurnID: "turn-snap-cancel", AttemptID: "att-1",
			History:   []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Cancel via snapshot"}},
			ProfileID: "explore_readonly",
			ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
		})
		turnDone <- err
	}()

	testutil.AwaitClosed(t, "delayed_success hold entered", hold.entered)
	fakeClock.advance(30 * time.Second)
	var snap observability.PrepStallSnapshot
	select {
	case snap = <-stalledCh:
	case <-time.After(3 * time.Second):
		t.Fatal("expected stalled snapshot at 30s")
	}

	// Cancel via Snapshot.Cancel, then let BuildMessages return nil (delayed success).
	snap.Cancel()
	hold.releaseOnce()

	var err error
	select {
	case err = <-turnDone:
	case <-time.After(3 * time.Second):
		t.Fatal("turn did not return after Snapshot.Cancel")
	}
	if err == nil {
		t.Fatal("delayed success after Snapshot.Cancel unexpectedly succeeded")
	}
	if got := coordCount.Load(); got != 0 {
		t.Fatalf("delayed success after Snapshot.Cancel produced %d provider writes, want 0", got)
	}

	// Stale Snapshot.Cancel invoked after completion must be a harmless no-op on subsequent turn.
	returnNilOnCancel.Store(false)
	deps.Model.PrepClock = observability.PhaseClock{}
	snap.Cancel()
	_, retryErr := promptloop.NewPromptLoop(deps).Run(t.Context(), promptloop.PromptRunInput{
		SessionID: sess.ID, Session: sess, TurnID: "turn-snap-cancel", AttemptID: "att-2",
		History:   []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Clean retry"}},
		ProfileID: "explore_readonly",
		ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
	})
	testutil.FailErr(t, "clean retry after stale cancel", retryErr)
	if got := coordCount.Load(); got != 1 {
		t.Fatalf("clean retry provider writes = %d, want 1", got)
	}
}

func setupCI04JoinedProgressBatches(t *testing.T, root string) {
	t.Helper()
	buildEightDirFixture(t, root)
	// Add 7 nonempty batch directories so the real anchored streaming scanner
	// completes successive real batches and fires production reportWorkUnit calls.
	for i := 0; i < 7; i++ {
		dir := filepath.Join(root, fmt.Sprintf("real-batch-%d", i))
		testutil.FailErr(t, "mkdir batch dir", os.MkdirAll(dir, 0o755))
		testutil.FailErr(t, "write batch file", os.WriteFile(filepath.Join(dir, "note.txt"), []byte("ok\n"), 0o644))
	}
}

func awaitCI04StalledClearedOnCredentialWait(t *testing.T, pub *events.Publisher, sessionID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		snap := pub.SessionActivities(sessionID)
		if len(snap) == 1 && !snap[0].Stalled && snap[0].LocalPhase == api.ActivityLocalPhaseCredentialWait {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("real scan batch did not clear stalled flag on active lease: %+v", snap)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func assertCI04JoinedWaitAndUnrelatedStall(
	t *testing.T,
	files *credentialFiles,
	waitEnteredCh <-chan ci04WaitEnteredEvent,
	fakeClock *ci04FakeClock,
	stalledCh <-chan observability.PrepStallSnapshot,
) (ci04WaitEnteredEvent, *credentialRoot) {
	t.Helper()
	var waitEv ci04WaitEnteredEvent
	select {
	case waitEv = <-waitEnteredCh:
	case <-time.After(5 * time.Second):
		t.Fatal("foreground coordinator did not join background credential_wait via causal barrier")
	}
	if waitEv.waitMode != "waiter" || waitEv.owner.role != string(observability.CallRoleBackground) || waitEv.joinedJobID == "" || waitEv.owner.jobSeq == 0 {
		t.Fatalf("unexpected background join metadata: %+v", waitEv)
	}
	fakeClock.awaitPendingTimer(t, observability.PrepStallThreshold, 1)
	rootEntry := findCI04CredentialRoot(t, files, waitEv.rootID)
	rootEntry.notifyWorkUnit(waitEv.owner.jobSeq+99, 1)
	fakeClock.advance(30 * time.Second)
	var firstSnap observability.PrepStallSnapshot
	select {
	case firstSnap = <-stalledCh:
	case <-time.After(3 * time.Second):
		t.Fatal("expected stalled snapshot at 30s despite unrelated jobSeq progress")
	}
	if firstSnap.Phase != "credential_wait" || firstSnap.JoinedJobID != waitEv.joinedJobID || firstSnap.OwnerJobSeq != waitEv.owner.jobSeq || firstSnap.OwnerRole != string(observability.CallRoleBackground) || firstSnap.Cancel == nil {
		t.Fatalf("stalled snapshot = %+v, want credential_wait joined=%q owner=%+v", firstSnap, waitEv.joinedJobID, waitEv.owner)
	}
	return waitEv, rootEntry
}

func TestCI04JoinedCredentialProgressBeyond90sAndBackgroundOwner(t *testing.T) {
	repochangetest.Acquire(t)

	files := credentialFilesFixture(t)
	root := gitrepo.CanonicalDir(attachCredentialRoot(t, files))
	setupCI04JoinedProgressBatches(t, root)

	bgHold := newCI04Hold("bg_credential_scan")
	var holdEnabled atomic.Bool
	holdEnabled.Store(true)
	type workUnitEvent struct {
		joinedJobID string
		cumulative  uint64
	}
	workCh := make(chan workUnitEvent, 32)
	stepGate := make(chan struct{})
	cleanupCh := make(chan struct{})
	var closeStepGateOnce sync.Once
	releaseAllWork := func() {
		closeStepGateOnce.Do(func() {
			holdEnabled.Store(false)
			bgHold.releaseOnce()
			close(cleanupCh)
			close(stepGate)
		})
	}
	waitEnteredCh := make(chan ci04WaitEnteredEvent, 4)

	files.index.onScan = func(_, _ string) {
		if holdEnabled.Load() {
			_ = bgHold.block(t.Context())
		}
	}
	files.index.onWorkUnit = func(_, _, joinedJobID string, cumulative uint64) {
		select {
		case <-cleanupCh:
			return
		case <-t.Context().Done():
			return
		case workCh <- workUnitEvent{joinedJobID: joinedJobID, cumulative: cumulative}:
		}
		select {
		case <-stepGate:
		case <-cleanupCh:
		case <-t.Context().Done():
		}
	}
	files.index.onWaitEntered = func(rootID, callID, waitMode, joinedJobID string, owner credentialJobOwner) {
		select {
		case waitEnteredCh <- ci04WaitEnteredEvent{rootID: rootID, callID: callID, waitMode: waitMode, joinedJobID: joinedJobID, owner: owner}:
		default:
		}
	}
	files.startCredentialIndex()
	t.Cleanup(func() {
		// Release both scan and batch holds before bounded index shutdown so
		// an early assertion failure can never hang closeCredentialIndex.
		releaseAllWork()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		testutil.FailErr(t, "close index", files.closeCredentialIndex(ctx))
	})

	files.Start("proj-1")
	testutil.AwaitClosed(t, "background credential scan entered", bgHold.entered)

	coordSrv, coordCount := startCI04AnthropicBodyRecorder(t, nil)
	coordSvc := buildScreenedAnthropicService(t, coordSrv.URL, files)
	sess := &api.Session{ID: "sess-bg-join", ProjectID: "proj-1", WorkspacePath: root, WorkspaceRootID: "r1", Posture: api.SessionPostureBuild}
	polSvc := policyindex.New(nil, ci04PolicyRoots{roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}}, applies: true})
	defer polSvc.Close()
	pub := &events.Publisher{}
	deps := buildCI04RequiredChildDeps("bg_join", polSvc, coordSvc, bgHold, &holdEnabled)
	deps.Projection.Events = pub
	fakeClock := newCI04FakeClock(time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC))
	deps.Model.PrepClock = fakeClock.PhaseClock()
	stalledCh := make(chan observability.PrepStallSnapshot, 4)
	runCtx := observability.WithPrepStallObserver(t.Context(), func(snap observability.PrepStallSnapshot) { stalledCh <- snap })

	turnDone := make(chan error, 1)
	go func() {
		_, err := promptloop.NewPromptLoop(deps).Run(runCtx, promptloop.PromptRunInput{
			SessionID: sess.ID, Session: sess, TurnID: "turn-bg-join", AttemptID: "att-1",
			History:   []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Join background scan"}},
			ProfileID: "explore_readonly",
			ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
		})
		turnDone <- err
	}()

	waitEv, rootEntry := assertCI04JoinedWaitAndUnrelatedStall(t, files, waitEnteredCh, fakeClock, stalledCh)

	// Release initial scan hold so the real background scanner processes
	// successive nonempty directory batches and fires production reportWorkUnit
	// calls naturally (zero manual counter mutation!).
	holdEnabled.Store(false)
	bgHold.releaseOnce()

	var lastCumulative uint64
	for step := 0; step < 6; step++ {
		var ev workUnitEvent
		select {
		case ev = <-workCh:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for real production work unit batch %d", step+1)
		}
		if ev.joinedJobID != waitEv.joinedJobID || ev.cumulative <= lastCumulative {
			t.Fatalf("unexpected real work unit at step %d: %+v (prev=%d wantJob=%q)", step+1, ev, lastCumulative, waitEv.joinedJobID)
		}
		lastCumulative = ev.cumulative
		if step == 0 {
			awaitCI04StalledClearedOnCredentialWait(t, pub, sess.ID)
		}
		fakeClock.awaitPendingTimer(t, observability.PrepStallThreshold, 1)
		fakeClock.advance(20 * time.Second)
		select {
		case err := <-turnDone:
			t.Fatalf("progressing joined scan canceled prematurely at real batch %d: %v", step+1, err)
		default:
		}
		if step < 5 {
			select {
			case stepGate <- struct{}{}:
			case <-cleanupCh:
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out releasing stepGate after real batch %d", step+1)
			}
		}
	}
	if got := coordCount.Load(); got != 0 {
		t.Fatalf("dispatched %d provider writes while credential scan still held, want 0", got)
	}

	assertCI04DuplicateStallCancelAndRetry(t, rootEntry, waitEv, lastCumulative, fakeClock, stalledCh, turnDone, coordCount, releaseAllWork, deps, sess)
}

func assertCI04DuplicateStallCancelAndRetry(
	t *testing.T,
	rootEntry *credentialRoot,
	waitEv ci04WaitEnteredEvent,
	lastCumulative uint64,
	fakeClock *ci04FakeClock,
	stalledCh <-chan observability.PrepStallSnapshot,
	turnDone <-chan error,
	coordCount *atomic.Int64,
	releaseAllWork func(),
	deps promptloop.PromptLoopDeps,
	sess *api.Session,
) {
	t.Helper()
	// Real work is now paused on stepGate. Duplicate cumulative progress (same count)
	// must NOT reset the deadline: advancing 10s more (30s since last real batch)
	// must surface a fresh stall!
	dupCount := int64(lastCumulative)
	rootEntry.notifyWorkUnit(waitEv.owner.jobSeq, dupCount)
	fakeClock.advance(10 * time.Second)
	var secondSnap observability.PrepStallSnapshot
	select {
	case secondSnap = <-stalledCh:
	case <-time.After(3 * time.Second):
		t.Fatal("expected stalled snapshot after real work stopped and duplicate report did not reset clock")
	}
	if secondSnap.Phase != "credential_wait" || secondSnap.JoinedJobID != waitEv.joinedJobID || secondSnap.Cancel == nil {
		t.Fatalf("second stalled snapshot = %+v", secondSnap)
	}

	// Cancel the foreground waiter cleanly, verify detach and zero provider writes.
	secondSnap.Cancel()
	var cancelErr error
	select {
	case cancelErr = <-turnDone:
	case <-time.After(3 * time.Second):
		t.Fatal("turn did not return after Cancel on joined credential_wait")
	}
	if cancelErr == nil {
		t.Fatal("expected error after Cancel on joined credential_wait")
	}
	if got := coordCount.Load(); got != 0 {
		t.Fatalf("provider writes after cancel = %d, want 0", got)
	}
	rootEntry.waiters.mu.Lock()
	remainingWaiters := len(rootEntry.waiters.entries)
	rootEntry.waiters.mu.Unlock()
	if remainingWaiters != 0 {
		t.Fatalf("waiter not detached after cancel: %d remaining", remainingWaiters)
	}

	// Release remaining background scan work and verify clean foreground retry succeeds with 1 screened dispatch.
	releaseAllWork()
	deps.Model.PrepClock = observability.PhaseClock{}
	_, retryErr := promptloop.NewPromptLoop(deps).Run(t.Context(), promptloop.PromptRunInput{
		SessionID: sess.ID, Session: sess, TurnID: "turn-bg-join", AttemptID: "att-2",
		History:   []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Clean retry after detach"}},
		ProfileID: "explore_readonly",
		ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
	})
	testutil.FailErr(t, "clean retry after background scan release", retryErr)
	if got := coordCount.Load(); got != 1 {
		t.Fatalf("clean retry provider writes = %d, want 1", got)
	}
}

func findCI04CredentialRoot(t *testing.T, files *credentialFiles, rootID string) *credentialRoot {
	t.Helper()
	files.index.mu.Lock()
	defer files.index.mu.Unlock()
	for _, r := range files.index.roots {
		if r.id == rootID {
			return r
		}
	}
	t.Fatalf("missing credentialRoot for %q", rootID)
	return nil
}
