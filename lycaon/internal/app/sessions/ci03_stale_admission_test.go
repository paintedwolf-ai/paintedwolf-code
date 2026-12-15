package sessions

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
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
			// Establish baseline on A only first; then trigger a fresh scan on B.
			testutil.FailErr(t, "initial baseline A+B", awaitCredentials(t.Context(), files))

			cmdEnteredAwait := configureCI03A4CommandFixture(t, f, files)
			var withhold atomic.Bool
			admitted := make(chan struct{})
			provider, sent := replayProvider(t, files, admitted, &withhold)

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

			// Trigger B delta and hold it so Await observes A current first, then waits on B.
			testutil.FailErr(t, "write B/trigger.txt", os.WriteFile(filepath.Join(rootB, "trigger.txt"), []byte("x\n"), 0o600))
			publishCI03StreamChange(t.Context(), rootB, "trigger.txt", repochange.WorktreeChangeStructural, false)
			testutil.AwaitClosed(t, "B delta held in onScan", atBScan)

			// Start both real recipients (provider HTTP + programtest command) while B is held.
			provDone := make(chan error, 1)
			go func() {
				_, err := provider.Complete(t.Context(), modelcall.CompletionRequest{
					Model: "claude-opus-4-7",
					Debug: modelcall.RequestDebug{ProjectID: "proj-1", SessionID: "s-ci03-ab", RootSessionID: "s-ci03-ab"},
					Messages: []api.Message{{
						Role: api.MessageRoleUser, Content: "Check rotated secret rotated-new-v2-9922",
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

			// Rotate A/deep/.env while B is held; A's new delta is held in onScan.
			testutil.FailErr(t, "rotate A/deep/.env v2", os.WriteFile(filepath.Join(rootA, "deep", ".env"), []byte("API_SECRET=rotated-new-v2-9922\n"), 0o600))
			publishCI03StreamChange(t.Context(), rootA, "deep/.env", repochange.WorktreeChangeContent, stream.credStream)
			testutil.AwaitClosed(t, "A rotated delta held in onScan", atADelta)

			// Release B: B completes, but A's rotated delta is still uncommitted.
			// Neither recipient may observe stale success or dispatch.
			releaseBOnce()
			select {
			case err := <-provDone:
				t.Fatalf("provider dispatched stale success while A rotation held: err=%v sent=%d", err, sent.Load())
			case err := <-cmdDone:
				t.Fatalf("command dispatched stale success while A rotation held: err=%v", err)
			case <-time.After(150 * time.Millisecond):
			}
			if got := sent.Load(); got != 0 {
				t.Fatalf("provider sent %d requests while A rotation held, want 0", got)
			}

			// Release A's delta -> both recipients recover cleanly and the rotated secret is harvested/redacted.
			releaseAOnce()
			testutil.FailErr(t, "provider completion after A rotation", testutil.Receive(t, "provider done", provDone))
			testutil.FailErr(t, "command completion after A rotation", testutil.Receive(t, "command done", cmdDone))
			if got := sent.Load(); got != 1 {
				t.Fatalf("provider sent %d requests after recovery, want 1", got)
			}
			var foundRotated bool
			for _, v := range files.harvest.FileValues("proj-1") {
				if v.Secret() == "rotated-new-v2-9922" {
					foundRotated = true
				}
			}
			if !foundRotated {
				t.Fatal("rotated secret rotated-new-v2-9922 was not harvested after recovery")
			}
		})
	}
}

func TestCI03SingleRootPostCutRotationUndeliveredBlocksBothRecipients(t *testing.T) {
	repochangetest.Acquire(t)
	restoreDebounce := sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Hour))
	t.Cleanup(restoreDebounce)
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())

	f := programtest.New(t, programtest.Options{})
	rootA := gitrepo.CanonicalDir(f.Dir)
	testutil.FailErr(t, "mkdir deep", os.MkdirAll(filepath.Join(rootA, "deep"), 0o755))
	testutil.FailErr(t, "write deep/.env v1", os.WriteFile(filepath.Join(rootA, "deep", ".env"), []byte("API_SECRET=single-old-v1-8811\n"), 0o600))

	files := setupCI03StaleAdmissionIndex(t, rootA)
	cmdEnteredAwait := configureCI03A4CommandFixture(t, f, files)
	var withhold atomic.Bool
	admitted := make(chan struct{})
	provider, sent := replayProvider(t, files, admitted, &withhold)

	atBaseline, releaseBaseline := make(chan struct{}), make(chan struct{})
	releaseBaseOnce := sync.OnceFunc(func() { close(releaseBaseline) })
	t.Cleanup(releaseBaseOnce)
	var holdBaseOnce sync.Once
	files.index.onScan = func(_, rel string) {
		if rel == "." {
			holdBaseOnce.Do(func() { close(atBaseline); <-releaseBaseline })
		}
	}

	provDone := make(chan error, 1)
	go func() {
		_, err := provider.Complete(t.Context(), modelcall.CompletionRequest{
			Model: "claude-opus-4-7",
			Debug: modelcall.RequestDebug{ProjectID: "proj-1", SessionID: "s-ci03-single", RootSessionID: "s-ci03-single"},
			Messages: []api.Message{{
				Role: api.MessageRoleUser, Content: "Check rotated single-new-v2-8822",
			}},
		})
		provDone <- err
	}()
	testutil.AwaitClosed(t, "baseline scan entered", atBaseline)

	cmdDone := make(chan error, 1)
	go func() {
		_, err := f.Invoke(t, t.Context(), "command", map[string]any{"command": `printf "single-ok\n"`}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			return f.Runtime.Executor.Invoke(ctx, "command", args, tc)
		})
		cmdDone <- err
	}()
	testutil.AwaitClosed(t, "command entered Await", cmdEnteredAwait)

	// Rotate deep/.env AFTER baseline cut while debounce is held (undelivered!).
	testutil.FailErr(t, "rotate deep/.env v2", os.WriteFile(filepath.Join(rootA, "deep", ".env"), []byte("API_SECRET=single-new-v2-8822\n"), 0o600))
	publishCI03StreamChange(t.Context(), rootA, "deep/.env", repochange.WorktreeChangeContent, false)

	// Release baseline: prior baseline settles, but post-cut rotation is still undelivered in debouncer.
	releaseBaseOnce()
	select {
	case err := <-provDone:
		t.Fatalf("provider dispatched stale success with undelivered post-cut rotation: err=%v", err)
	case err := <-cmdDone:
		t.Fatalf("command dispatched stale success with undelivered post-cut rotation: err=%v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if got := sent.Load(); got != 0 {
		t.Fatalf("provider sent %d requests before post-cut rotation flushed, want 0", got)
	}

	// Flush debouncer -> post-cut rotation delivers, scans, and both recipients complete with rotated value protected.
	restoreDebounce()
	testutil.FailErr(t, "provider completion after flush", testutil.Receive(t, "provider done", provDone))
	testutil.FailErr(t, "command completion after flush", testutil.Receive(t, "command done", cmdDone))
	var found bool
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == "single-new-v2-8822" {
			found = true
		}
	}
	if !found {
		t.Fatal("post-cut rotated secret single-new-v2-8822 was not harvested")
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

	// Queue undelivered credential rotation, then cancel caller context.
	testutil.FailErr(t, "rotate deep/.env", os.WriteFile(filepath.Join(rootA, "deep", ".env"), []byte("API_SECRET=ctrl-v2-7722\n"), 0o600))
	publishCI03StreamChange(t.Context(), rootA, "deep/.env", repochange.WorktreeChangeContent, false)

	cancelCtx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	err := awaitCredentials(cancelCtx, files)
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled await with undelivered rotation = %v, want context cancellation", err)
	}

	// Fault coverage while rotation is pending -> Await must fail, never return nil.
	faulted.Store(true)
	restoreDebounce()
	failErr := awaitCredentials(t.Context(), files)
	if failErr == nil || !strings.Contains(failErr.Error(), "coverage") {
		t.Fatalf("faulted await = %v, want coverage error", failErr)
	}
}

