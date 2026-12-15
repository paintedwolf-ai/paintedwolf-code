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

func publishCI03StreamChange(ctx context.Context, rootDir, rel string, kind repochange.WorktreeChangeKind, credStream bool) {
	ch := []repochange.WorktreeChange{{Path: rel, Kind: kind}}
	if credStream {
		repochange.NotifyCredentialChangesDebouncedWithCause(ctx, rootDir, ch, repochange.SourceWatcher, repochange.CauseWatcherEvent)
		return
	}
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

			// Prove both requests actually joined B (r2) after observing A (r1).
			var bWaiters atomic.Int64
			bothJoinedB := make(chan struct{})
			var bothJoinedOnce sync.Once
			files.index.onWait = func(rootID, _ string) {
				if rootID == "r2" && bWaiters.Add(1) >= 2 {
					bothJoinedOnce.Do(func() { close(bothJoinedB) })
				}
			}
			bStepOK := make(chan struct{})
			var bStepOnce sync.Once
			files.index.onStep = func(rec credentialStepRecord) {
				if rec.RootID == "r2" && rec.SelectedScope == scopeDelta && rec.Result == observability.PhaseResultOK {
					bStepOnce.Do(func() { close(bStepOK) })
				}
			}
			var postBRechecks atomic.Int64
			bothRecheckedAfterB := make(chan struct{})
			var bothRecheckedOnce sync.Once
			var bReleased atomic.Bool
			files.index.onSampleCurrent = func(rootID string) {
				if bReleased.Load() && rootID == "r1" && postBRechecks.Add(1) >= 2 {
					bothRecheckedOnce.Do(func() { close(bothRecheckedAfterB) })
				}
			}

			testutil.FailErr(t, "write B/trigger.txt", os.WriteFile(filepath.Join(rootB, "trigger.txt"), []byte("x\n"), 0o600))
			publishCI03StreamChange(t.Context(), rootB, "trigger.txt", repochange.WorktreeChangeStructural, false)
			testutil.AwaitClosed(t, "B delta held in onScan", atBScan)

			provDone := make(chan error, 1)
			go func() {
				_, err := provider.Complete(t.Context(), modelcall.CompletionRequest{
					Model: "claude-opus-4-7",
					Debug: modelcall.RequestDebug{ProjectID: "proj-1", SessionID: "s-ci03-ab", RootSessionID: "s-ci03-ab"},
					Messages: []api.Message{{
						Role: api.MessageRoleUser, Content: "Check rotated secret rotated-new-v2-9922 payload-ok",
					}},
				})
				provDone <- err
			}()
			cmdDone := make(chan error, 1)
			go func() {
				_, err := f.Invoke(t, t.Context(), "command", map[string]any{"command": `printf "ab-ok\n"`}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
					return f.Runtime.Executor.Invoke(ctx, "command", args, tc)
				})
				cmdDone <- err
			}()
			testutil.AwaitClosed(t, "command entered Await", cmdEnteredAwait)
			testutil.AwaitClosed(t, "both provider and command joined B after A", bothJoinedB)

			// Rotate A/deep/.env while both callers are waiting on B; hold A's refresh.
			testutil.FailErr(t, "rotate A/deep/.env v2", os.WriteFile(filepath.Join(rootA, "deep", ".env"), []byte("API_SECRET=rotated-new-v2-9922\n"), 0o600))
			publishCI03StreamChange(t.Context(), rootA, "deep/.env", repochange.WorktreeChangeContent, stream.credStream)
			testutil.AwaitClosed(t, "A rotated delta held in onScan", atADelta)

			// Release B, wait for B's step to succeed AND actually settle on root r2,
			// and confirm both callers rechecked projectCurrent on r1 without dispatching.
			bReleased.Store(true)
			releaseBOnce()
			testutil.AwaitClosed(t, "B delta step completed OK", bStepOK)
			awaitCI03RootSettled(t, files, "r2", func(r *credentialRoot) bool { return r.counts.scopeSteps >= 1 })
			testutil.AwaitClosed(t, "both callers rechecked projectCurrent after B settled", bothRecheckedAfterB)
			select {
			case err := <-provDone:
				t.Fatalf("provider dispatched stale success while A rotation held: err=%v sent=%d", err, sent.Load())
			case err := <-cmdDone:
				t.Fatalf("command dispatched stale success while A rotation held: err=%v invoked=%d", err, cmdInvoked.Load())
			default:
			}
			if sent.Load() != 0 || cmdInvoked.Load() != 0 {
				t.Fatalf("premature recipient dispatch while A rotation held: http=%d cmd=%d", sent.Load(), cmdInvoked.Load())
			}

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
	baseStepOK := make(chan struct{})
	var baseStepOnce sync.Once
	files.index.onStep = func(rec credentialStepRecord) {
		if rec.SelectedScope == scopeWholeWalk && rec.Result == observability.PhaseResultOK {
			baseStepOnce.Do(func() { close(baseStepOK) })
		}
	}
	pubWaitEntered := make(chan struct{})
	var pubWaitOnce sync.Once
	files.index.onPubWait = func(stream string) {
		if stream == "shared" {
			pubWaitOnce.Do(func() { close(pubWaitEntered) })
		}
	}

	provDone := make(chan error, 1)
	go func() {
		_, err := provider.Complete(t.Context(), modelcall.CompletionRequest{
			Model: "claude-opus-4-7",
			Debug: modelcall.RequestDebug{ProjectID: "proj-1", SessionID: "s-ci03-single", RootSessionID: "s-ci03-single"},
			Messages: []api.Message{{
				Role: api.MessageRoleUser, Content: "Check rotated single-new-v2-8822 single-payload-ok",
			}},
		})
		provDone <- err
	}()
	testutil.AwaitClosed(t, "baseline read deep/.env v1 (after_observe)", atAfterObserve)

	cmdDone := make(chan error, 1)
	go func() {
		_, err := f.Invoke(t, t.Context(), "command", map[string]any{"command": `printf "single-ok\n"`}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			return f.Runtime.Executor.Invoke(ctx, "command", args, tc)
		})
		cmdDone <- err
	}()
	testutil.AwaitClosed(t, "command entered Await", cmdEnteredAwait)

	// Rotate deep/.env AFTER it was already observed by baseline, while debouncer holds delivery.
	testutil.FailErr(t, "rotate deep/.env v2", os.WriteFile(filepath.Join(rootA, "deep", ".env"), []byte("API_SECRET=single-new-v2-8822\n"), 0o600))
	publishCI03StreamChange(t.Context(), rootA, "deep/.env", repochange.WorktreeChangeContent, false)

	// Release baseline, wait for it to succeed AND actually settle on root r1,
	// and confirm the runner advanced into publication_wait for the undelivered rotation.
	releaseObsOnce()
	testutil.AwaitClosed(t, "prior baseline step completed OK", baseStepOK)
	awaitCI03RootSettled(t, files, "r1", func(r *credentialRoot) bool { return r.ready && r.counts.baselinePasses == 1 })
	testutil.AwaitClosed(t, "runner entered publication_wait for undelivered rotation", pubWaitEntered)
	select {
	case err := <-provDone:
		t.Fatalf("provider dispatched stale success with undelivered post-cut rotation: err=%v", err)
	case err := <-cmdDone:
		t.Fatalf("command dispatched stale success with undelivered post-cut rotation: err=%v", err)
	default:
	}
	if sent.Load() != 0 || cmdInvoked.Load() != 0 {
		t.Fatalf("premature dispatch before post-cut rotation flushed: http=%d cmd=%d", sent.Load(), cmdInvoked.Load())
	}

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
	publishCI03StreamChange(t.Context(), rootA, "deep/.env", repochange.WorktreeChangeContent, false)

	cancelCtx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	err := awaitCredentials(cancelCtx, files)
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled await with undelivered rotation = %v, want context cancellation", err)
	}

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
		rootInfo, err := os.Lstat(rootA)
		testutil.FailErr(t, "lstat rootA", err)

		if verifyStructuralIrrelevant(rootA, rootInfo, []string{"esc/target.txt"}) {
			t.Fatal("anchored structural probe accepted path through intermediate symlink")
		}
		// Replace rootA with a fresh directory (new inode) -> must reject even for ENOENT leaf.
		testutil.FailErr(t, "remove rootA", os.RemoveAll(rootA))
		testutil.FailErr(t, "recreate rootA", os.MkdirAll(rootA, 0o755))
		if verifyStructuralIrrelevant(rootA, rootInfo, []string{"missing.txt"}) {
			t.Fatal("anchored structural probe accepted ENOENT on replaced root identity")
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

		// Inject coverage loss during the unlocked structural probe window -> must reject and fail.
		files.index.onAfterStructuralProbe = func(string) { faulted.Store(true) }
		publishCI03StreamChange(t.Context(), rootA, "unrelated.txt", repochange.WorktreeChangeStructural, false)
		err := awaitCredentials(t.Context(), files)
		if err == nil || !strings.Contains(err.Error(), "coverage") {
			t.Fatalf("unlocked-window coverage loss = %v, want coverage error", err)
		}
		files.index.onAfterStructuralProbe = nil
		restoreDebounce()
	})

	t.Run("unlocked-window root replacement rejected", func(t *testing.T) {
		repochangetest.Acquire(t)
		restoreDebounce := sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Hour))
		t.Cleanup(restoreDebounce)

		rootA := gitrepo.CanonicalDir(t.TempDir())
		testutil.FailErr(t, "write unrelated.txt", os.WriteFile(filepath.Join(rootA, "unrelated.txt"), []byte("x\n"), 0o600))
		files := setupCI03StaleAdmissionIndex(t, rootA)
		testutil.FailErr(t, "baseline", awaitCredentials(t.Context(), files))

		var replacedOnce sync.Once
		files.index.onAfterStructuralProbe = func(string) {
			replacedOnce.Do(func() {
				_ = os.RemoveAll(rootA)
				_ = os.MkdirAll(filepath.Join(rootA, "deep"), 0o755)
				_ = os.WriteFile(filepath.Join(rootA, "deep", ".env"), []byte("API_SECRET=replaced-root-secret-6611\n"), 0o600)
			})
		}
		publishCI03StreamChange(t.Context(), rootA, "unrelated.txt", repochange.WorktreeChangeStructural, false)
		blockCtx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
		defer cancel()
		if err := awaitCredentials(blockCtx, files); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("unlocked-window root replacement = %v, want DeadlineExceeded (must reject stale proof)", err)
		}
		files.index.onAfterStructuralProbe = nil
		restoreDebounce()
		testutil.FailErr(t, "re-admit replaced root", awaitCredentials(t.Context(), files))
		var found bool
		for _, v := range files.harvest.FileValues("proj-1") {
			if v.Secret() == "replaced-root-secret-6611" {
				found = true
			}
		}
		if !found {
			t.Fatal("secret in replaced root was not harvested after recovery")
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
		publishCI03StreamChange(t.Context(), rootA, "status.md", repochange.WorktreeChangeContent, false)
		publishCI03StreamChange(t.Context(), rootA, "unrelated.txt", repochange.WorktreeChangeStructural, false)

		okCtx, cancelOK := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancelOK()
		testutil.FailErr(t, "proven unrelated churn must converge", awaitCredentials(okCtx, files))

		testutil.FailErr(t, "mkdir newdir", os.MkdirAll(filepath.Join(rootA, "newdir"), 0o755))
		publishCI03StreamChange(t.Context(), rootA, "newdir", repochange.WorktreeChangeStructural, false)
		blockCtx, cancelBlock := context.WithTimeout(t.Context(), 80*time.Millisecond)
		defer cancelBlock()
		if err := awaitCredentials(blockCtx, files); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("undelivered new directory = %v, want DeadlineExceeded (must block)", err)
		}
		restoreDebounce()
		testutil.FailErr(t, "newdir converges after flush", awaitCredentials(t.Context(), files))
	})
}
