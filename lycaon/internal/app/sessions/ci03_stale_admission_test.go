package sessions

import (
	"context"
	"errors"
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
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func attachCI03Root(t *testing.T, files *credentialFiles, id, path string, isPrimary int64) {
	t.Helper()
	testutil.FailErr(t, "attach root "+id, files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
		ID: id, ProjectID: "proj-1", Path: path, Label: id, IsPrimary: isPrimary, AddedAt: "2026-01-01T00:00:00Z", Kind: "attached",
	}))
}

func setupCI03StaleAdmissionIndex(t *testing.T, roots ...string) *credentialFiles {
	t.Helper()
	files := credentialFilesFixture(t)
	for idx, r := range roots {
		var isPrimary int64
		if idx == 0 {
			isPrimary = 1
		}
		attachCI03Root(t, files, "r"+string(rune('1'+idx)), r, isPrimary)
	}
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 121}
	}
	files.index.register = func(context.Context, string) func() { return func() {} }
	files.startCredentialIndex()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		testutil.FailErr(t, "close index", files.closeCredentialIndex(ctx))
	})
	return files
}

func publishCI03StreamChange(ctx context.Context, rootDir, rel string, kind repochange.WorktreeChangeKind) {
	ch := []repochange.WorktreeChange{{Path: rel, Kind: kind}}
	repochange.NotifyWorktreeChangesDebouncedWithCause(ctx, rootDir, ch, repochange.SourceWatcher, repochange.CauseWatcherEvent)
}

func buildCI03ScreenedHTTPProvider(t *testing.T, files *credentialFiles) (modelcall.Provider, *atomic.Int64, func() string) {
	t.Helper()
	t.Setenv("LYCAON_LLM_MOCK", "0")
	t.Setenv("LYCAON_LLM_MANUAL", "0")
	var sent atomic.Int64
	var bodyMu sync.Mutex
	var lastBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodyMu.Lock()
		lastBody = string(raw)
		bodyMu.Unlock()
		sent.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_ci03","type":"message","role":"assistant","model":"claude-opus-4-7","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	t.Cleanup(srv.Close)

	raw := anthropic.New("anthropic", srv.URL+"/v1", "test-key", []modelinfo.Entry{{
		ID: "claude-opus-4-7", ContextLength: 200000, MaxTokens: 4096,
	}})
	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	testutil.FailErr(t, "build matcher", err)
	rt := &security.Runtime{CredentialFiles: files}
	_, err = rt.LoadMatcher(t.Context(), matcher)
	testutil.FailErr(t, "load matcher", err)
	matcher.SetFingerprinter(files.fp)
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		var values []secretmatch.HarvestedValue
		for _, value := range files.harvest.FileValues("proj-1") {
			values = append(values, secretmatch.HarvestedValue{
				Secret: value.Secret(), Name: value.Name, RuleID: value.RuleID, Source: value.Source,
			})
		}
		return values
	})
	screen := llm.NewModelSecretScreen(matcher, func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
		return secretmatch.Resolution{Decision: secretmatch.SendRedacted}, nil
	})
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
	testutil.FailErr(t, "register anthropic", reg.Register(raw))
	p, err := reg.Get("anthropic")
	testutil.FailErr(t, "get anthropic", err)
	return p, &sent, func() string {
		bodyMu.Lock()
		defer bodyMu.Unlock()
		return lastBody
	}
}

func configureCI03TrackedCommandFixture(t *testing.T, f *programtest.Fixture, files *credentialFiles) (<-chan struct{}, *atomic.Int64) {
	t.Helper()
	var cmdInvoked atomic.Int64
	testutil.FailErr(t, "register tracked command", f.Runtime.Registry.Register("command", func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		cmdInvoked.Add(1)
		return f.Runtime.Run(ctx, "command", args, tc)
	}))
	cmdEnteredAwait := make(chan struct{})
	var cmdAwaitOnce sync.Once
	cmdFiles := &awaitingSignalCredentialFiles{
		credentialFiles: files,
		onAwait:         func() { cmdAwaitOnce.Do(func() { close(cmdEnteredAwait) }) },
	}
	prevConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		if prevConfigure != nil {
			prevConfigure(tc)
		}
		tc.Identity.ProjectID = "proj-1"
		tc.Effects.CredentialFiles = cmdFiles
	}
	return cmdEnteredAwait, &cmdInvoked
}

func awaitCI03RootSettled(t *testing.T, files *credentialFiles, rootID string, check func(*credentialRoot) bool) {
	t.Helper()
	testutil.WaitFor(t, "root "+rootID+" settled cleanly", func() bool {
		files.index.mu.Lock()
		defer files.index.mu.Unlock()
		root := files.index.roots[credentialRootKey("proj-1", rootID)]
		if root == nil || root.applying || root.err != nil {
			return false
		}
		return check(root)
	})
}

func awaitCI03BothRenewedWaits(
	t *testing.T,
	label string,
	provDone, cmdDone <-chan error,
	provRenewed, cmdRenewed <-chan struct{},
	sent, cmdInvoked *atomic.Int64,
) {
	t.Helper()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	var gotProv, gotCmd bool
	for !gotProv || !gotCmd {
		var pCh, cCh <-chan struct{}
		if !gotProv {
			pCh = provRenewed
		}
		if !gotCmd {
			cCh = cmdRenewed
		}
		select {
		case err := <-provDone:
			t.Fatalf("%s: premature provider return while A rotation held: err=%v http=%d cmd=%d", label, err, sent.Load(), cmdInvoked.Load())
		case err := <-cmdDone:
			t.Fatalf("%s: premature command return while A rotation held: err=%v http=%d cmd=%d", label, err, sent.Load(), cmdInvoked.Load())
		case <-pCh:
			gotProv = true
		case <-cCh:
			gotCmd = true
		case <-deadline.C:
			t.Fatalf("%s: setup timeout waiting for renewed wait on r1 (provRenewed=%v cmdRenewed=%v http=%d cmd=%d)", label, gotProv, gotCmd, sent.Load(), cmdInvoked.Load())
		}
	}
	if sent.Load() != 0 || cmdInvoked.Load() != 0 {
		t.Fatalf("%s: premature recipient dispatch while A rotation held: http=%d cmd=%d", label, sent.Load(), cmdInvoked.Load())
	}
}

