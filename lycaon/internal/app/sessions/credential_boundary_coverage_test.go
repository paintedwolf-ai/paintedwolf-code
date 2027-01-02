package sessions

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/httpaction/httpactiontest"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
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
	matcher, err := secretmatch.BuildMatcher()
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

// A credential inside a nested checkout, a generated folder or a dependency
// folder is read again when it changes, without another full pass, and what was
// read decides what a recipient gets.
func TestCredentialRotationInsideExcludedFoldersReachesRecipients(t *testing.T) {
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
	targets := []boundaryRotationTarget{
		{
			name:    "nested_git_file",
			rel:     "nested-file/.env",
			initial: "seam-nested-file-init-1111",
			rotated: "seam-nested-file-rot-2222",
			setup: func(t *testing.T, root string) {
				dir := filepath.Join(root, "nested-file")
				testutil.FailErr(t, "mkdir nested-file", os.MkdirAll(dir, 0o755))
				testutil.FailErr(t, "write nested .git file", os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: ../.git/worktrees/nested-file\n"), 0o600))
			},
		},
		{
			name:    "nested_git_dir",
			rel:     "nested-dir/.env",
			initial: "seam-nested-dir-init-1111",
			rotated: "seam-nested-dir-rot-2222",
			setup: func(t *testing.T, root string) {
				testutil.FailErr(t, "mkdir nested-dir/.git", os.MkdirAll(filepath.Join(root, "nested-dir", ".git"), 0o755))
			},
		},
		{
			name:    "build",
			rel:     "build/.env",
			initial: "seam-build-init-1111",
			rotated: "seam-build-rot-2222",
			setup: func(t *testing.T, root string) {
				testutil.FailErr(t, "mkdir build", os.MkdirAll(filepath.Join(root, "build"), 0o755))
			},
		},
		{
			name:    "node_modules",
			rel:     "node_modules/pkg/.env",
			initial: "seam-node-modules-init-1111",
			rotated: "seam-node-modules-rot-2222",
			setup: func(t *testing.T, root string) {
				testutil.FailErr(t, "mkdir node_modules/pkg", os.MkdirAll(filepath.Join(root, "node_modules", "pkg"), 0o755))
			},
		},
		{
			name:    "venv",
			rel:     ".venv/.env",
			initial: "seam-venv-init-1111",
			rotated: "seam-venv-rot-2222",
			setup: func(t *testing.T, root string) {
				testutil.FailErr(t, "mkdir .venv", os.MkdirAll(filepath.Join(root, ".venv"), 0o755))
			},
		},
		{
			name:    "root_control",
			rel:     ".env",
			initial: "seam-root-ctrl-init-1111",
			rotated: "seam-root-ctrl-rot-2222",
		},
	}

	for _, tc := range targets {
		if tc.setup != nil {
			tc.setup(t, root)
		}
		testutil.FailErr(t, "write initial "+tc.name, os.WriteFile(filepath.Join(root, filepath.FromSlash(tc.rel)), []byte("TOKEN="+tc.initial+"\n"), 0o600))
	}

	testutil.FailErr(t, "first read", awaitCredentials(t.Context(), files))
	for _, tc := range targets {
		if !activeCredentialSecrets(files, "proj-1")[tc.initial] {
			t.Fatalf("first read missed the value in %s", tc.name)
		}
		testutil.FailErr(t, "rotate "+tc.name, os.WriteFile(filepath.Join(root, filepath.FromSlash(tc.rel)), []byte("TOKEN="+tc.rotated+"\n"), 0o600))
		if current, err := files.Current(t.Context(), "proj-1"); err != nil || current {
			t.Fatalf("Current() = (%v, %v) after rotating %s, want (false, nil)", current, err, tc.name)
		}
		testutil.FailErr(t, "admit after rotating "+tc.name, awaitCredentials(t.Context(), files))
		if active := activeCredentialSecrets(files, "proj-1"); !active[tc.rotated] || active[tc.initial] {
			t.Fatalf("admission does not screen the rotated value in %s", tc.name)
		}
	}
	if got := rootCounters(files, "proj-1", "r1").Passes; got != 1 {
		t.Fatalf("rotations caused %d full passes, want 1", got)
	}

	matcher := buildTestSecretMatcher(t, files, "proj-1")
	assertScreenedProviderRecipientControl(t, files, matcher, "seam-build-rot-2222", "ordinary-control-text")
	assertControlledToolRecipientControl(t, root, files, matcher, "seam-build-rot-2222", "ordinary-control-text")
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

	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, []sandbox.ToolProfile{{ID: "implement", Tools: map[string]bool{"http_request": true, "skills_read": true}}})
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
	testutil.FailErr(t, "register probe", registry.Register("skills_read", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		probeRuns++
		return "ok", nil
	}))
	executor := toolexecution.NewExecutor(nil, registry, "implement")
	_, err = executor.Invoke(t.Context(), "http_request", map[string]any{
		"url": toolRecorder.URL, "method": "POST", "body_text": rotatedVal,
	}, tc)
	var refusal *toolrejection.ToolReject
	if outboundCards != 1 || !errors.As(err, &refusal) || refusal.Code != policycode.OutboundSecretDenied {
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
	if _, err := executor.Invoke(t.Context(), "skills_read", map[string]any{}, tc); err != nil || probeRuns != 1 {
		t.Fatalf("wait tool execution = %v (runs=%d), want nil (runs=1)", err, probeRuns)
	}
}

