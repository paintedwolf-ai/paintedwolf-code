package sessions

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestCI06A2A4DuplicateNotificationsVsGenuineLossControl verifies:
//   - >=75 actual covered duplicate notifications IN ADDITION TO per-producer
//     and mixed churn add zero extra discovery walks.
//   - >=75 genuine loss notifications with distinct loss transitions stop after
//     2 invalidated repairs and dispatch ZERO HTTP requests to a real recipient
//     while degraded, then recover cleanly once coverage restores.
//   - Delayed single-stream publication with a post-cut rotation is never lost
//     and is redacted from the next serialized HTTP request.
func TestCI06A2A4DuplicateNotificationsVsGenuineLossControl(t *testing.T) {
	t.Run("75-actual-covered-duplicates-plus-churn-per-producer-and-mixed", func(t *testing.T) {
		files, root, _ := startCI02Fixture(t)
		t.Cleanup(sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Millisecond)))
		buildEightDirFixture(t, root)

		var scanCalls atomic.Int64
		files.index.onScan = func(_, _ string) { scanCalls.Add(1) }

		testutil.FailErr(t, "initial cold await", awaitCredentials(t.Context(), files))
		testutil.WaitFor(t, "credential watcher complete", func() bool { return repochange.CredentialCoverage(root).Complete })
		afterBaselineScans := scanCalls.Load()
		beforeCounters := rootCounters(files, "proj-1", "r1")
		if beforeCounters.BaselinePasses != 1 || beforeCounters.RepairPasses != 0 {
			t.Fatalf("initial counters = %+v, want baseline=1 repair=0", beforeCounters)
		}

		// Deliver 80 actual covered duplicate notifications PLUS 40 ordinary
		// content-only churn events across each producer alone and mixed.
		var duplicateCount, churnCount int
		for range 80 {
			repochange.NotifyCoverageResync(t.Context(), root)
			duplicateCount++
		}
		producers := []repochange.Source{repochange.SourceWatcher, repochange.SourceMutation, repochange.SourceGitHost}
		for _, src := range producers {
			for range 10 {
				repochange.Notify(t.Context(), repochange.Event{
					ProjectDir: root, Kind: repochange.WorktreeChanged, Source: src,
					Changes: []repochange.WorktreeChange{{Path: "status.md", Kind: repochange.WorktreeChangeContent}},
				})
				churnCount++
			}
		}
		for i := range 10 {
			repochange.Notify(t.Context(), repochange.Event{
				ProjectDir: root, Kind: repochange.WorktreeChanged, Source: producers[i%len(producers)],
				Changes: []repochange.WorktreeChange{{Path: "status.md", Kind: repochange.WorktreeChangeContent}},
			})
			churnCount++
		}
		if duplicateCount < 75 || churnCount < 40 {
			t.Fatalf("unexpected fixture counts: duplicates=%d churn=%d", duplicateCount, churnCount)
		}

		testutil.FailErr(t, "await after 80 covered duplicates + 40 churn", awaitCredentials(t.Context(), files))
		if got := scanCalls.Load(); got != afterBaselineScans {
			t.Fatalf("covered duplicates + churn caused extra walks: before=%d after=%d", afterBaselineScans, got)
		}
		afterCounters := rootCounters(files, "proj-1", "r1")
		if afterCounters.BaselinePasses != 1 || afterCounters.RepairPasses != 0 || afterCounters.EpochOnlySteps == 0 {
			t.Fatalf("counters = %+v, want baseline=1 repair=0 epochOnly>0", afterCounters)
		}
	})

	t.Run("75-genuine-loss-transitions-and-real-recipient-zero-dispatch", func(t *testing.T) {
		repochangetest.Acquire(t)
		t.Cleanup(sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Millisecond)))

		files := credentialFilesFixture(t)
		root := gitrepo.CanonicalDir(attachCredentialRoot(t, files))
		buildEightDirFixture(t, root)

		var lossEpoch, incarnation atomic.Uint64
		incarnation.Store(201)
		var injectLoss atomic.Bool
		files.index.coverage = func(string) repochange.CredentialWatchCoverage {
			return repochange.CredentialWatchCoverage{
				Watching: true, Registered: true, Complete: true,
				Incarnation: incarnation.Load(), LossEpoch: lossEpoch.Load(),
			}
		}
		files.startCredentialIndex()
		t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

		testutil.FailErr(t, "initial cold await", awaitCredentials(t.Context(), files))

		var bodyMu sync.Mutex
		var bodies []string
		coordSrv, coordCount := startCI04AnthropicBodyRecorder(t, func(body string) {
			bodyMu.Lock()
			bodies = append(bodies, body)
			bodyMu.Unlock()
		})
		coordProvider := buildCI06ScreenedAnthropicProvider(t, coordSrv.URL, files, nil, true)

		// Track genuine loss transitions separately from resync event count.
		var invalidatedWalks, genuineLossTransitions atomic.Int64
		injectLoss.Store(true)
		files.index.onScan = func(_, rel string) {
			if rel == "." && injectLoss.Load() {
				invalidatedWalks.Add(1)
				lossEpoch.Add(1)
				genuineLossTransitions.Add(1)
			}
		}
		lossEpoch.Add(1)
		genuineLossTransitions.Add(1)
		const lossEvents = 80
		for range lossEvents {
			repochange.Notify(t.Context(), repochange.Event{
				ProjectDir: root, Kind: repochange.WorktreeChanged, Source: repochange.SourceWatcher,
				Changes: []repochange.WorktreeChange{{Path: ".", Kind: repochange.WorktreeChangeResync}},
			})
		}

		req := modelcall.CompletionRequest{
			Model:    "claude-opus-4-7",
			Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: "sess-loss", RootSessionID: "sess-loss", CallID: "call-loss-1"},
			Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Degraded check synthetic-value-a-9901"}},
		}
		_, err := coordProvider.Complete(t.Context(), req)
		if !isCoverageFailure(err) {
			t.Fatalf("degraded provider Complete = %v, want coverage failure", err)
		}
		if coordCount.Load() != 0 {
			t.Fatalf("degraded admission dispatched %d HTTP requests, want 0", coordCount.Load())
		}
		if got := invalidatedWalks.Load(); got != maxInvalidatedRepairs {
			t.Fatalf("invalidated repair walks = %d, want %d", got, maxInvalidatedRepairs)
		}
		if got := genuineLossTransitions.Load(); got < int64(maxInvalidatedRepairs+1) {
			t.Fatalf("genuine loss transitions = %d, want >= %d", got, maxInvalidatedRepairs+1)
		}

		// Repeat degraded admission through real recipient: still zero dispatch and zero auto-restart.
		_, err2 := coordProvider.Complete(t.Context(), req)
		if !isCoverageFailure(err2) || coordCount.Load() != 0 || invalidatedWalks.Load() != maxInvalidatedRepairs {
			t.Fatalf("second degraded admission: err=%v http=%d walks=%d", err2, coordCount.Load(), invalidatedWalks.Load())
		}

		// Restore coverage and verify clean recovery + redaction on real HTTP recipient.
		injectLoss.Store(false)
		incarnation.Add(1)
		_, recErr := coordProvider.Complete(t.Context(), req)
		testutil.FailErr(t, "recovered provider Complete", recErr)
		if coordCount.Load() != 1 {
			t.Fatalf("recovered HTTP count = %d, want 1", coordCount.Load())
		}
		bodyMu.Lock()
		gotBody := bodies[0]
		bodyMu.Unlock()
		if strings.Contains(gotBody, "synthetic-value-a-9901") {
			t.Fatalf("recovered HTTP body leaked synthetic secret: %s", gotBody)
		}
	})

	t.Run("delayed-single-stream-publication-and-post-cut-rotation", func(t *testing.T) {
		files, root, _ := startCI02Fixture(t)
		t.Cleanup(sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Millisecond)))
		buildEightDirFixture(t, root)

		testutil.FailErr(t, "initial cold await", awaitCredentials(t.Context(), files))
		testutil.WaitFor(t, "credential watcher complete", func() bool { return repochange.CredentialCoverage(root).Complete })

		atTargeted, releaseTargetedCh := make(chan struct{}), make(chan struct{})
		releaseTargeted := sync.OnceFunc(func() { close(releaseTargetedCh) })
		t.Cleanup(releaseTargeted)
		var once sync.Once
		files.index.onScan = func(_, rel string) {
			if rel == "worktrees/a" || rel == "worktrees/a/deep" || rel == "worktrees/a/deep/.env" {
				once.Do(func() { close(atTargeted); <-releaseTargetedCh })
			}
		}

		// Trigger first targeted walk, then rotate credential AFTER the cut
		// while worktree-stream publication is delayed behind the hold.
		envPath := filepath.Join(root, "worktrees", "a", "deep", ".env")
		testutil.FailErr(t, "pre-cut edit", os.WriteFile(envPath, []byte("FIXTURE_KEY_A=pre-cut-value-4411\n"), 0o600))
		repochange.Notify(t.Context(), repochange.Event{
			ProjectDir: root, Kind: repochange.WorktreeChanged, Source: repochange.SourceWatcher,
			Changes: []repochange.WorktreeChange{{Path: "worktrees/a/deep/.env", Kind: repochange.WorktreeChangeContent}},
		})
		testutil.AwaitClosed(t, "targeted scan reached cut", atTargeted)

		const rotatedSecret = "post-cut-rotated-7741"
		testutil.FailErr(t, "post-cut rotation", os.WriteFile(envPath, []byte("FIXTURE_KEY_A="+rotatedSecret+"\n"), 0o600))
		repochange.Notify(t.Context(), repochange.Event{
			ProjectDir: root, Kind: repochange.WorktreeChanged, Source: repochange.SourceMutation,
			Changes: []repochange.WorktreeChange{{Path: "worktrees/a/deep/.env", Kind: repochange.WorktreeChangeContent}},
		})
		releaseTargeted()

		var bodyMu sync.Mutex
		var bodies []string
		coordSrv, _ := startCI04AnthropicBodyRecorder(t, func(body string) {
			bodyMu.Lock()
			bodies = append(bodies, body)
			bodyMu.Unlock()
		})
		coordProvider := buildCI06ScreenedAnthropicProvider(t, coordSrv.URL, files, nil, true)
		_, err := coordProvider.Complete(t.Context(), modelcall.CompletionRequest{
			Model:    "claude-opus-4-7",
			Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: "sess-rot", RootSessionID: "sess-rot", CallID: "call-rot"},
			Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Verify post-cut rotation " + rotatedSecret}},
		})
		testutil.FailErr(t, "screened send after post-cut rotation", err)
		bodyMu.Lock()
		gotBody := bodies[len(bodies)-1]
		bodyMu.Unlock()
		if strings.Contains(gotBody, rotatedSecret) {
			t.Fatalf("post-cut rotated credential leaked into final serialized HTTP body: %s", gotBody)
		}
	})
}