func TestCI03MultiRootRotateAWhileWaitingOnBBlocksBothRecipients(t *testing.T) {
	for _, stream := range []struct {
		name       string
		credStream bool
	}{
		{name: "shared-stream", credStream: false},
		{name: "credential-stream", credStream: true},
	} {
		t.Run(stream.name, func(t *testing.T) {
			repochangetest.Acquire(t)
			t.Cleanup(sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Millisecond)))
			t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())

			f := programtest.New(t, programtest.Options{})
			rootA := gitrepo.CanonicalDir(f.Dir)
			rootB := gitrepo.CanonicalDir(t.TempDir())
			testutil.FailErr(t, "mkdir A/deep", os.MkdirAll(filepath.Join(rootA, "deep"), 0o755))
			testutil.FailErr(t, "write A/deep/.env v1", os.WriteFile(filepath.Join(rootA, "deep", ".env"), []byte("API_SECRET=rotated-old-v1-9911\n"), 0o600))
			testutil.FailErr(t, "write B/readme.md", os.WriteFile(filepath.Join(rootB, "readme.md"), []byte("ok\n"), 0o600))

			files := setupCI03StaleAdmissionIndex(t, rootA, rootB)
			if stream.credStream {
				// Use the real credential-only watcher registration on rootA so
				// rotating A/deep/.env flows through w.cred.debounce (debounced
				// credential-only stream) without synthetic global helpers.
				unregA := repochange.RegisterCredentialRoot(t.Context(), rootA)
				t.Cleanup(unregA)
				testutil.WaitFor(t, "real credential watcher complete on rootA", func() bool {
					return repochange.CredentialCoverage(rootA).Complete
				})
			}
			testutil.FailErr(t, "initial baseline A+B", awaitCredentials(t.Context(), files))

			cmdEnteredAwait, cmdInvoked := configureCI03TrackedCommandFixture(t, f, files)
			provider, sent, getBody := buildCI03ScreenedHTTPProvider(t, files)

			atBScan, releaseBScan := make(chan struct{}), make(chan struct{})
			releaseBOnce := sync.OnceFunc(func() { close(releaseBScan) })
			t.Cleanup(releaseBOnce)
			atADelta, releaseADelta := make(chan struct{}), make(chan struct{})
			releaseAOnce := sync.OnceFunc(func() { close(releaseADelta) })
			t.Cleanup(releaseAOnce)
			var holdBOnce, holdAOnce sync.Once
			files.index.onScan = func(rootPath, rel string) {
				if rootPath == rootB && rel == "trigger.txt" {
					holdBOnce.Do(func() { close(atBScan); <-releaseBScan })
				}
				if rootPath == rootA && rel == "deep/.env" {
					holdAOnce.Do(func() { close(atADelta); <-releaseADelta })
				}
			}

			// Prove both callers joined B (r2) after observing A (r1), and then
			// synchronize each caller individually on reaching a renewed wait on r1
			// after B settles.
			provJoinedB, cmdJoinedB := make(chan struct{}), make(chan struct{})
			provRenewedR1, cmdRenewedR1 := make(chan struct{}), make(chan struct{})
			var provJoinOnce, cmdJoinOnce, provRenewOnce, cmdRenewOnce sync.Once
			var bReleased atomic.Bool
			files.index.onAwaitWait = func(rootID, callID string) {
				if rootID == "r2" {
					switch callID {
					case "prov-caller":
						provJoinOnce.Do(func() { close(provJoinedB) })
					case "cmd-caller":
						cmdJoinOnce.Do(func() { close(cmdJoinedB) })
					}
				}
				if rootID == "r1" && bReleased.Load() {
					switch callID {
					case "prov-caller":
						provRenewOnce.Do(func() { close(provRenewedR1) })
					case "cmd-caller":
						cmdRenewOnce.Do(func() { close(cmdRenewedR1) })
					}
				}
			}
			bStepOK := make(chan struct{})
			var bStepOnce sync.Once
			files.index.onStep = func(rec credentialStepRecord) {
				if rec.RootID == "r2" && rec.SelectedScope == scopeDelta && rec.Result == observability.PhaseResultOK {
					bStepOnce.Do(func() { close(bStepOK) })
				}
			}

			testutil.FailErr(t, "write B/trigger.txt", os.WriteFile(filepath.Join(rootB, "trigger.txt"), []byte("x\n"), 0o600))
			publishCI03StreamChange(t.Context(), rootB, "trigger.txt", repochange.WorktreeChangeStructural)
			testutil.AwaitClosed(t, "B delta held in onScan", atBScan)

			provCtx := observability.WithCallIdentity(t.Context(), observability.CallIdentity{CallID: "prov-caller", Role: observability.CallRoleCoordinator})
			provDone := make(chan error, 1)
			go func() {
				_, err := provider.Complete(provCtx, modelcall.CompletionRequest{
					Model: "claude-opus-4-7",
					Debug: modelcall.RequestDebug{ProjectID: "proj-1", SessionID: "s-ci03-ab", RootSessionID: "s-ci03-ab", CallID: "prov-caller"},
					Messages: []api.Message{{
						Role: api.MessageRoleUser, Content: "Check rotated secret rotated-new-v2-9922 payload-ok",
					}},
				})
				provDone <- err
			}()
			cmdCtx := observability.WithCallIdentity(t.Context(), observability.CallIdentity{CallID: "cmd-caller", Role: observability.CallRoleTool})
			cmdDone := make(chan error, 1)
			go func() {
				_, err := f.Invoke(t, cmdCtx, "command", map[string]any{"command": `printf "ab-ok\n"`}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
					return f.Runtime.Executor.Invoke(ctx, "command", args, tc)
				})
				cmdDone <- err
			}()
			testutil.AwaitClosed(t, "command entered Await", cmdEnteredAwait)
			testutil.AwaitClosed(t, "provider joined B after A", provJoinedB)
			testutil.AwaitClosed(t, "command joined B after A", cmdJoinedB)

			// Rotate A/deep/.env while both callers are waiting on B; hold A's refresh.
			testutil.FailErr(t, "rotate A/deep/.env v2", os.WriteFile(filepath.Join(rootA, "deep", ".env"), []byte("API_SECRET=rotated-new-v2-9922\n"), 0o600))
			if !stream.credStream {
				publishCI03StreamChange(t.Context(), rootA, "deep/.env", repochange.WorktreeChangeContent)
			}
			testutil.AwaitClosed(t, "A rotated delta held in onScan", atADelta)

			// Release B, wait for B's step to settle, and synchronize EACH caller on
			// either premature return (immediate fail) or renewed wait on r1.
			bReleased.Store(true)
			releaseBOnce()
			testutil.AwaitClosed(t, "B delta step completed OK", bStepOK)
			awaitCI03RootSettled(t, files, "r2", func(r *credentialRoot) bool { return r.counts.scopeSteps >= 1 })
			awaitCI03BothRenewedWaits(t, "multi-root("+stream.name+")", provDone, cmdDone, provRenewedR1, cmdRenewedR1, sent, cmdInvoked)

			releaseAOnce()
			testutil.FailErr(t, "provider completion after A rotation", testutil.Receive(t, "provider done", provDone))
			testutil.FailErr(t, "command completion after A rotation", testutil.Receive(t, "command done", cmdDone))
			if sent.Load() != 1 || cmdInvoked.Load() != 1 {
				t.Fatalf("post-recovery recipient counts: http=%d cmd=%d, want 1 and 1", sent.Load(), cmdInvoked.Load())
			}
			body := getBody()
			if strings.Contains(body, "rotated-new-v2-9922") {
				t.Fatalf("serialized HTTP body leaked rotated secret: %s", body)
			}
			if !strings.Contains(body, "payload-ok") {
				t.Fatalf("serialized HTTP body missing positive payload control: %s", body)
			}
		})
	}
}

