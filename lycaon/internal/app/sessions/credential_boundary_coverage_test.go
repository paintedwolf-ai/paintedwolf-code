package sessions

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/httpaction/httpactiontest"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func activeCredentialSecrets(files *credentialFiles, projectID string) map[string]bool {
	out := map[string]bool{}
	for _, v := range files.harvest.FileValues(projectID) {
		if !v.Retired {
			out[v.Secret()] = true
		}
	}
	return out
}

func buildTestSecretMatcher(t *testing.T, files *credentialFiles, projectID string) *secretmatch.Matcher {
	t.Helper()
	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	testutil.FailErr(t, "build matcher", err)
	matcher.SetFingerprinter(files.fp)
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		var values []secretmatch.HarvestedValue
		for _, value := range files.harvest.FileValues(projectID) {
			values = append(values, secretmatch.HarvestedValue{
				Secret: value.Secret(), Name: value.Name, RuleID: value.RuleID,
				Source: value.Source, Retired: value.Retired,
			})
		}
		return values
	})
	return matcher
}

type boundaryRotationTarget struct {
	name    string
	rel     string
	initial string
	rotated string
	setup   func(t *testing.T, root string)
}

type boundaryRotationFixture struct {
	files        *credentialFiles
	root         string
	targets      []boundaryRotationTarget
	scanMu       sync.Mutex
	scannedPaths []string
}

func setupBoundaryRotationFixture(t *testing.T) *boundaryRotationFixture {
	t.Helper()
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)

	targets := []boundaryRotationTarget{
		{
			name:    "nested_git_file",
			rel:     "nested-file/.env",
			initial: "ci00-nested-file-init-1111",
			rotated: "ci00-nested-file-rot-2222",
			setup: func(t *testing.T, root string) {
				dir := filepath.Join(root, "nested-file")
				testutil.FailErr(t, "mkdir nested-file", os.MkdirAll(dir, 0o755))
				testutil.FailErr(t, "write nested .git file", os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: ../.git/worktrees/nested-file\n"), 0o600))
			},
		},
		{
			name:    "nested_git_dir",
			rel:     "nested-dir/.env",
			initial: "ci00-nested-dir-init-1111",
			rotated: "ci00-nested-dir-rot-2222",
			setup: func(t *testing.T, root string) {
				testutil.FailErr(t, "mkdir nested-dir/.git", os.MkdirAll(filepath.Join(root, "nested-dir", ".git"), 0o755))
			},
		},
		{
			name:    "build",
			rel:     "build/.env",
			initial: "ci00-build-init-1111",
			rotated: "ci00-build-rot-2222",
			setup: func(t *testing.T, root string) {
				testutil.FailErr(t, "mkdir build", os.MkdirAll(filepath.Join(root, "build"), 0o755))
			},
		},
		{
			name:    "node_modules",
			rel:     "node_modules/pkg/.env",
			initial: "ci00-node-modules-init-1111",
			rotated: "ci00-node-modules-rot-2222",
			setup: func(t *testing.T, root string) {
				testutil.FailErr(t, "mkdir node_modules/pkg", os.MkdirAll(filepath.Join(root, "node_modules", "pkg"), 0o755))
			},
		},
		{
			name:    "venv",
			rel:     ".venv/.env",
			initial: "ci00-venv-init-1111",
			rotated: "ci00-venv-rot-2222",
			setup: func(t *testing.T, root string) {
				testutil.FailErr(t, "mkdir .venv", os.MkdirAll(filepath.Join(root, ".venv"), 0o755))
			},
		},
		{
			name:    "root_control",
			rel:     ".env",
			initial: "ci00-root-ctrl-init-1111",
			rotated: "ci00-root-ctrl-rot-2222",
		},
	}

	for _, tc := range targets {
		if tc.setup != nil {
			tc.setup(t, root)
		}
		testutil.FailErr(t, "write initial "+tc.name, os.WriteFile(filepath.Join(root, filepath.FromSlash(tc.rel)), []byte("TOKEN="+tc.initial+"\n"), 0o600))
	}

	fx := &boundaryRotationFixture{files: files, root: root, targets: targets}
	files.index.onScan = func(_, path string) {
		fx.scanMu.Lock()
		fx.scannedPaths = append(fx.scannedPaths, path)
		fx.scanMu.Unlock()
	}

	files.startCredentialIndex()
	t.Cleanup(func() {
		testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background()))
		repochange.CloseRoot(root)
	})

	testutil.FailErr(t, "initial await", awaitCredentials(t.Context(), files))
	testutil.WaitFor(t, "credential watcher complete", func() bool { return repochange.CredentialCoverage(root).Complete })
	initSettle := repochange.SettleRootStatus(t.Context(), root, 2*time.Second)
	testutil.FailErr(t, "post-settle await", awaitCredentials(t.Context(), files))

	initialActive := activeCredentialSecrets(files, "proj-1")
	covBefore := repochange.CredentialCoverage(root)
	t.Logf("baseline_ready diag_settle=%v recursive=%v complete=%v truncated=%d watched=%d active_count=%d shared_epoch=%d cred_epoch=%d",
		initSettle, covBefore.Recursive, covBefore.Complete, covBefore.Truncated, covBefore.Watched,
		len(initialActive), repochange.CurrentEpoch(root).Value, repochange.CurrentCredentialEpochByKey(repochange.PhysicalKey(root)).Value)
	for _, tc := range targets {
		if !initialActive[tc.initial] {
			t.Fatalf("baseline missing initial value for %s", tc.name)
		}
	}
	return fx
}