func TestCI03ProvenUnrelatedChurnConvergesAndNewDirBlocks(t *testing.T) {
	repochangetest.Acquire(t)
	restoreDebounce := sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Hour))
	t.Cleanup(restoreDebounce)

	rootA := gitrepo.CanonicalDir(t.TempDir())
	testutil.FailErr(t, "write status.md", os.WriteFile(filepath.Join(rootA, "status.md"), []byte("v1\n"), 0o600))
	files := setupCI03StaleAdmissionIndex(t, rootA)
	testutil.FailErr(t, "baseline", awaitCredentials(t.Context(), files))

	// Undelivered content-only + regular-file structural churn on non-credential paths converges immediately.
	testutil.FailErr(t, "update status.md", os.WriteFile(filepath.Join(rootA, "status.md"), []byte("v2\n"), 0o600))
	testutil.FailErr(t, "write unrelated.txt", os.WriteFile(filepath.Join(rootA, "unrelated.txt"), []byte("x\n"), 0o600))
	publishCI03StreamChange(t.Context(), rootA, "status.md", repochange.WorktreeChangeContent, false)
	publishCI03StreamChange(t.Context(), rootA, "unrelated.txt", repochange.WorktreeChangeStructural, false)

	okCtx, cancelOK := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancelOK()
	testutil.FailErr(t, "proven unrelated churn must converge", awaitCredentials(okCtx, files))

	// Creating a new directory in debouncer cannot be proven irrelevant -> must block until flushed.
	testutil.FailErr(t, "mkdir newdir", os.MkdirAll(filepath.Join(rootA, "newdir"), 0o755))
	publishCI03StreamChange(t.Context(), rootA, "newdir", repochange.WorktreeChangeStructural, false)
	blockCtx, cancelBlock := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancelBlock()
	if err := awaitCredentials(blockCtx, files); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("undelivered new directory = %v, want DeadlineExceeded (must block)", err)
	}
	restoreDebounce()
	testutil.FailErr(t, "newdir converges after flush", awaitCredentials(t.Context(), files))
}