func TestCI03SingleRootPostCutRotationAfterObserveBlocksBothRecipients(t *testing.T) {
	repochangetest.Acquire(t)
	restoreDebounce := sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Hour))
	t.Cleanup(restoreDebounce)
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())

	f := programtest.New(t, programtest.Options{})
	rootA := gitrepo.CanonicalDir(f.Dir)
	testutil.FailErr(t, "mkdir deep", os.MkdirAll(filepath.Join(rootA, "deep"), 0o755))
	testutil.FailErr(t, "write deep/.env v1", os.WriteFile(filepath.Join(rootA, "deep", ".env"), []byte("API_SECRET=single-old-v1-8811\n"), 0o600))

	files := setupCI03StaleAdmissionIndex(t, rootA)
	cmdEnteredAwait, cmdInvoked := configureCI03TrackedCommandFixture(t, f, files)
	provider, sent, getBody := buildCI03ScreenedHTTPProvider(t, files)

	// Hold AFTER deep/.env v1 has been read (after_observe), BEFORE baseline settles.
	atAfterObserve, releaseAfterObserve := make(chan struct{}), make(chan struct{})
	releaseObsOnce := sync.OnceFunc(func() { close(releaseAfterObserve) })
	t.Cleanup(releaseObsOnce)
	var holdObsOnce sync.Once
	files.index.onAnchoredHook = func(stage, rel string) {
		if stage == "after_observe" && rel == "deep/.env" {
			holdObsOnce.Do(func() { close(atAfterObserve); <-releaseAfterObserve })
		}
	}
	provInitialWait, cmdInitialWait := make(chan struct{}), make(chan struct{})
	provRenewedWait, cmdRenewedWait := make(chan struct{}), make(chan struct{})
	var provInitOnce, cmdInitOnce, provRenewOnce, cmdRenewOnce sync.Once
	var baseReleased atomic.Bool
	files.index.onAwaitWait = func(rootID, callID string) {
		if rootID != "r1" {
			return
		}
		if !baseReleased.Load() {
			switch callID {
			case "prov-caller":
				provInitOnce.Do(func() { close(provInitialWait) })
			case "cmd-caller":
				cmdInitOnce.Do(func() { close(cmdInitialWait) })
			}
			return
		}
		switch callID {
		case "prov-caller":
			provRenewOnce.Do(func() { close(provRenewedWait) })
		case "cmd-caller":
			cmdRenewOnce.Do(func() { close(cmdRenewedWait) })
		}
	}
	baseStepOK := make(chan struct{})
	var baseStepOnce sync.Once
	files.index.onStep = func(rec credentialStepRecord) {
		if rec.SelectedScope == scopeWholeWalk && rec.Result == observability.PhaseResultOK {
			baseStepOnce.Do(func() { close(baseStepOK) })
		}
	}

	provCtx := observability.WithCallIdentity(t.Context(), observability.CallIdentity{CallID: "prov-caller", Role: observability.CallRoleCoordinator})
	provDone := make(chan error, 1)
	go func() {
		_, err := provider.Complete(provCtx, modelcall.CompletionRequest{
			Model: "claude-opus-4-7",
			Debug: modelcall.RequestDebug{ProjectID: "proj-1", SessionID: "s-ci03-single", RootSessionID: "s-ci03-single", CallID: "prov-caller"},
			Messages: []api.Message{{
				Role: api.MessageRoleUser, Content: "Check rotated single-new-v2-8822 single-payload-ok",
			}},
		})
		provDone <- err
	}()
	testutil.AwaitClosed(t, "baseline read deep/.env v1 (after_observe)", atAfterObserve)

	cmdCtx := observability.WithCallIdentity(t.Context(), observability.CallIdentity{CallID: "cmd-caller", Role: observability.CallRoleTool})
	cmdDone := make(chan error, 1)
	go func() {
		_, err := f.Invoke(t, cmdCtx, "command", map[string]any{"command": `printf "single-ok\n"`}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			return f.Runtime.Executor.Invoke(ctx, "command", args, tc)
		})
		cmdDone <- err
	}()
	testutil.AwaitClosed(t, "command entered Await", cmdEnteredAwait)
	testutil.AwaitClosed(t, "provider entered initial baseline wait", provInitialWait)
	testutil.AwaitClosed(t, "command entered initial baseline wait", cmdInitialWait)

	// Rotate deep/.env AFTER it was already observed by baseline, while debouncer holds delivery.
	testutil.FailErr(t, "rotate deep/.env v2", os.WriteFile(filepath.Join(rootA, "deep", ".env"), []byte("API_SECRET=single-new-v2-8822\n"), 0o600))
	publishCI03StreamChange(t.Context(), rootA, "deep/.env", repochange.WorktreeChangeContent)

	// Release baseline, wait for baseline to settle, and synchronize EACH caller
	// on either premature return (immediate fail) or renewed wait on r1.
	baseReleased.Store(true)
	releaseObsOnce()
	testutil.AwaitClosed(t, "prior baseline step completed OK", baseStepOK)
	awaitCI03RootSettled(t, files, "r1", func(r *credentialRoot) bool { return r.ready && r.counts.baselinePasses == 1 })
	awaitCI03BothRenewedWaits(t, "single-root-post-cut", provDone, cmdDone, provRenewedWait, cmdRenewedWait, sent, cmdInvoked)

	restoreDebounce()
	testutil.FailErr(t, "provider completion after flush", testutil.Receive(t, "provider done", provDone))
	testutil.FailErr(t, "command completion after flush", testutil.Receive(t, "command done", cmdDone))
	if sent.Load() != 1 || cmdInvoked.Load() != 1 {
		t.Fatalf("post-flush recipient counts: http=%d cmd=%d, want 1 and 1", sent.Load(), cmdInvoked.Load())
	}
	body := getBody()
	if strings.Contains(body, "single-new-v2-8822") {
		t.Fatalf("serialized HTTP body leaked post-cut rotated secret: %s", body)
	}
	if !strings.Contains(body, "single-payload-ok") {
		t.Fatalf("serialized HTTP body missing positive payload control: %s", body)
	}
}