func assertBoundaryRotationCase(t *testing.T, fx *boundaryRotationFixture, tc boundaryRotationTarget) {
	t.Helper()
	fx.scanMu.Lock()
	fx.scannedPaths = nil
	fx.scanMu.Unlock()

	beforeShared := repochange.CurrentEpoch(fx.root)
	beforeCred := repochange.CurrentCredentialEpochByKey(repochange.PhysicalKey(fx.root))
	beforeCov := repochange.CredentialCoverage(fx.root)
	beforeCurrent, err := fx.files.Current(t.Context(), "proj-1")
	testutil.FailErr(t, "current before", err)

	// Synchronize on the expected stream and fresh epoch for this specific rotation.
	eventCh := make(chan struct{}, 1)
	matchEvent := func(ev repochange.Event, before repochange.Epoch) bool {
		if filepath.Clean(ev.ProjectDir) != filepath.Clean(fx.root) {
			return false
		}
		fresh := (before.BootID != "" && ev.EpochBootID != "" && ev.EpochBootID != before.BootID) || ev.WorktreeEpoch > before.Value
		if !fresh {
			return false
		}
		if len(ev.Changes) == 0 && len(ev.Paths) == 0 {
			return true
		}
		for _, ch := range ev.Changes {
			if filepath.ToSlash(ch.Path) == tc.rel || ch.Path == "." {
				return true
			}
		}
		for _, p := range ev.Paths {
			if filepath.ToSlash(p) == tc.rel || p == "." {
				return true
			}
		}
		return false
	}
	if tc.name == "root_control" {
		unreg := repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
			if matchEvent(ev, beforeShared) {
				select {
				case eventCh <- struct{}{}:
				default:
				}
			}
		})
		t.Cleanup(unreg)
	} else {
		unreg := repochange.RegisterCredentialObserver(func(_ context.Context, ev repochange.Event) {
			if matchEvent(ev, beforeCred) {
				select {
				case eventCh <- struct{}{}:
				default:
				}
			}
		})
		t.Cleanup(unreg)
	}

	writeAt := time.Now()
	testutil.FailErr(t, "rotate "+tc.name, os.WriteFile(filepath.Join(fx.root, filepath.FromSlash(tc.rel)), []byte("TOKEN="+tc.rotated+"\n"), 0o600))

	var acceptedAt time.Time
	select {
	case <-eventCh:
		acceptedAt = time.Now()
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for fresh %s rotation event (path=%s shared=%d cred=%d)", tc.name, tc.rel, beforeShared.Value, beforeCred.Value)
	}

	diagSettle := repochange.SettleRootStatus(t.Context(), fx.root, 2*time.Second)
	testutil.FailErr(t, "await after rotate", awaitCredentials(t.Context(), fx.files))

	afterShared := repochange.CurrentEpoch(fx.root)
	afterCred := repochange.CurrentCredentialEpochByKey(repochange.PhysicalKey(fx.root))
	afterCov := repochange.CredentialCoverage(fx.root)
	afterCurrent, err := fx.files.Current(t.Context(), "proj-1")
	testutil.FailErr(t, "current after await", err)
	active := activeCredentialSecrets(fx.files, "proj-1")
	observedNew := active[tc.rotated]
	oldStillActive := active[tc.initial]

	fx.scanMu.Lock()
	scans := append([]string(nil), fx.scannedPaths...)
	fx.scanMu.Unlock()

	acceptMs := int64(-1)
	if !acceptedAt.IsZero() {
		acceptMs = acceptedAt.Sub(writeAt).Milliseconds()
	}
	t.Logf("case=%s shared_epoch=%d->%d cred_epoch=%d->%d before_current=%v after_current=%v write_to_accept_ms=%d diag_settle=%v recursive=%v complete=%v observed_new=%v old_active=%v scans=%v",
		tc.name, beforeShared.Value, afterShared.Value, beforeCred.Value, afterCred.Value,
		beforeCurrent, afterCurrent, acceptMs, diagSettle, afterCov.Recursive, afterCov.Complete,
		observedNew, oldStillActive, scans)

	if !observedNew || oldStillActive {
		t.Errorf("rotated credential in %s not properly updated: observed_new=%v old_active=%v before_cov=%+v after_cov=%+v",
			tc.name, observedNew, oldStillActive, beforeCov, afterCov)
	}
	for _, p := range scans {
		if p == "." {
			t.Errorf("case %s triggered whole-root scan instead of targeted delivery: scans=%v", tc.name, scans)
		}
	}
	if tc.name != "root_control" && afterShared != beforeShared {
		t.Errorf("boundary case %s invalidated shared catalog epoch (%d -> %d)", tc.name, beforeShared.Value, afterShared.Value)
	}
}