// TestCI06A11NonrecursiveSharedWatchCapExhaustion verifies the shared 4,096
// watch registration budget across two attached roots on nonrecursive Linux
// hosts: explicit incomplete status, zero false proof, and full validation at
// expiry. Skips explicitly on recursive watch platforms (e.g., Darwin).
func TestCI06A11NonrecursiveSharedWatchCapExhaustion(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skipf("nonrecursive 4,096 shared watch registration cap applies to Linux hosts; %s uses recursive watches", runtime.GOOS)
	}
	repochangetest.Acquire(t)
	t.Cleanup(sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Millisecond)))

	files := credentialFilesFixture(t)
	root1 := gitrepo.CanonicalDir(t.TempDir())
	root2 := gitrepo.CanonicalDir(t.TempDir())
	for i := range 2200 {
		testutil.FailErr(t, "mkdir root1 dir", os.MkdirAll(filepath.Join(root1, fmt.Sprintf("d%04d", i)), 0o700))
	}
	for i := range 2200 {
		testutil.FailErr(t, "mkdir root2 dir", os.MkdirAll(filepath.Join(root2, fmt.Sprintf("d%04d", i)), 0o700))
	}
	testutil.FailErr(t, "attach root1", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
		ID: "r1", ProjectID: "proj-1", Path: root1, Label: "root1", IsPrimary: 1, AddedAt: "2026-01-01T00:00:00Z", Kind: "attached",
	}))
	testutil.FailErr(t, "attach root2", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
		ID: "r2", ProjectID: "proj-1", Path: root2, Label: "root2", IsPrimary: 0, AddedAt: "2026-01-01T00:00:01Z", Kind: "attached",
	}))

	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	files.index.now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	files.startCredentialIndex()
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

	testutil.FailErr(t, "initial cold await across two roots", awaitCredentials(t.Context(), files))

	cov1 := repochange.CredentialCoverage(root1)
	cov2 := repochange.CredentialCoverage(root2)
	if cov1.Complete && cov2.Complete {
		t.Fatalf("expected shared 4,096 watch budget exhaustion across 4,400 dirs; got cov1=%+v cov2=%+v", cov1, cov2)
	}
	incompleteRoot, incompleteID := root2, "r2"
	if !cov1.Complete {
		incompleteRoot, incompleteID = root1, "r1"
	}
	cov := repochange.CredentialCoverage(incompleteRoot)
	if cov.Complete || !cov.StableIncomplete {
		t.Fatalf("exhausted root coverage = %+v, want Complete=false StableIncomplete=true", cov)
	}

	beforePasses := rootPasses(t, files, "proj-1", incompleteID)
	repochange.NotifyCoverageResync(t.Context(), incompleteRoot)
	testutil.FailErr(t, "await after resync on incomplete root", awaitCredentials(t.Context(), files))
	afterResyncPasses := rootPasses(t, files, "proj-1", incompleteID)
	if afterResyncPasses <= beforePasses {
		t.Fatalf("incomplete root suppressed resync (false proof): before=%d after=%d", beforePasses, afterResyncPasses)
	}

	nowMu.Lock()
	now = now.Add(repochange.CoverageRevalidationInterval - time.Second)
	nowMu.Unlock()
	testutil.FailErr(t, "warm await before revalidation expiry", awaitCredentials(t.Context(), files))
	if got := rootPasses(t, files, "proj-1", incompleteID); got != afterResyncPasses {
		t.Fatalf("revalidated before expiry: got=%d want=%d", got, afterResyncPasses)
	}

	nowMu.Lock()
	now = now.Add(2 * time.Second)
	nowMu.Unlock()
	testutil.FailErr(t, "full revalidation at expiry", awaitCredentials(t.Context(), files))
	if got := rootPasses(t, files, "proj-1", incompleteID); got <= afterResyncPasses {
		t.Fatalf("did not run full validation at expiry: before=%d after=%d", afterResyncPasses, got)
	}
}