func TestCI03StaleAdmissionCancelAndFailureControls(t *testing.T) {
	repochangetest.Acquire(t)
	restoreDebounce := sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Hour))
	t.Cleanup(restoreDebounce)

	rootA := gitrepo.CanonicalDir(t.TempDir())
	testutil.FailErr(t, "mkdir deep", os.MkdirAll(filepath.Join(rootA, "deep"), 0o755))
	testutil.FailErr(t, "write deep/.env", os.WriteFile(filepath.Join(rootA, "deep", ".env"), []byte("API_SECRET=ctrl-v1-7711\n"), 0o600))

	var faulted atomic.Bool
	files := setupCI03StaleAdmissionIndex(t, rootA)
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		if faulted.Load() {
			return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Faulted: true, Incarnation: 121}
		}
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 121}
	}
	testutil.FailErr(t, "baseline", awaitCredentials(t.Context(), files))

	testutil.FailErr(t, "rotate deep/.env", os.WriteFile(filepath.Join(rootA, "deep", ".env"), []byte("API_SECRET=ctrl-v2-7722\n"), 0o600))
	publishCI03StreamChange(t.Context(), rootA, "deep/.env", repochange.WorktreeChangeContent)

	assertCI03AwaitBlocksUntilCanceled(t, files, "canceled await with undelivered rotation")

	faulted.Store(true)
	restoreDebounce()
	failErr := awaitCredentials(t.Context(), files)
	if failErr == nil || !strings.Contains(failErr.Error(), "coverage") {
		t.Fatalf("faulted await = %v, want coverage error", failErr)
	}
}