func assertScreenedProviderRecipientControl(t *testing.T, files *credentialFiles, matcher *secretmatch.Matcher, rotatedVal, allowedControl string) {
	t.Helper()
	var providerMu sync.Mutex
	var providerBodies []string
	providerRecorder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		providerMu.Lock()
		providerBodies = append(providerBodies, string(body))
		providerMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`)
	}))
	defer providerRecorder.Close()

	var modelCards atomic.Int32
	modelScreen := llm.NewModelSecretScreen(matcher, func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
		modelCards.Add(1)
		return secretmatch.Resolution{Decision: secretmatch.Withhold, Guidance: "boundary rotated secret withheld"}, nil
	})
	secRuntime := &security.Runtime{CredentialFiles: files}
	modelScreen.SetManagedSecretEvidence(func(ctx context.Context, projectID, sessionID string) ([]secretmatch.Remembered, error) {
		return secRuntime.ModelScreeningValuesForWait(ctx, tools.CredentialWait{ProjectID: projectID, SessionID: sessionID})
	})
	catalog, err := llm.NewProviderCatalogAt(filepath.Join(t.TempDir(), "providers.json"))
	testutil.FailErr(t, "open provider catalog", err)
	llmReg, err := llm.NewRegistry(t.Context(), catalog, nil, nil)
	testutil.FailErr(t, "new llm registry", err)
	llmReg.SetOutboundSecretScreen(modelScreen)
	testutil.FailErr(t, "register anthropic recording provider", llmReg.Register(
		anthropic.New("anthropic-recording", providerRecorder.URL, "test-api-key", []modelinfo.Entry{{ID: "claude-test"}}),
	))
	screenedProvider, err := llmReg.Get("anthropic-recording")
	testutil.FailErr(t, "resolve screened provider", err)

	// Withheld rotated boundary secret MUST NOT write to providerRecorder.
	_, err = screenedProvider.Complete(t.Context(), modelcall.CompletionRequest{
		Model:    "claude-test",
		Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: "chat"},
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "leaked=" + rotatedVal}},
	})
	if err == nil || modelCards.Load() != 1 {
		t.Fatalf("screened provider did not withhold rotated boundary value: cards=%d err=%v", modelCards.Load(), err)
	}
	providerMu.Lock()
	if len(providerBodies) != 0 {
		t.Fatalf("withheld provider request wrote %d times to wire recorder", len(providerBodies))
	}
	providerMu.Unlock()

	// Positive allowed control through the exact same screened provider reaches the wire.
	_, err = screenedProvider.Complete(t.Context(), modelcall.CompletionRequest{
		Model:    "claude-test",
		Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: "chat"},
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "control=" + allowedControl}},
	})
	testutil.FailErr(t, "allowed control through screened provider", err)
	providerMu.Lock()
	gotProviderBodies := append([]string(nil), providerBodies...)
	providerMu.Unlock()
	if len(gotProviderBodies) != 1 || strings.Contains(gotProviderBodies[0], rotatedVal) || !strings.Contains(gotProviderBodies[0], allowedControl) {
		t.Fatalf("screened provider wire bodies = %v, want 1 body with allowedControl and no rotatedVal", gotProviderBodies)
	}
}

func assertControlledToolRecipientControl(t *testing.T, root string, files *credentialFiles, matcher *secretmatch.Matcher, rotatedVal, allowedControl string) {
	t.Helper()
	var toolMu sync.Mutex
	var toolBodies []string
	toolRecorder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		toolMu.Lock()
		toolBodies = append(toolBodies, string(body))
		toolMu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	defer toolRecorder.Close()
	parsedToolURL, err := url.Parse(toolRecorder.URL)
	testutil.FailErr(t, "parse tool recorder url", err)
	toolPort, err := strconv.Atoi(parsedToolURL.Port())
	testutil.FailErr(t, "parse tool recorder port", err)
	t.Cleanup(confine.SetEgressRuleEvaluator(func(_ context.Context, _ confine.EgressCommand, _ string) confine.EgressRuleResult {
		return confine.EgressRuleResult{}
	}))
	confine.SetEgressPosture(confine.PostureObserve)
	confine.SetEgressPostureResolver(func(confine.EgressCommand) confine.EgressPosture { return confine.PostureObserve })
	confine.SetEgressResolver(func(_ context.Context, _ confine.EgressCommand, ep egressproxy.Endpoint, _ *confine.EgressDetectionCitation) bool {
		return ep.Host == "127.0.0.1" && ep.Port == uint16(toolPort)
	})
	t.Cleanup(func() {
		confine.SetEgressResolver(nil)
		confine.SetEgressPostureResolver(nil)
		confine.SetEgressPosture(confine.PostureObserve)
	})

	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, []sandbox.ToolProfile{{ID: "implement", Tools: map[string]bool{"http_request": true, "wait": true}}})
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "chat", RootSessionID: "chat", Agent: "implement"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}}, ActiveRootID: "r1"},
		Local:    tools.InvocationLocal{LoopbackConnectGranted: true, LoopbackConnectPorts: []uint16{uint16(toolPort)}},
		Effects:  tools.InvocationEffects{CredentialFiles: files},
	}
	outboundCards := 0
	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register HTTP tool", httpactiontest.Register(registry, httpaction.Deps{
		Boundary: boundary, SecretMatcher: matcher,
		SecretAsk: func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
			outboundCards++
			return secretmatch.Resolution{Decision: secretmatch.Withhold}, nil
		},
	}))
	var probeRuns int
	testutil.FailErr(t, "register wait tool", registry.Register("wait", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		probeRuns++
		return "ok", nil
	}))
	executor := toolexecution.NewExecutor(nil, registry, "implement")
	_, err = executor.Invoke(t.Context(), "http_request", map[string]any{
		"url": toolRecorder.URL, "method": "POST", "body_text": rotatedVal,
	}, tc)
	var refusal *toolrejection.ToolReject
	if outboundCards != 1 || !errors.As(err, &refusal) || refusal.Code != toolrejection.OutboundSecretDeniedCode {
		t.Fatalf("tool admission failed to block rotated boundary value: cards=%d err=%v", outboundCards, err)
	}
	toolMu.Lock()
	if len(toolBodies) != 0 {
		t.Fatalf("withheld HTTP tool wrote %d times to recording recipient", len(toolBodies))
	}
	toolMu.Unlock()

	// Positive allowed control via the exact same http_request tool route records 1 write.
	_, err = executor.Invoke(t.Context(), "http_request", map[string]any{
		"url": toolRecorder.URL, "method": "POST", "body_text": allowedControl,
	}, tc)
	testutil.FailErr(t, "allowed control through http_request tool", err)
	toolMu.Lock()
	gotToolBodies := append([]string(nil), toolBodies...)
	toolMu.Unlock()
	if len(gotToolBodies) != 1 || gotToolBodies[0] != allowedControl {
		t.Fatalf("http_request tool recorded bodies = %v, want [%q]", gotToolBodies, allowedControl)
	}
	// Actual tool execution entry succeeds when coverage is current.
	if _, err := executor.Invoke(t.Context(), "wait", map[string]any{}, tc); err != nil || probeRuns != 1 {
		t.Fatalf("wait tool execution = %v (runs=%d), want nil (runs=1)", err, probeRuns)
	}
}

func TestReviewBoundaryCredentialEditsReachIndex(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skipf("native watcher boundary rotation test targets darwin FSEvents and linux inotify; host=%s", runtime.GOOS)
	}
	fx := setupBoundaryRotationFixture(t)
	for _, tc := range fx.targets {
		t.Run(tc.name, func(t *testing.T) {
			assertBoundaryRotationCase(t, fx, tc)
		})
	}

	// Dynamic subtree creation/adoption under a boundary directory on the live OS stream.
	t.Run("adopted_boundary_subtree", func(t *testing.T) {
		addedDir := filepath.Join(fx.root, "build", "added")
		addedEnv := filepath.Join(addedDir, ".env")
		const addedSecret = "ci00-adopted-sub-3333"
		testutil.FailErr(t, "mkdir build/added", os.MkdirAll(addedDir, 0o755))
		testutil.FailErr(t, "write build/added/.env", os.WriteFile(addedEnv, []byte("TOKEN="+addedSecret+"\n"), 0o600))
		testutil.WaitFor(t, "adopted boundary subtree secret observed", func() bool {
			_ = awaitCredentials(t.Context(), fx.files)
			return activeCredentialSecrets(fx.files, "proj-1")[addedSecret]
		})
	})

	// A10 recipient controls for rotated boundary value through real screened provider
	// and controlled http_request tool transport.
	const rotatedVal = "ci00-build-rot-2222"
	const allowedControl = "ci00-allowed-control-plain-text"
	matcher := buildTestSecretMatcher(t, fx.files, "proj-1")
	assertScreenedProviderRecipientControl(t, fx.files, matcher, rotatedVal, allowedControl)
	assertControlledToolRecipientControl(t, fx.root, fx.files, matcher, rotatedVal, allowedControl)
}

func TestCredentialBoundaryPrePublicationHoldBlocksCurrentAndAwait(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	buildDir := filepath.Join(root, "build")
	testutil.FailErr(t, "mkdir build", os.MkdirAll(buildDir, 0o755))
	envPath := filepath.Join(buildDir, ".env")
	testutil.FailErr(t, "write initial build env", os.WriteFile(envPath, []byte("TOKEN=hold-init-1111\n"), 0o600))

	files.startCredentialIndex()
	t.Cleanup(func() {
		testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background()))
		repochange.CloseRoot(root)
	})
	testutil.FailErr(t, "initial await", awaitCredentials(t.Context(), files))
	testutil.WaitFor(t, "credential watcher complete", func() bool { return repochange.CredentialCoverage(root).Complete })
	repochange.SettleRootStatus(t.Context(), root, 2*time.Second)
	testutil.FailErr(t, "post-startup await", awaitCredentials(t.Context(), files))

	// Wire model screen with both waiting and non-waiting evidence readers to verify
	// FreshBasis(allowWait=false) returns BasisWouldWait during the pre-publication hold.
	runtimeSec := &security.Runtime{CredentialFiles: files}
	matcher := buildTestSecretMatcher(t, files, "proj-1")
	screen := llm.NewModelSecretScreen(matcher, func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
		return secretmatch.Resolution{Decision: secretmatch.SendRedacted}, nil
	})
	screen.SetManagedSecretEvidence(func(ctx context.Context, projectID, sessionID string) ([]secretmatch.Remembered, error) {
		return runtimeSec.ModelScreeningValuesForWait(ctx, tools.CredentialWait{ProjectID: projectID, SessionID: sessionID})
	})
	screen.SetManagedSecretEvidenceIfCurrent(func(ctx context.Context, projectID, sessionID string) ([]secretmatch.Remembered, bool, error) {
		return runtimeSec.ModelScreeningValuesIfCurrent(ctx, projectID, sessionID)
	})
	dest := llm.ScreenDestination{ID: "provider"}
	req := modelcall.CompletionRequest{
		Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: "chat"},
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hello"}},
	}
	_, basis, err := screen.ScreenWithBasis(t.Context(), dest, "policy-v1", req)
	testutil.FailErr(t, "initial screen with basis", err)
	if got := screen.FreshBasis(t.Context(), dest, "policy-v1", req, basis, false); got != llm.BasisUnchanged {
		t.Fatalf("fresh basis before mutation = %v, want BasisUnchanged", got)
	}

	// Deterministically hold publication after event acceptance.
	restore := sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Hour))
	t.Cleanup(restore)

	sharedBefore := repochange.CurrentEpoch(root)
	credBefore := repochange.CurrentCredentialEpochByKey(repochange.PhysicalKey(root))
	testutil.FailErr(t, "rotate build env", os.WriteFile(envPath, []byte("TOKEN=hold-rot-2222\n"), 0o600))
	testutil.WaitFor(t, "credential epoch advanced on real OS acceptance before debounce", func() bool {
		return !repochange.CredentialEpochCurrentByKey(repochange.PhysicalKey(root), credBefore)
	})
	if !repochange.EpochCurrent(root, sharedBefore) {
		t.Fatal("credential-only acceptance invalidated shared catalog epoch")
	}

	// Nonblocking Current and FreshBasis MUST block stale sends immediately.
	current, err := files.Current(t.Context(), "proj-1")
	testutil.FailErr(t, "current during pre-publication hold", err)
	if current {
		t.Fatal("Current returned true during pre-publication hold")
	}
	if got := screen.FreshBasis(t.Context(), dest, "policy-v1", req, basis, false); got != llm.BasisWouldWait {
		t.Fatalf("FreshBasis(allowWait=false) during pre-publication hold = %v, want BasisWouldWait", got)
	}

	// Waiting Await MUST block while publication is held; synchronize on this
	// caller reaching its wait decision before canceling explicitly.
	enteredWait := make(chan struct{})
	var enteredOnce sync.Once
	files.index.onAwaitWait = func(rootID, _ string) {
		if rootID == "r1" {
			enteredOnce.Do(func() { close(enteredWait) })
		}
	}
	defer func() { files.index.onAwaitWait = nil }()

	blockedCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	blockedDone := make(chan error, 1)
	go func() {
		blockedDone <- awaitCredentials(blockedCtx, files)
	}()
	select {
	case <-enteredWait:
	case err := <-blockedDone:
		t.Fatalf("Await returned before entering wait during pre-publication hold: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Await did not enter wait during pre-publication hold within hang guard")
	}
	select {
	case err := <-blockedDone:
		t.Fatalf("Await returned prematurely during pre-publication hold: %v", err)
	default:
	}
	cancel()
	if err := testutil.Receive(t, "canceled await during pre-publication hold", blockedDone); !errors.Is(err, context.Canceled) {
		t.Fatalf("Await during pre-publication hold = %v, want Canceled", err)
	}

	// Release publication hold: Await finishes and observes the rotated value.
	restore()
	testutil.FailErr(t, "await after release", awaitCredentials(t.Context(), files))
	current, err = files.Current(t.Context(), "proj-1")
	testutil.FailErr(t, "current after release", err)
	if !current {
		t.Fatal("Current remained false after publication settled")
	}
	active := activeCredentialSecrets(files, "proj-1")
	if !active["hold-rot-2222"] || active["hold-init-1111"] {
		t.Fatalf("unexpected active secrets after release: %v", active)
	}
}

func TestCredentialCoverageIncompletePolicyAndHeadShortcut(t *testing.T) {
	files := credentialFilesFixture(t)
	files.index.register = func(context.Context, string) func() { return func() {} }
	t.Cleanup(func() {
		testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background()))
	})
	root := attachCredentialRoot(t, files)

	now := time.Unix(1700000000, 0)
	files.index.now = func() time.Time { return now }

	cov := repochange.CredentialWatchCoverage{
		Root:             root,
		Watching:         true,
		Registered:       true,
		Truncated:        5,
		Complete:         false,
		StableIncomplete: true,
		LossEpoch:        1,
		Incarnation:      1,
	}
	files.index.coverage = func(string) repochange.CredentialWatchCoverage { return cov }

	testutil.FailErr(t, "initial await", awaitCredentials(t.Context(), files))
	passes := func() int {
		files.index.mu.Lock()
		defer files.index.mu.Unlock()
		return files.index.roots[credentialRootKey("proj-1", "r1")].passes
	}
	if got := passes(); got != 1 {
		t.Fatalf("initial passes = %d, want 1", got)
	}

	// Just before 15 minutes: stable incomplete remains valid.
	now = now.Add(repochange.CoverageRevalidationInterval - time.Second)
	cur, err := files.Current(t.Context(), "proj-1")
	testutil.FailErr(t, "current before 15m", err)
	if !cur {
		t.Fatal("stable incomplete coverage expired before 15 minutes")
	}

	// A delta event must NOT renew the 15-minute validation timestamp.
	deltaEpoch := repochange.AdvanceCredentialEpoch(root)
	files.index.credentialChanged(t.Context(), repochange.Event{
		ProjectDir: root, Kind: repochange.WorktreeChanged, Paths: []string{"build/unrelated.txt"},
		EpochBootID: deltaEpoch.BootID, WorktreeEpoch: deltaEpoch.Value,
	})
	testutil.FailErr(t, "await delta", awaitCredentials(t.Context(), files))
	if got := passes(); got != 1 {
		t.Fatalf("delta event triggered full pass: passes=%d", got)
	}

	// Reaching 15 minutes since initial full validation (1s after delta!) MUST expire.
	now = now.Add(time.Second)
	cur, err = files.Current(t.Context(), "proj-1")
	testutil.FailErr(t, "current at 15m", err)
	if cur {
		t.Fatal("delta renewed 15-minute incomplete-watch window or 15m boundary did not expire")
	}
	testutil.FailErr(t, "await 15m revalidation", awaitCredentials(t.Context(), files))
	if got := passes(); got != 2 {
		t.Fatalf("15m expiry did not run full pass: passes=%d", got)
	}

	// HeadMoved under StableIncomplete MUST NOT bypass full repair.
	headEpoch := repochange.Advance(root)
	files.index.changed(t.Context(), repochange.Event{
		ProjectDir: root, Kind: repochange.HeadMoved,
		EpochBootID: headEpoch.BootID, WorktreeEpoch: headEpoch.Value,
	})
	testutil.FailErr(t, "await head move under incomplete", awaitCredentials(t.Context(), files))
	if got := passes(); got != 3 {
		t.Fatalf("HeadMoved bypassed full repair under StableIncomplete: passes=%d", got)
	}

	// Newly detected loss (LossEpoch increment) invalidates IMMEDIATELY even 1s after validation.
	now = now.Add(time.Second)
	cov.LossEpoch++
	cur, err = files.Current(t.Context(), "proj-1")
	testutil.FailErr(t, "current after new loss", err)
	if cur {
		t.Fatal("newly detected loss did not invalidate immediately within 15m window")
	}
	testutil.FailErr(t, "await new loss repair", awaitCredentials(t.Context(), files))
	if got := passes(); got != 4 {
		t.Fatalf("new loss did not trigger full repair: passes=%d", got)
	}
}

func TestCredentialRootRegistrationUnregistersAfterWithdrawalDrains(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	testutil.FailErr(t, "write env", os.WriteFile(filepath.Join(root, ".env"), []byte("TOKEN=withdraw-val-1111\n"), 0o600))
	files.startCredentialIndex()
	t.Cleanup(func() {
		testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background()))
		repochange.CloseRoot(root)
	})

	testutil.FailErr(t, "admit root", awaitCredentials(t.Context(), files))
	if cov := repochange.CredentialCoverage(root); !cov.Registered {
		t.Fatalf("admitted root not registered with credential watcher: %+v", cov)
	}

	// Forget project (detaches & drains) and confirm credential registration is released.
	testutil.FailErr(t, "forget project", files.ForgetProject(t.Context(), "proj-1"))
	if cov := repochange.CredentialCoverage(root); cov.Registered {
		t.Fatalf("credential registration leaked after project withdrawal: %+v", cov)
	}
}

func TestCredentialCoverageInitialRegistrationFailureLossDuringScanAndRecovery(t *testing.T) {
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	testutil.FailErr(t, "write env", os.WriteFile(filepath.Join(root, ".env"), []byte("TOKEN=cov-fail-1111\n"), 0o600))

	var covMu sync.Mutex
	cov := repochange.CredentialWatchCoverage{
		Root:               root,
		Watching:           true,
		Registered:         true,
		Truncated:          1,
		RegistrationFailed: true,
		Complete:           false,
		StableIncomplete:   false,
		LossEpoch:          1,
		Incarnation:        1,
	}
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		covMu.Lock()
		defer covMu.Unlock()
		return cov
	}
	files.index.register = func(context.Context, string) func() { return func() {} }

	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
	// 1. Initial registration failure (with a rotation behind the walker during
	// enumeration): Await must fail closed after bounded retries (zero silent
	// admission!), Current() stays false, and repeated ordinary waiters observe
	// the preserved failure with zero extra scans.
	var scanCount int
	rotated := false
	files.index.onScan = func(_, _ string) {
		covMu.Lock()
		scanCount++
		shouldRotate := !rotated
		rotated = true
		covMu.Unlock()
		if shouldRotate {
			// Simulate a silent rotation behind the walker under failed registration.
			_ = os.WriteFile(filepath.Join(root, ".env"), []byte("TOKEN=cov-fail-rot-2222\n"), 0o600)
		}
	}
	if err := awaitCredentials(t.Context(), files); !errors.Is(err, errCredentialCoverageUnavailable) {
		t.Fatalf("await under registration failure = %v, want errCredentialCoverageUnavailable", err)
	}
	cur, err := files.Current(t.Context(), "proj-1")
	testutil.FailErr(t, "current under registration failure", err)
	if cur {
		t.Fatal("non-capacity registration failure wrongly inherited freshness")
	}
	covMu.Lock()
	scansAfterFirst := scanCount
	covMu.Unlock()
	if scansAfterFirst != maxInvalidatedRepairs {
		t.Fatalf("initial registration failure ran %d scans, want %d", scansAfterFirst, maxInvalidatedRepairs)
	}

	// Repeated ordinary waiters and Start must preserve the failure without spinning,
	// AND actual tool execution entry must block with zero handler executions.
	toolRuns := 0
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register gated wait tool", reg.Register("wait", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		toolRuns++
		return "should-not-run", nil
	}))
	exec := toolexecution.NewExecutor(nil, reg, "implement")
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "chat", RootSessionID: "chat", Agent: "implement"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}}, ActiveRootID: "r1"},
		Effects:  tools.InvocationEffects{CredentialFiles: files},
	}
	if _, err := exec.Invoke(t.Context(), "wait", map[string]any{}, tc); err == nil || toolRuns != 0 {
		t.Fatalf("tool executed under unresolved coverage: err=%v runs=%d", err, toolRuns)
	}
	for attempt := range 3 {
		if err := awaitCredentials(t.Context(), files); !errors.Is(err, errCredentialCoverageUnavailable) {
			t.Fatalf("repeat waiter %d = %v, want preserved errCredentialCoverageUnavailable", attempt, err)
		}
	}
	covMu.Lock()
	scansAfterRepeats := scanCount
	covMu.Unlock()
	if scansAfterRepeats != scansAfterFirst {
		t.Fatalf("repeated waiters triggered rebuild spin: scans=%d -> %d", scansAfterFirst, scansAfterRepeats)
	}

	// 2. Recovery once coverage is restored: next Await succeeds, observes the
	// rotated value, and Current() becomes true.
	files.index.onScan = nil
	covMu.Lock()
	cov.RegistrationFailed = false
	cov.Truncated = 0
	cov.Complete = true
	covMu.Unlock()

	testutil.FailErr(t, "await after registration recovery", awaitCredentials(t.Context(), files))
	cur, err = files.Current(t.Context(), "proj-1")
	testutil.FailErr(t, "current after recovery", err)
	if !cur {
		t.Fatal("recovered complete coverage did not report Current=true")
	}
	if !activeCredentialSecrets(files, "proj-1")["cov-fail-rot-2222"] {
		t.Fatal("recovery pass did not capture value rotated while coverage was unavailable")
	}

	// 3. Sustained loss during scan on Complete=true incarnation: bumping
	// LossEpoch on every scan stops after maxInvalidatedRepairs (2) and
	// preserves errCredentialCoverageLost across repeated waiters.
	covMu.Lock()
	scanCount = 0
	cov.LossEpoch++ // invalidate current root to trigger repair
	covMu.Unlock()
	files.index.onScan = func(_, _ string) {
		covMu.Lock()
		scanCount++
		cov.LossEpoch++
		covMu.Unlock()
	}
	if err := awaitCredentials(t.Context(), files); !errors.Is(err, errCredentialCoverageLost) {
		t.Fatalf("sustained loss during scan = %v, want errCredentialCoverageLost", err)
	}
	covMu.Lock()
	gotScans := scanCount
	covMu.Unlock()
	if gotScans != maxInvalidatedRepairs {
		t.Fatalf("loss-during-scan ran %d passes, want %d", gotScans, maxInvalidatedRepairs)
	}
	// Repeated waiter still observes preserved failure without running another scan.
	if err := awaitCredentials(t.Context(), files); !errors.Is(err, errCredentialCoverageLost) {
		t.Fatalf("repeat waiter after loss = %v, want preserved errCredentialCoverageLost", err)
	}
	covMu.Lock()
	if scanCount != gotScans {
		t.Fatalf("repeat waiter after loss triggered extra scan: %d -> %d", gotScans, scanCount)
	}
	covMu.Unlock()

	// Deliberate retry (same Complete=true incarnation, without restart) recovers cleanly.
	files.index.onScan = nil
	files.RetryCoverage("proj-1")
	testutil.FailErr(t, "await after deliberate RetryCoverage", awaitCredentials(t.Context(), files))
	cur, err = files.Current(t.Context(), "proj-1")
	testutil.FailErr(t, "current after deliberate retry", err)
	if !cur {
		t.Fatal("deliberate RetryCoverage on same incarnation did not restore Current=true")
	}
}

func observeStartupOverlapTrace(root string, files *credentialFiles) (stop func(), snapshot func() ([]string, []credentialStepRecord)) {
	var mu sync.Mutex
	var events []string
	var steps []credentialStepRecord
	files.index.onStep = func(rec credentialStepRecord) {
		mu.Lock()
		steps = append(steps, rec)
		mu.Unlock()
	}
	record := func(stream string, ev repochange.Event) {
		if !sameCredentialRootDir(root, ev.ProjectDir) {
			return
		}
		mu.Lock()
		events = append(events, fmt.Sprintf("%s{kind=%v src=%v cause=%s boot=%s ep=%d..%d opening=%+v collapse=%v paths=%v changes=%+v}",
			stream, ev.Kind, ev.Source, ev.ProducerCause, ev.EpochBootID, ev.FirstWorktreeEpoch, ev.WorktreeEpoch, ev.Opening, ev.DebounceCollapsed, ev.Paths, ev.Changes))
		mu.Unlock()
	}
	stopShared := repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) { record("shared", ev) })
	stopCred := repochange.RegisterCredentialObserver(func(_ context.Context, ev repochange.Event) { record("cred", ev) })
	stop = func() {
		stopShared()
		stopCred()
	}
	snapshot = func() ([]string, []credentialStepRecord) {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), events...), append([]credentialStepRecord(nil), steps...)
	}
	return stop, snapshot
}

// The platform sentinel orders prior native events ahead of the test action.
// SettleRootStatus also drains both debouncers and joins their publications.
// Its timeout is only a harness backstop.
func settleCredentialFixture(t *testing.T, root string) {
	t.Helper()
	if status := repochange.SettleRootStatus(t.Context(), root, time.Hour); status != repochange.SettleQuiet {
		t.Fatalf("could not establish native credential event barrier: %v", status)
	}
}

func TestCredentialStartupOverlapWaitsUntilOperationalAndObservesRotation(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	buildDir := filepath.Join(root, "build")
	testutil.FailErr(t, "mkdir build", os.MkdirAll(buildDir, 0o755))
	envPath := filepath.Join(buildDir, ".env")
	testutil.FailErr(t, "write initial env", os.WriteFile(envPath, []byte("TOKEN=startup-init-1111\n"), 0o600))

	// Drain delayed fixture creation events before binding the watcher under
	// test. The measured startup still runs with real native delivery.
	if runtime.GOOS == "darwin" {
		func() {
			repochange.EnsureRoot(t.Context(), root)
			defer repochange.CloseRoot(root)
			testutil.WaitFor(t, "preparatory watcher opened", func() bool { return repochange.Coverage(root).Complete })
			settleCredentialFixture(t, root)
		}()
	}

	// Hold initial opening delivery so the watcher stays Starting=true past scan completion.
	restore := sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Hour))
	t.Cleanup(restore)

	var allScans []string
	var scanMu sync.Mutex
	files.index.onScan = func(_, path string) {
		scanMu.Lock()
		allScans = append(allScans, path)
		scanMu.Unlock()
	}
	stopTrace, traceSnapshot := observeStartupOverlapTrace(root, files)

	startupWaitEntered := make(chan struct{})
	var startupWaitOnce sync.Once
	files.index.onAwaitWait = func(rootID, _ string) {
		if rootID == "r1" {
			startupWaitOnce.Do(func() { close(startupWaitEntered) })
		}
	}

	awaitCtx, cancelAwait := context.WithCancel(t.Context())
	awaitDone := make(chan error, 1)
	awaitExited := make(chan struct{})

	files.startCredentialIndex()
	t.Cleanup(func() {
		restore()
		cancelAwait()
		stopTrace()
		testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background()))
		select {
		case <-awaitExited:
		case <-time.After(15 * time.Second):
			t.Errorf("independent await goroutine did not exit during teardown")
		}
		files.index.onAwaitWait = nil
		files.index.onStep = nil
		repochange.CloseRoot(root)
	})

	go func() {
		defer close(awaitExited)
		awaitDone <- awaitCredentials(awaitCtx, files)
	}()

	// Wait until the initial full scan has harvested startup-init-1111 while startup is STILL held.
	testutil.WaitFor(t, "initial scan overlapped startup", func() bool {
		return activeCredentialSecrets(files, "proj-1")["startup-init-1111"]
	})

	// Confirm the caller reached its wait on r1 while Starting=true, and Current stays false.
	select {
	case <-startupWaitEntered:
	case err := <-awaitDone:
		t.Fatalf("Await returned early before entering startup wait: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Await did not enter startup wait within hang guard")
	}
	if cur, err := files.Current(t.Context(), "proj-1"); err != nil || cur {
		t.Fatalf("Current during held startup = (%v, %v), want (false, nil)", cur, err)
	}
	select {
	case err := <-awaitDone:
		t.Fatalf("Await returned early while watcher was still starting: %v", err)
	default:
	}

	// Accept a boundary rotation before operational release.
	testutil.FailErr(t, "rotate build env during startup hold", os.WriteFile(envPath, []byte("TOKEN=startup-rot-2222\n"), 0o600))
	repochange.NotifyCredential(t.Context(), repochange.Event{
		ProjectDir: root,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceWatcher,
		Paths:      []string{"build/.env"},
		Changes:    []repochange.WorktreeChange{{Path: "build/.env", Kind: repochange.WorktreeChangeContent}},
	})

	// Release startup debounce: watcher becomes operational, pure opening does
	// NOT trigger a second full walk, and the rotation IS observed before Await returns!
	restore()
	select {
	case err := <-awaitDone:
		testutil.FailErr(t, "await after startup operational", err)
	case <-time.After(15 * time.Second):
		t.Fatal("Await did not complete after startup operational release within hang guard")
	}
	if cur, err := files.Current(t.Context(), "proj-1"); err != nil || !cur {
		t.Fatalf("Current after operational = (%v, %v), want (true, nil)", cur, err)
	}
	active := activeCredentialSecrets(files, "proj-1")
	if !active["startup-rot-2222"] || active["startup-init-1111"] {
		t.Fatalf("rotation during startup hold not observed before admission: %v", active)
	}
	files.index.mu.Lock()
	gotPasses := files.index.roots[credentialRootKey("proj-1", "r1")].passes
	files.index.mu.Unlock()
	if gotPasses != 1 {
		scanMu.Lock()
		gotAll := append([]string(nil), allScans...)
		scanMu.Unlock()
		gotEvents, gotSteps := traceSnapshot()
		t.Fatalf("pure opening triggered %d full passes (all scans=%v shared=%d cred=%d cov=%+v events=%v steps=%+v), want 1",
			gotPasses, gotAll, repochange.CurrentEpoch(root).Value, repochange.CurrentCredentialEpochByKey(repochange.PhysicalKey(root)).Value, repochange.CredentialCoverage(root), gotEvents, gotSteps)
	}
}

func TestCredentialStartupTimeoutFailsClosedAndShutdownUnblocks(t *testing.T) {
	// 1. Bounded startup timeout: a stuck Ready channel fails closed with
	// errCredentialCoverageUnavailable instead of parking the runner forever.
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	neverReady := make(chan struct{})
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
	expired := make(chan time.Time)
	close(expired)
	files.index.after = func(delay time.Duration) <-chan time.Time {
		if delay == credentialStartupTimeout {
			return expired
		}
		return nil
	}
	files.index.register = noNativeCredentialRegistration
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{
			Root: root, Watching: true, Registered: true, Starting: true, Ready: neverReady, Incarnation: 1,
		}
	}
	if err := awaitCredentials(t.Context(), files); !errors.Is(err, errCredentialCoverageUnavailable) {
		t.Fatalf("stuck startup await = %v, want errCredentialCoverageUnavailable", err)
	}

	// 2. Shutdown/withdrawal cancellation unblocks a runner parked on Ready cleanly.
	files2 := credentialFilesFixture(t)
	root2 := attachCredentialRoot(t, files2)
	neverReady2 := make(chan struct{})
	armed := make(chan struct{})
	signal := sync.OnceFunc(func() { close(armed) })
	files2.index.after = func(delay time.Duration) <-chan time.Time {
		if delay == credentialStartupTimeout {
			signal()
		}
		return nil
	}
	files2.index.register = noNativeCredentialRegistration
	files2.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{
			Root: root2, Watching: true, Registered: true, Starting: true, Ready: neverReady2, Incarnation: 1,
		}
	}
	awaitDone := make(chan error, 1)
	go func() {
		awaitDone <- awaitCredentials(t.Context(), files2)
	}()
	testutil.AwaitClosed(t, "runner armed startup timeout", armed)
	testutil.FailErr(t, "close index unblocks startup wait", files2.closeCredentialIndex(context.Background()))
	testutil.Receive(t, "admission returned after shutdown", awaitDone)
}

func TestCredentialDeltaRetiresKnownDescendantsOnSymlinkReplacementAndFailsOnPermissionDenied(t *testing.T) {
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	buildDir := filepath.Join(root, "build")
	testutil.FailErr(t, "mkdir build", os.MkdirAll(buildDir, 0o755))
	testutil.FailErr(t, "write build env", os.WriteFile(filepath.Join(buildDir, ".env"), []byte("TOKEN=symlink-retire-1111\n"), 0o600))
	testutil.FailErr(t, "initial await", awaitCredentials(t.Context(), files))
	if !activeCredentialSecrets(files, "proj-1")["symlink-retire-1111"] {
		t.Fatal("initial build/.env secret not harvested")
	}

	// Replace build/ with a symlink to an outside directory containing a secret.
	outside := t.TempDir()
	testutil.FailErr(t, "write outside env", os.WriteFile(filepath.Join(outside, ".env"), []byte("TOKEN=outside-secret-9999\n"), 0o600))
	testutil.FailErr(t, "remove build", os.RemoveAll(buildDir))
	testutil.FailErr(t, "symlink build to outside", os.Symlink(outside, buildDir))

	ep := repochange.AdvanceCredentialEpoch(root)
	files.index.credentialChanged(t.Context(), repochange.Event{
		ProjectDir: root, Kind: repochange.WorktreeChanged, Paths: []string{"build"},
		EpochBootID: ep.BootID, WorktreeEpoch: ep.Value,
	})
	testutil.FailErr(t, "await symlink replacement delta", awaitCredentials(t.Context(), files))
	active := activeCredentialSecrets(files, "proj-1")
	if active["symlink-retire-1111"] {
		t.Fatal("symlink replacement left previous binding active instead of retiring it")
	}
	if active["outside-secret-9999"] {
		t.Fatal("symlink replacement read credential outside admitted root")
	}

	// Permission-denied target must fail closed rather than succeeding silently.
	if os.Geteuid() == 0 {
		return
	}
	locked := filepath.Join(root, "locked")
	testutil.FailErr(t, "mkdir locked", os.MkdirAll(locked, 0o755))
	testutil.FailErr(t, "chmod locked", os.Chmod(locked, 0o000))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	ep2 := repochange.AdvanceCredentialEpoch(root)
	files.index.credentialChanged(t.Context(), repochange.Event{
		ProjectDir: root, Kind: repochange.WorktreeChanged, Paths: []string{"locked/.env"},
		EpochBootID: ep2.BootID, WorktreeEpoch: ep2.Value,
	})
	if err := awaitCredentials(t.Context(), files); err == nil {
		t.Fatal("permission-denied delta scan succeeded silently instead of failing closed")
	}
}
