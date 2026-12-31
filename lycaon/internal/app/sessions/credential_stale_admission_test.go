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
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func attachAdmissionRoot(t *testing.T, files *credentialFiles, id, path string, isPrimary int64) {
	t.Helper()
	testutil.FailErr(t, "attach root "+id, files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
		ID: id, ProjectID: "proj-1", Path: path, Label: id, IsPrimary: isPrimary, AddedAt: "2026-01-01T00:00:00Z", Kind: "attached",
	}))
}

func setupStaleAdmissionIndex(t *testing.T, roots ...string) *credentialFiles {
	t.Helper()
	files := credentialFilesFixture(t)
	for idx, r := range roots {
		var isPrimary int64
		if idx == 0 {
			isPrimary = 1
		}
		attachAdmissionRoot(t, files, "r"+string(rune('1'+idx)), r, isPrimary)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		testutil.FailErr(t, "close index", files.closeCredentialIndex(ctx))
	})
	return files
}

func buildAdmissionScreenedHTTPProvider(t *testing.T, files *credentialFiles) (modelcall.Provider, *atomic.Int64, func() string) {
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
		_, _ = w.Write([]byte(`{"id":"msg_admission","type":"message","role":"assistant","model":"claude-opus-4-7","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	t.Cleanup(srv.Close)

	raw := anthropic.New("anthropic", srv.URL+"/v1", "test-key", []modelinfo.Entry{{
		ID: "claude-opus-4-7", ContextLength: 200000, MaxTokens: 4096,
	}})
	// Keep this fixture private. LoadMatcher publishes a global capture
	// redactor and its matcher must not be reconfigured after publication.
	matcher := buildTestSecretMatcher(t, files, "proj-1")
	rt := &security.Runtime{CredentialFiles: files}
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

func configureAdmissionTrackedCommandFixture(t *testing.T, f *programtest.Fixture, files *credentialFiles) (<-chan struct{}, *atomic.Int64) {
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

func TestCredentialSingleRootPostCutRotationAfterObserveBlocksBothRecipients(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())

	f := programtest.New(t, programtest.Options{})
	rootA := gitrepo.CanonicalDir(f.Dir)
	testutil.FailErr(t, "mkdir deep", os.MkdirAll(filepath.Join(rootA, "deep"), 0o755))
	testutil.FailErr(t, "write deep/.env v1", os.WriteFile(filepath.Join(rootA, "deep", ".env"), []byte("API_SECRET=single-old-v1-8811\n"), 0o600))

	files := setupStaleAdmissionIndex(t, rootA)
	cmdEnteredAwait, cmdInvoked := configureAdmissionTrackedCommandFixture(t, f, files)
	provider, sent, getBody := buildAdmissionScreenedHTTPProvider(t, files)

	// Hold once deep/.env v1 has been read, before baseline settles.
	atAfterObserve, releaseAfterObserve := make(chan struct{}), make(chan struct{})
	releaseObsOnce := sync.OnceFunc(func() { close(releaseAfterObserve) })
	t.Cleanup(releaseObsOnce)
	var holdObsOnce sync.Once
	walkFSHooks{afterRead: func(rel string) {
		if rel == "deep/.env" {
			holdObsOnce.Do(func() { close(atAfterObserve); <-releaseAfterObserve })
		}
	}}.install(files.index)
	provInitialWait, cmdInitialWait := make(chan struct{}), make(chan struct{})
	var provInitOnce, cmdInitOnce sync.Once
	captureRedactedLogs(t).onPhase(observability.PhaseCredentialWait, observability.PhaseStateEntered, func(rec map[string]any) {
		if rec["root_id"] != "r1" {
			return
		}
		switch rec["call_id"] {
		case "prov-caller":
			provInitOnce.Do(func() { close(provInitialWait) })
		case "cmd-caller":
			cmdInitOnce.Do(func() { close(cmdInitialWait) })
		}
	})
	provCtx := observability.WithCallIdentity(t.Context(), observability.CallIdentity{CallID: "prov-caller", Role: observability.CallRoleCoordinator})
	provDone := make(chan error, 1)
	go func() {
		_, err := provider.Complete(provCtx, modelcall.CompletionRequest{
			Model: "claude-opus-4-7",
			Debug: modelcall.RequestDebug{ProjectID: "proj-1", SessionID: "s-admission-single", RootSessionID: "s-admission-single", CallID: "prov-caller"},
			Messages: []api.Message{{
				Role: api.MessageRoleUser, Content: "Check rotated single-new-v2-8822 single-payload-ok",
			}},
		})
		provDone <- err
	}()
	testutil.AwaitClosed(t, "baseline read deep/.env v1", atAfterObserve)

	cmdCtx := observability.WithCallIdentity(t.Context(), observability.CallIdentity{CallID: "cmd-caller", Role: observability.CallRoleCoordinator})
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

	// Rotate deep/.env AFTER it was already observed by baseline, before the baseline settles.
	testutil.FailErr(t, "rotate deep/.env v2", os.WriteFile(filepath.Join(rootA, "deep", ".env"), []byte("API_SECRET=single-new-v2-8822\n"), 0o600))

	// Neither recipient may dispatch before the held reread is released.
	if sent.Load() != 0 || cmdInvoked.Load() != 0 {
		t.Fatalf("recipient dispatched before reread released: http=%d cmd=%d", sent.Load(), cmdInvoked.Load())
	}
	select {
	case err := <-provDone:
		t.Fatalf("provider returned before reread released: %v", err)
	default:
	}
	select {
	case err := <-cmdDone:
		t.Fatalf("command returned before reread released: %v", err)
	default:
	}

	// Both callers asked for what is on disk, so neither may use the first read.
	releaseObsOnce()
	testutil.FailErr(t, "provider completion after the rotation", testutil.Receive(t, "provider done", provDone))
	testutil.FailErr(t, "command completion after the rotation", testutil.Receive(t, "command done", cmdDone))
	if sent.Load() != 1 || cmdInvoked.Load() != 1 {
		t.Fatalf("recipient counts: http=%d cmd=%d, want 1 and 1", sent.Load(), cmdInvoked.Load())
	}
	body := getBody()
	if strings.Contains(body, "single-new-v2-8822") {
		t.Fatalf("serialized HTTP body leaked post-cut rotated secret: %s", body)
	}
	if !strings.Contains(body, "single-payload-ok") {
		t.Fatalf("serialized HTTP body missing positive payload control: %s", body)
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

func TestCredentialPinnedRootReplacement(t *testing.T) {
	root := gitrepo.CanonicalDir(t.TempDir())
	testutil.FailErr(t, "write initial .env", os.WriteFile(filepath.Join(root, ".env"), []byte("API_SECRET=replaced-v1-1101\n"), 0o600))
	files := setupStaleAdmissionIndex(t, root)
	testutil.FailErr(t, "first read", awaitCredentials(t.Context(), files))
	files.index.mu.Lock()
	first := files.index.roots[credentialRootKey("proj-1", "r1")].anchor
	files.index.mu.Unlock()
	if first == nil || first.isClosed() || first.rawHandle() == nil {
		t.Fatal("missing live pinned anchor after the first read")
	}
	raw := first.rawHandle()

	testutil.FailErr(t, "remove root", os.RemoveAll(root))
	testutil.FailErr(t, "recreate root", os.MkdirAll(root, 0o755))
	testutil.FailErr(t, "write replacement secret", os.WriteFile(filepath.Join(root, ".env"), []byte("API_SECRET=replaced-v2-2202\n"), 0o600))
	if cur, err := files.Current(t.Context(), "proj-1"); err != nil || cur {
		t.Fatalf("Current() = (%v, %v), want (false, nil) after root replacement", cur, err)
	}

	testutil.FailErr(t, "recover replaced root", awaitCredentials(t.Context(), files))
	if !first.isClosed() || first.refCount() != 0 {
		t.Fatalf("first anchor not closed after recovery: closed=%v refs=%d", first.isClosed(), first.refCount())
	}
	if _, statErr := raw.Stat(); statErr == nil {
		t.Fatal("retired pinned handle still open after recovery")
	}
	if active := activeCredentialSecrets(files, "proj-1"); !active["replaced-v2-2202"] || active["replaced-v1-1101"] {
		t.Fatal("admission does not screen the replacement root")
	}
	testutil.FailErr(t, "add a file to the replacement root", os.WriteFile(filepath.Join(root, ".env.rotated"), []byte("API_SECRET=replaced-v3-3303\n"), 0o600))
	testutil.FailErr(t, "admit after the addition", awaitCredentials(t.Context(), files))
	if !activeCredentialSecrets(files, "proj-1")["replaced-v3-3303"] {
		t.Fatal("admission missed a change in the replacement root")
	}
}

func TestCredentialPinnedAnchorConcurrentPublishAndTimedOutClose(t *testing.T) {
	t.Run("concurrent admission does not clobber newer generation", func(t *testing.T) {
		rootA := gitrepo.CanonicalDir(t.TempDir())
		files := setupStaleAdmissionIndex(t, rootA)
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
		walkFSHooks{afterOpen: func(string) {
			if pauseClaimed.CompareAndSwap(false, true) {
				close(pausedA)
				<-releaseA
			}
		}}.install(files.index)
		doneA := make(chan error, 1)
		go func() {
			_, err := files.index.admit(t.Context(), "proj-1")
			doneA <- err
		}()
		testutil.AwaitClosed(t, "caller A reached the pre-publish barrier", pausedA)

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
		testutil.FailErr(t, "caller A admit after resume", testutil.Receive(t, "caller A finished after release", doneA))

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
		watchBaseline := descriptors.Process().Snapshot().ByClass[descriptors.Watch]
		rootA := gitrepo.CanonicalDir(t.TempDir())
		files := setupStaleAdmissionIndex(t, rootA)

		paused := make(chan struct{})
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		t.Cleanup(unblock)
		var claimed atomic.Bool
		walkFSHooks{afterOpen: func(string) {
			if claimed.CompareAndSwap(false, true) {
				close(paused)
				<-release
			}
		}}.install(files.index)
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
		a, err := openPinnedRootAnchor(descriptors.Process(), rootA)
		if err != nil {
			t.Fatalf("openPinnedRootAnchor refused a live root: %v", err)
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