func TestCI03AnchoredStructuralProbeAndUnlockedWindowControls(t *testing.T) {
	t.Run("intermediate symlink escape and replaced root rejected", func(t *testing.T) {
		rootA := gitrepo.CanonicalDir(t.TempDir())
		outside := gitrepo.CanonicalDir(t.TempDir())
		testutil.FailErr(t, "write outside file", os.WriteFile(filepath.Join(outside, "target.txt"), []byte("x\n"), 0o600))
		testutil.FailErr(t, "symlink escape dir", os.Symlink(outside, filepath.Join(rootA, "esc")))
		anchor := openPinnedRootAnchor(rootA)
		if anchor == nil {
			t.Fatal("openPinnedRootAnchor returned nil for live root")
		}
		t.Cleanup(anchor.releaseOwner)

		if verifyStructuralIrrelevant(rootA, nil, []string{"missing.txt"}) {
			t.Fatal("anchored structural probe accepted nil anchor")
		}
		if verifyStructuralIrrelevant(rootA, anchor, []string{"esc/target.txt"}) {
			t.Fatal("anchored structural probe accepted path through intermediate symlink")
		}
		// Control 1 (guaranteed different identity): move old root aside and recreate at rootA.
		movedAside := filepath.Join(t.TempDir(), "moved-root")
		testutil.FailErr(t, "rename rootA aside", os.Rename(rootA, movedAside))
		testutil.FailErr(t, "recreate rootA after rename", os.MkdirAll(rootA, 0o755))
		if verifyStructuralIrrelevant(rootA, anchor, []string{"missing.txt"}) {
			t.Fatal("anchored structural probe accepted ENOENT on renamed-and-replaced root")
		}
		// Control 2 (delete and immediate recreate while anchor stays live):
		// pinned anchor keeps the old directory identity alive across deletion.
		testutil.FailErr(t, "remove movedAside", os.RemoveAll(movedAside))
		testutil.FailErr(t, "remove replaced rootA", os.RemoveAll(rootA))
		testutil.FailErr(t, "recreate rootA after delete", os.MkdirAll(rootA, 0o755))
		if anchor.isClosed() || anchor.refCount() != 1 {
			t.Fatalf("pinned anchor state = closed:%v refs:%d, want live with 1 ref", anchor.isClosed(), anchor.refCount())
		}
		if verifyStructuralIrrelevant(rootA, anchor, []string{"missing.txt"}) {
			t.Fatal("anchored structural probe accepted ENOENT on deleted-and-recreated root")
		}
		// Prove owner retirement waits for an in-flight reader before closing.
		if !anchor.acquire() {
			t.Fatal("acquire on live anchor failed")
		}
		anchor.releaseOwner()
		if anchor.isClosed() || anchor.refCount() != 1 {
			t.Fatalf("anchor closed prematurely while reader held ref: closed=%v refs=%d", anchor.isClosed(), anchor.refCount())
		}
		anchor.release()
		if !anchor.isClosed() || anchor.refCount() != 0 {
			t.Fatalf("anchor did not close after last reader release: closed=%v refs=%d", anchor.isClosed(), anchor.refCount())
		}
	})

	t.Run("unlocked-window coverage loss and root replacement rejected", func(t *testing.T) {
		repochangetest.Acquire(t)
		restoreDebounce := sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Hour))
		t.Cleanup(restoreDebounce)

		rootA := gitrepo.CanonicalDir(t.TempDir())
		testutil.FailErr(t, "write unrelated.txt", os.WriteFile(filepath.Join(rootA, "unrelated.txt"), []byte("x\n"), 0o600))

		var faulted atomic.Bool
		files := setupCI03StaleAdmissionIndex(t, rootA)
		files.index.coverage = func(string) repochange.CredentialWatchCoverage {
			if faulted.Load() {
				return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Faulted: true, Incarnation: 121}
			}
			return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 121}
		}
		testutil.FailErr(t, "baseline", awaitCredentials(t.Context(), files))
		testutil.WaitFor(t, "baseline runner settled idle", func() bool {
			files.index.mu.Lock()
			defer files.index.mu.Unlock()
			r := files.index.roots[credentialRootKey("proj-1", "r1")]
			return r != nil && !r.running
		})
		files.index.mu.Lock()
		baselineJobSeq := files.index.roots[credentialRootKey("proj-1", "r1")].trace.jobSeq
		files.index.mu.Unlock()

		// Inject coverage loss during the unlocked structural probe window -> must
		// start no speculative publication waiter before the probe and fail closed.
		var probeRan atomic.Bool
		var probeSawRunning atomic.Bool
		var probeJobSeq atomic.Uint64
		files.index.onAfterStructuralProbe = func(string) {
			files.index.mu.Lock()
			if r := files.index.roots[credentialRootKey("proj-1", "r1")]; r != nil {
				probeSawRunning.Store(r.running)
				probeJobSeq.Store(r.trace.jobSeq)
			}
			files.index.mu.Unlock()
			probeRan.Store(true)
			faulted.Store(true)
		}
		publishCI03StreamChange(t.Context(), rootA, "unrelated.txt", repochange.WorktreeChangeStructural)
		guardCtx, guardCancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer guardCancel()
		err := awaitCredentials(guardCtx, files)
		if !probeRan.Load() {
			t.Fatal("structural probe did not execute before admission decision")
		}
		if probeSawRunning.Load() || probeJobSeq.Load() != baselineJobSeq {
			t.Fatalf("speculative runner started before structural probe: running=%v jobSeq=%d baselineJobSeq=%d",
				probeSawRunning.Load(), probeJobSeq.Load(), baselineJobSeq)
		}
		if err == nil || !strings.Contains(err.Error(), "coverage") {
			t.Fatalf("unlocked-window coverage loss = %v, want coverage error", err)
		}
		files.index.mu.Lock()
		settledJobSeq := files.index.roots[credentialRootKey("proj-1", "r1")].trace.jobSeq
		settledErr := files.index.roots[credentialRootKey("proj-1", "r1")].err
		files.index.mu.Unlock()
		if settledJobSeq <= baselineJobSeq || settledErr == nil {
			t.Fatalf("failed proof did not schedule repair and settle coverage failure: settledJobSeq=%d baselineJobSeq=%d err=%v",
				settledJobSeq, baselineJobSeq, settledErr)
		}
		files.index.onAfterStructuralProbe = nil
		restoreDebounce()
	})

	t.Run("unlocked-window root replacement rejected", func(t *testing.T) {
		for _, tc := range []ci03RootReplacementCase{
			{name: "guaranteed-different-identity-via-rename", deleteFirst: false, secret: "replaced-root-secret-6611", rotated: "replaced-root-rotated-6622"},
			{name: "delete-and-immediate-recreate-with-live-pin", deleteFirst: true, secret: "recycled-analog-secret-8833", rotated: "recycled-analog-rotated-8844"},
		} {
			t.Run(tc.name, func(t *testing.T) { runCI03UnlockedRootReplacementControl(t, tc) })
		}
	})

	t.Run("proven unrelated churn converges while new directory blocks", func(t *testing.T) {
		repochangetest.Acquire(t)
		restoreDebounce := sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Hour))
		t.Cleanup(restoreDebounce)

		rootA := gitrepo.CanonicalDir(t.TempDir())
		testutil.FailErr(t, "write status.md", os.WriteFile(filepath.Join(rootA, "status.md"), []byte("v1\n"), 0o600))
		files := setupCI03StaleAdmissionIndex(t, rootA)
		testutil.FailErr(t, "baseline", awaitCredentials(t.Context(), files))

		testutil.FailErr(t, "update status.md", os.WriteFile(filepath.Join(rootA, "status.md"), []byte("v2\n"), 0o600))
		testutil.FailErr(t, "write unrelated.txt", os.WriteFile(filepath.Join(rootA, "unrelated.txt"), []byte("x\n"), 0o600))
		publishCI03StreamChange(t.Context(), rootA, "status.md", repochange.WorktreeChangeContent)
		publishCI03StreamChange(t.Context(), rootA, "unrelated.txt", repochange.WorktreeChangeStructural)

		testutil.FailErr(t, "proven unrelated churn must converge", awaitCredentials(t.Context(), files))

		testutil.FailErr(t, "mkdir newdir", os.MkdirAll(filepath.Join(rootA, "newdir"), 0o755))
		publishCI03StreamChange(t.Context(), rootA, "newdir", repochange.WorktreeChangeStructural)
		assertCI03AwaitBlocksUntilCanceled(t, files, "undelivered new directory")
		restoreDebounce()
		testutil.FailErr(t, "newdir converges after flush", awaitCredentials(t.Context(), files))
	})
}