// A send that may not wait learns that its screening is out of date.
func TestCredentialRotationWithdrawsAScreenedBasis(t *testing.T) {
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
	envPath := filepath.Join(root, "build", ".env")
	testutil.FailErr(t, "create build", os.MkdirAll(filepath.Dir(envPath), 0o755))
	testutil.FailErr(t, "write credential", os.WriteFile(envPath, []byte("TOKEN=hold-init-1111\n"), 0o600))
	repochangetest.Settle(t, root)

	runtimeSec := &security.Runtime{CredentialFiles: files}
	screen := llm.NewModelSecretScreen(buildTestSecretMatcher(t, files, "proj-1"), func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
		return secretmatch.Resolution{Decision: secretmatch.SendRedacted}, nil
	})
	screen.SetManagedSecretEvidence(func(ctx context.Context, projectID, sessionID string) ([]secretmatch.Remembered, error) {
		return runtimeSec.ModelScreeningValuesForWait(ctx, tools.CredentialWait{ProjectID: projectID, SessionID: sessionID})
	})
	screen.SetManagedSecretEvidenceIfCurrent(runtimeSec.ModelScreeningValuesIfCurrent)
	dest := llm.ScreenDestination{ID: "provider"}
	req := modelcall.CompletionRequest{
		Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: "chat"},
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hello"}},
	}
	_, basis, err := screen.ScreenWithBasis(t.Context(), dest, "policy-v1", req)
	testutil.FailErr(t, "screen", err)
	if got := screen.FreshBasis(t.Context(), dest, "policy-v1", req, basis, false); got != llm.BasisUnchanged {
		t.Fatalf("basis before the rotation = %v, want BasisUnchanged", got)
	}
	testutil.FailErr(t, "rotate credential", os.WriteFile(envPath, []byte("TOKEN=hold-rot-2222\n"), 0o600))
	if got := screen.FreshBasis(t.Context(), dest, "policy-v1", req, basis, false); got != llm.BasisWouldWait {
		t.Fatalf("basis after the rotation = %v, want BasisWouldWait", got)
	}
}

func TestCredentialFolderReplacedByLinkRetiresItsValuesAndUnreadableFolderBlocks(t *testing.T) {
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

	testutil.FailErr(t, "await symlink replacement", awaitCredentials(t.Context(), files))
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

	if err := awaitCredentials(t.Context(), files); err == nil {
		t.Fatal("permission-denied scan succeeded silently instead of failing closed")
	}
}