func assertCI03AwaitBlocksUntilCanceled(t *testing.T, files *credentialFiles, label string) {
	t.Helper()
	enteredWait := make(chan struct{})
	var enteredOnce sync.Once
	prev := files.index.onAwaitWait
	files.index.onAwaitWait = func(rootID, callID string) {
		if callID == "ci03-cancel-waiter" {
			enteredOnce.Do(func() { close(enteredWait) })
		}
		if prev != nil {
			prev(rootID, callID)
		}
	}
	defer func() { files.index.onAwaitWait = prev }()

	cancelCtx, cancel := context.WithCancel(observability.WithCallIdentity(t.Context(), observability.CallIdentity{
		CallID: "ci03-cancel-waiter",
		Role:   observability.CallRoleCoordinator,
	}))
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- awaitCredentials(cancelCtx, files)
	}()
	select {
	case <-enteredWait:
	case err := <-done:
		t.Fatalf("%s returned before entering wait: %v", label, err)
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not enter wait within hang guard", label)
	}
	select {
	case err := <-done:
		t.Fatalf("%s returned prematurely before cancellation: %v", label, err)
	default:
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("%s = %v, want context.Canceled", label, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not observe cancellation within hang guard", label)
	}
}

type ci03RootReplacementCase struct {
	name        string
	deleteFirst bool
	secret      string
	rotated     string
}

func runCI03UnlockedRootReplacementControl(t *testing.T, tc ci03RootReplacementCase) {
	t.Helper()
	repochangetest.Acquire(t)
	restoreDebounce := sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Hour))
	t.Cleanup(restoreDebounce)

	rootA := gitrepo.CanonicalDir(t.TempDir())
	testutil.FailErr(t, "write unrelated.txt", os.WriteFile(filepath.Join(rootA, "unrelated.txt"), []byte("x\n"), 0o600))
	files := setupCI03StaleAdmissionIndex(t, rootA)
	testutil.FailErr(t, "baseline", awaitCredentials(t.Context(), files))

	files.index.mu.Lock()
	origAnchor := files.index.roots[credentialRootKey("proj-1", "r1")].anchor
	files.index.mu.Unlock()
	if origAnchor == nil || origAnchor.isClosed() {
		t.Fatal("baseline root missing live pinned anchor")
	}

	var replacedOnce sync.Once
	var replaceErr error
	var anchorLiveDuringHook atomic.Bool
	movedAside := filepath.Join(t.TempDir(), "old-root")
	files.index.onAfterStructuralProbe = func(string) {
		replacedOnce.Do(func() {
			if tc.deleteFirst {
				if err := os.RemoveAll(rootA); err != nil {
					replaceErr = err
					return
				}
			} else {
				if err := os.Rename(rootA, movedAside); err != nil {
					replaceErr = err
					return
				}
			}
			if err := os.MkdirAll(filepath.Join(rootA, "deep"), 0o755); err != nil {
				replaceErr = err
				return
			}
			if err := os.WriteFile(filepath.Join(rootA, "deep", ".env"), []byte("API_SECRET="+tc.secret+"\n"), 0o600); err != nil {
				replaceErr = err
				return
			}
			anchorLiveDuringHook.Store(!origAnchor.isClosed() && origAnchor.refCount() >= 2)
		})
	}
	publishCI03StreamChange(t.Context(), rootA, "unrelated.txt", repochange.WorktreeChangeStructural)
	assertCI03AwaitBlocksUntilCanceled(t, files, "unlocked-window root replacement "+tc.name)
	testutil.FailErr(t, "replace root setup", replaceErr)
	if !anchorLiveDuringHook.Load() {
		t.Fatal("original pinned anchor was not live with an active reader ref during unlocked replacement")
	}

	files.index.onAfterStructuralProbe = nil
	restoreDebounce()
	testutil.FailErr(t, "re-admit replaced root", awaitCredentials(t.Context(), files))
	if !origAnchor.isClosed() || origAnchor.refCount() != 0 {
		t.Fatalf("retired original anchor not closed after replacement: closed=%v refs=%d", origAnchor.isClosed(), origAnchor.refCount())
	}
	files.index.mu.Lock()
	newAnchor := files.index.roots[credentialRootKey("proj-1", "r1")].anchor
	files.index.mu.Unlock()
	if newAnchor == nil || newAnchor == origAnchor || newAnchor.isClosed() {
		t.Fatal("replacement root did not acquire a distinct live pinned anchor")
	}
	if !harvestContainsSecret(files, "proj-1", tc.secret) {
		t.Fatalf("secret %q in replaced root was not harvested after recovery", tc.secret)
	}

	// Prove a subsequent rotation on the replacement root is observed and harvested.
	testutil.FailErr(t, "rotate replacement root secret", os.WriteFile(filepath.Join(rootA, "deep", ".env"), []byte("API_SECRET="+tc.rotated+"\n"), 0o600))
	publishCI03StreamChange(t.Context(), rootA, "deep/.env", repochange.WorktreeChangeContent)
	testutil.FailErr(t, "await replacement root rotation", awaitCredentials(t.Context(), files))
	if !harvestContainsSecret(files, "proj-1", tc.rotated) {
		t.Fatalf("rotated secret %q on replacement root was not harvested", tc.rotated)
	}

	// Prove ForgetProject and index close release anchors deterministically.
	testutil.FailErr(t, "forget project", files.ForgetProject(t.Context(), "proj-1"))
	if !newAnchor.isClosed() || newAnchor.refCount() != 0 {
		t.Fatalf("replacement anchor not closed after ForgetProject: closed=%v refs=%d", newAnchor.isClosed(), newAnchor.refCount())
	}
}

func harvestContainsSecret(files *credentialFiles, projectID, secret string) bool {
	for _, v := range files.harvest.FileValues(projectID) {
		if v.Secret() == secret {
			return true
		}
	}
	return false
}

func TestCI03PinnedRootReplacementRealWatcherContinuity(t *testing.T) {
	repochangetest.Acquire(t)
	t.Cleanup(sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Millisecond)))

	files := credentialFilesFixture(t)
	attachedRoot := attachCredentialRoot(t, files)
	root := gitrepo.CanonicalDir(attachedRoot)
	testutil.FailErr(t, "write initial .env", os.WriteFile(filepath.Join(root, ".env"), []byte("API_SECRET=real-watch-v1-1101\n"), 0o600))
	files.startCredentialIndex()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		testutil.FailErr(t, "close index", files.closeCredentialIndex(ctx))
	})

	initCtx, initCancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer initCancel()
	testutil.FailErr(t, "initial baseline await", awaitCredentials(initCtx, files))
	if !harvestContainsSecret(files, "proj-1", "real-watch-v1-1101") {
		t.Fatal("initial secret not harvested")
	}
	baselineCov := waitCI03CoverageComplete(t, attachedRoot, 0)

	files.index.mu.Lock()
	origAnchor := files.index.roots[credentialRootKey("proj-1", "r1")].anchor
	files.index.mu.Unlock()
	if origAnchor == nil || origAnchor.isClosed() {
		t.Fatal("missing live pinned anchor after baseline")
	}
	origRaw := origAnchor.rawHandle()
	if origRaw == nil {
		t.Fatal("missing underlying pinned handle on baseline anchor")
	}

	// Delete and immediately recreate the attached root while origAnchor is live.
	testutil.FailErr(t, "remove attached root", os.RemoveAll(root))
	testutil.FailErr(t, "recreate attached root", os.MkdirAll(root, 0o755))
	testutil.FailErr(t, "write replacement secret", os.WriteFile(filepath.Join(root, ".env"), []byte("API_SECRET=real-watch-v2-2202\n"), 0o600))

	if cur, err := files.Current(t.Context(), "proj-1"); err != nil || cur {
		t.Fatalf("Current() = (%v, %v), want (false, nil) after root replacement", cur, err)
	}

	// Re-admission replaces the root generation, rebinds watcher continuity on a
	// new incarnation, actually closes the retired *os.Root, and harvests v2.
	recCtx, recCancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer recCancel()
	testutil.FailErr(t, "recover replaced root", awaitCredentials(recCtx, files))
	if !origAnchor.isClosed() || origAnchor.refCount() != 0 {
		t.Fatalf("origAnchor not closed after real-watcher recovery: closed=%v refs=%d", origAnchor.isClosed(), origAnchor.refCount())
	}
	if _, statErr := origRaw.Stat(); statErr == nil {
		t.Fatal("retired pinned handle still open after replacement recovery")
	}
	if !harvestContainsSecret(files, "proj-1", "real-watch-v2-2202") {
		t.Fatal("replacement root secret not harvested after real-watcher recovery")
	}
	repCov := waitCI03CoverageComplete(t, attachedRoot, baselineCov.Incarnation)
	if repCov.Incarnation == baselineCov.Incarnation {
		t.Fatalf("replacement watcher reused old incarnation %d", baselineCov.Incarnation)
	}

	// Observe actual native watcher delivery (shared worktree stream for
	// root-level files or credential stream for boundary dirs) on a fresh
	// filename (.env.rotated) to distinguish it cleanly from any delayed
	// recreation events on .env (no manual Notify/NotifyCredential injection).
	var armRotation atomic.Bool
	rotObserved := make(chan struct{}, 1)
	onNativeEvent := func(_ context.Context, ev repochange.Event) {
		if !armRotation.Load() || ev.Source != repochange.SourceWatcher {
			return
		}
		if !sameCredentialRootDir(ev.ProjectDir, attachedRoot) && !sameCredentialRootDir(ev.ProjectDir, root) {
			return
		}
		for _, ch := range ev.Changes {
			if ch.Path == ".env.rotated" {
				select {
				case rotObserved <- struct{}{}:
				default:
				}
				return
			}
		}
	}
	t.Cleanup(repochange.RegisterObserver(onNativeEvent))
	t.Cleanup(repochange.RegisterCredentialObserver(onNativeEvent))

	armRotation.Store(true)
	testutil.FailErr(t, "write replacement root .env.rotated", os.WriteFile(filepath.Join(root, ".env.rotated"), []byte("API_SECRET=real-watch-v3-3303\n"), 0o600))
	select {
	case <-rotObserved:
	case <-time.After(15 * time.Second):
		t.Fatal("did not observe native credential-stream watcher event for .env.rotated on replacement root")
	}
	rotCtx, rotCancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer rotCancel()
	testutil.FailErr(t, "await subsequent rotation on replacement root", awaitCredentials(rotCtx, files))
	if !harvestContainsSecret(files, "proj-1", "real-watch-v3-3303") {
		t.Fatal("subsequent rotation secret on replacement root not harvested")
	}
}

func waitCI03CoverageComplete(t *testing.T, root string, rejectIncarnation uint64) repochange.CredentialWatchCoverage {
	t.Helper()
	deadline := time.NewTimer(15 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		cov := repochange.CredentialCoverage(root)
		if cov.Complete && (rejectIncarnation == 0 || cov.Incarnation != rejectIncarnation) {
			return cov
		}
		select {
		case <-deadline.C:
			t.Fatalf("credential coverage did not reach Complete (rejectIncarnation=%d): %+v", rejectIncarnation, cov)
		case <-ticker.C:
		}
	}
}

func TestCI03PinnedAnchorConcurrentPublishAndTimedOutClose(t *testing.T) {
	t.Run("concurrent admission does not clobber newer generation", func(t *testing.T) {
		repochangetest.Acquire(t)
		rootA := gitrepo.CanonicalDir(t.TempDir())
		files := setupCI03StaleAdmissionIndex(t, rootA)
		testutil.FailErr(t, "baseline", awaitCredentials(t.Context(), files))

		watchBefore := descriptors.Process().Snapshot().ByClass[descriptors.Watch]
		// Replace rootA so Caller A opens a candidate for generation 2, then
		// pause Caller A before publish while rootA is replaced AGAIN and Caller B
		// publishes generation 3.
		moved1 := filepath.Join(t.TempDir(), "gen1")
		testutil.FailErr(t, "move gen1 aside", os.Rename(rootA, moved1))
		testutil.FailErr(t, "mkdir gen2", os.MkdirAll(rootA, 0o755))

		pausedA := make(chan struct{})
		releaseA := make(chan struct{})
		unblockA := sync.OnceFunc(func() { close(releaseA) })
		t.Cleanup(unblockA)
		var pauseClaimed atomic.Bool
		files.index.onBeforeReconcilePublish = func(string) {
			if pauseClaimed.CompareAndSwap(false, true) {
				close(pausedA)
				<-releaseA
			}
		}
		doneA := make(chan error, 1)
		go func() {
			_, err := files.index.admit(t.Context(), "proj-1")
			doneA <- err
		}()
		select {
		case <-pausedA:
		case <-time.After(5 * time.Second):
			t.Fatal("caller A did not reach pre-publish barrier")
		}

		// Replace rootA a second time and let Caller B publish generation 3.
		moved2 := filepath.Join(t.TempDir(), "gen2")
		testutil.FailErr(t, "move gen2 aside", os.Rename(rootA, moved2))
		testutil.FailErr(t, "mkdir gen3", os.MkdirAll(rootA, 0o755))
		testutil.FailErr(t, "write gen3 secret", os.WriteFile(filepath.Join(rootA, ".env"), []byte("API_SECRET=gen3-winner-9911\n"), 0o600))
		_, errB := files.index.admit(t.Context(), "proj-1")
		testutil.FailErr(t, "caller B admit gen3", errB)

		files.index.mu.Lock()
		winnerRoot := files.index.roots[credentialRootKey("proj-1", "r1")]
		files.index.mu.Unlock()
		if winnerRoot == nil || winnerRoot.anchor == nil {
			t.Fatal("caller B did not publish generation 3 root")
		}
		winnerAnchor := winnerRoot.anchor

		unblockA()
		select {
		case errA := <-doneA:
			testutil.FailErr(t, "caller A admit after resume", errA)
		case <-time.After(5 * time.Second):
			t.Fatal("caller A did not finish after release")
		}
		files.index.onBeforeReconcilePublish = nil

		files.index.mu.Lock()
		currentRoot := files.index.roots[credentialRootKey("proj-1", "r1")]
		files.index.mu.Unlock()
		if currentRoot != winnerRoot || currentRoot.anchor != winnerAnchor || winnerAnchor.isClosed() {
			t.Fatal("stale caller A clobbered newer generation 3 root or closed its anchor")
		}
		if got := descriptors.Process().Snapshot().ByClass[descriptors.Watch]; got != watchBefore {
			t.Fatalf("watch descriptor count after losing candidate discard = %d, want %d", got, watchBefore)
		}
		testutil.FailErr(t, "await gen3 harvest", awaitCredentials(t.Context(), files))
		if !harvestContainsSecret(files, "proj-1", "gen3-winner-9911") {
			t.Fatal("generation 3 secret not harvested after concurrent admission")
		}
	})

	t.Run("timed-out close blocks late publication and releases handles", func(t *testing.T) {
		repochangetest.Acquire(t)
		watchBaseline := descriptors.Process().Snapshot().ByClass[descriptors.Watch]
		rootA := gitrepo.CanonicalDir(t.TempDir())
		files := setupCI03StaleAdmissionIndex(t, rootA)

		paused := make(chan struct{})
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		t.Cleanup(unblock)
		var claimed atomic.Bool
		files.index.onBeforeReconcilePublish = func(string) {
			if claimed.CompareAndSwap(false, true) {
				close(paused)
				<-release
			}
		}
		// Drive admission through the real tracked Await caller so work.Wait
		// actively observes the in-flight admission at the pre-publish barrier.
		awaitDone := make(chan error, 1)
		go func() {
			awaitDone <- awaitCredentials(t.Context(), files)
		}()
		select {
		case <-paused:
		case <-time.After(5 * time.Second):
			t.Fatal("tracked await admission did not reach pre-publish barrier")
		}

		// Close with an already-canceled context while tracked admission is
		// pinned at the barrier; work.Wait must report context.Canceled.
		expiredCtx, cancel := context.WithCancel(t.Context())
		cancel()
		closeErr := files.closeCredentialIndex(expiredCtx)
		if !errors.Is(closeErr, context.Canceled) {
			t.Fatalf("closeCredentialIndex(canceledCtx) = %v, want context.Canceled", closeErr)
		}

		unblock()
		select {
		case err := <-awaitDone:
			if err == nil {
				t.Fatal("tracked await unexpectedly authorized after closed index")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("paused tracked await did not exit after close")
		}

		files.index.mu.Lock()
		remaining := len(files.index.roots)
		files.index.mu.Unlock()
		if remaining != 0 {
			t.Fatalf("late publication installed %d roots after close, want 0", remaining)
		}
		if got := descriptors.Process().Snapshot().ByClass[descriptors.Watch]; got != watchBaseline {
			t.Fatalf("watch descriptor count after timed-out close = %d, want %d", got, watchBaseline)
		}

		// Verify retired owner rejects fresh reader acquisitions and actually closes *os.Root.
		a := openPinnedRootAnchor(rootA)
		if a == nil {
			t.Fatal("openPinnedRootAnchor returned nil")
		}
		raw := a.rawHandle()
		if !a.acquire() {
			t.Fatal("acquire on live anchor failed")
		}
		a.releaseOwner()
		if a.acquire() {
			t.Fatal("retired owner unexpectedly permitted a fresh reader acquisition")
		}
		a.release()
		if _, statErr := raw.Stat(); statErr == nil {
			t.Fatal("underlying pinned handle still open after final release")
		}
		if got := descriptors.Process().Snapshot().ByClass[descriptors.Watch]; got != watchBaseline {
			t.Fatalf("watch descriptor count after anchor release = %d, want %d", got, watchBaseline)
		}
	})
}

func (a *pinnedRootAnchor) isClosed() bool {
	if a == nil {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.closed
}

func (a *pinnedRootAnchor) refCount() int {
	if a == nil {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.refs
}

func (a *pinnedRootAnchor) rawHandle() pinnedRootHandle {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.handle
}
