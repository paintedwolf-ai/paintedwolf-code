package sessions

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
)

func rootPasses(t *testing.T, files *credentialFiles, projectID, rootID string) int {
	t.Helper()
	files.index.mu.Lock()
	defer files.index.mu.Unlock()
	root := files.index.roots[credentialRootKey(projectID, rootID)]
	if root == nil {
		t.Fatalf("credential root (%q, %q) unexpectedly absent", projectID, rootID)
	}
	return root.passes
}

func startCI02Fixture(t *testing.T) (*credentialFiles, string, func()) {
	t.Helper()
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	files.startCredentialIndex()
	var closeOnce sync.Once
	closeIndex := func() {
		closeOnce.Do(func() {
			testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background()))
		})
	}
	t.Cleanup(closeIndex)
	t.Cleanup(func() { repochange.CloseRoot(root) })
	return files, root, closeIndex
}

// Deterministic exact-one-baseline control under continuous synthetic coverage:
// with zero post-bind native writes, cold startup completes in exactly 1 full pass
// and a subsequent proven pure opening advances the epoch with 0 enumerations.
func runCI02DeterministicExactOneBaselineControl(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	testutil.FailErr(t, "write .env before watch start", os.WriteFile(filepath.Join(root, ".env"), []byte("API_KEY=ci02-det-init-1111\n"), 0o600))
	openedEp := repochange.Advance(root)
	files.index.register = func(context.Context, string) func() { return func() {} }
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{
			Root: root, Watching: true, Registered: true, Complete: true,
			Incarnation: 7, Opened: openedEp,
		}
	}
	var stepMu sync.Mutex
	var steps []credentialStepRecord
	recordSteps(files.index).onRecord(func(rec credentialStepRecord) {
		stepMu.Lock()
		steps = append(steps, rec)
		stepMu.Unlock()
	})
	files.startCredentialIndex()
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

	testutil.FailErr(t, "initial cold await", awaitCredentials(t.Context(), files))
	if got := rootPasses(t, files, "proj-1", "r1"); got != 1 {
		stepMu.Lock()
		snap := append([]credentialStepRecord(nil), steps...)
		stepMu.Unlock()
		t.Fatalf("deterministic cold await passes = %d, want 1 (steps=%+v)", got, snap)
	}

	stepMu.Lock()
	beforeDupIdx := len(steps)
	stepMu.Unlock()
	beforeDupEp := repochange.CurrentEpoch(root).Value
	dupEp := repochange.Advance(root)
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir:         root,
		Kind:               repochange.WorktreeChanged,
		Source:             repochange.SourceWatcher,
		ProducerCause:      repochange.CauseOpeningBind,
		OpenedEpoch:        openedEp.Value,
		Opening:            repochange.OpeningProvenance{Incarnation: 7, Epoch: openedEp},
		Changes:            []repochange.WorktreeChange{{Path: ".", Kind: repochange.WorktreeChangeResync}},
		FirstWorktreeEpoch: dupEp.Value,
		WorktreeEpoch:      dupEp.Value,
		EpochBootID:        dupEp.BootID,
	})
	testutil.FailErr(t, "await after deterministic pure opening", awaitCredentials(t.Context(), files))
	if got := rootPasses(t, files, "proj-1", "r1"); got != 1 {
		t.Fatalf("after deterministic pure opening passes = %d, want 1", got)
	}
	stepMu.Lock()
	dupSteps := append([]credentialStepRecord(nil), steps[beforeDupIdx:]...)
	stepMu.Unlock()
	foundSuppressed := false
	for _, rec := range dupSteps {
		if rec.CoverageCause == "opening_suppressed" && rec.SelectedScope == scopeEpochOnly &&
			rec.Counts.Enumerations == 0 && rec.EndEpoch > beforeDupEp {
			foundSuppressed = true
		}
	}
	if !foundSuppressed {
		t.Fatalf("expected scoped opening_suppressed epoch_only step advancing past %d with 0 enumerations; got %+v", beforeDupEp, dupSteps)
	}

	// The same covered generation still needs a targeted read for an
	// actual content rotation, with no second full enumeration.
	testutil.FailErr(t, "rotate fixture", os.WriteFile(filepath.Join(root, ".env"), []byte("API_KEY=ci02-det-rotated-2222\n"), 0o600))
	repochange.NotifyCredential(t.Context(), repochange.Event{
		ProjectDir: root, Kind: repochange.WorktreeChanged, Source: repochange.SourceWatcher,
		Changes: []repochange.WorktreeChange{{Path: ".env", Kind: repochange.WorktreeChangeContent}},
	})
	testutil.FailErr(t, "admit after rotation", awaitCredentials(t.Context(), files))
	active := activeCredentialSecrets(files, "proj-1")
	if rootPasses(t, files, "proj-1", "r1") != 1 || !active["ci02-det-rotated-2222"] || active["ci02-det-init-1111"] {
		t.Fatal("covered opening and rotation did not preserve one baseline and current evidence")
	}
}

// A2: A proven pure opening resync on the same continuously covered watcher
// incarnation advances the delivery epoch with zero enumerations, whereas a
// bare numeric OpenedEpoch without typed OpeningProvenance reconciles.
func TestCI02PureOpeningSuppressedWithoutEnumeration(t *testing.T) {
	t.Run("deterministic-exact-one-baseline-under-continuous-coverage", runCI02DeterministicExactOneBaselineControl)

	// Native watcher control: preserve the strict passes == 1 baseline whenever
	// no qualifying root-scope structural watcher event arrives after the
	// baseline cut. On Darwin, FSEvents can deliver a delayed pre-bind root
	// structural event ({Path:".", Kind:WorktreeChangeStructural}) past the
	// baseline cut; only a correlated root-scope structural event justifies an
	// additional full enumeration.
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	testutil.FailErr(t, "write .env before watch start", os.WriteFile(filepath.Join(root, ".env"), []byte("API_KEY=ci02-opening-init-1111\n"), 0o600))

	var evMu sync.Mutex
	var sharedEvs []repochange.Event
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if !sameCredentialRootDir(ev.ProjectDir, root) {
			return
		}
		evMu.Lock()
		sharedEvs = append(sharedEvs, ev)
		evMu.Unlock()
	}))

	var stepMu sync.Mutex
	var steps []credentialStepRecord
	recordSteps(files.index).onRecord(func(rec credentialStepRecord) {
		stepMu.Lock()
		steps = append(steps, rec)
		stepMu.Unlock()
	})
	files.startCredentialIndex()
	t.Cleanup(func() {
		testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background()))
		repochange.CloseRoot(root)
	})

	testutil.FailErr(t, "initial cold await", awaitCredentials(t.Context(), files))
	testutil.WaitFor(t, "credential watcher complete", func() bool { return repochange.CredentialCoverage(root).Complete })
	coldCov := repochange.CredentialCoverage(root)
	beforeResyncPasses := rootPasses(t, files, "proj-1", "r1")
	stepMu.Lock()
	coldSteps := append([]credentialStepRecord(nil), steps...)
	stepMu.Unlock()
	evMu.Lock()
	coldSharedEvs := append([]repochange.Event(nil), sharedEvs...)
	evMu.Unlock()
	if beforeResyncPasses < 1 || len(coldSteps) == 0 || coldSteps[0].CoverageCause != "cold" || coldSteps[0].Counts.Enumerations != 1 {
		t.Fatalf("after cold await passes=%d steps=%+v cov=%+v", beforeResyncPasses, coldSteps, coldCov)
	}
	if beforeResyncPasses > 1 {
		for idx, rec := range coldSteps[1:] {
			if !rec.FullFlag {
				continue
			}
			correlatedRootStruct := false
			for _, ev := range coldSharedEvs {
				if ev.Kind != repochange.WorktreeChanged || ev.Source != repochange.SourceWatcher ||
					ev.ProducerCause != repochange.CauseWatcherEvent || ev.WorktreeEpoch <= rec.InputEpoch ||
					ev.FirstWorktreeEpoch > rec.EndEpoch {
					continue
				}
				for _, ch := range ev.Changes {
					if ch.Path == "." && ch.Kind == repochange.WorktreeChangeStructural {
						correlatedRootStruct = true
						break
					}
				}
			}
			if !correlatedRootStruct {
				t.Fatalf("unjustified extra cold full pass[%d] without qualifying root-scope structural watcher event: rec=%+v cov=%+v events=%+v",
					idx+1, rec, coldCov, coldSharedEvs)
			}
		}
	}

	// Duplicate bind + NotifyCoverageResync on the same incarnation must
	// suppress enumeration and advance the epoch cleanly.
	stepMu.Lock()
	beforeDupIdx := len(steps)
	stepMu.Unlock()
	beforeDupEp := repochange.CurrentEpoch(root).Value
	dupUnreg := repochange.RegisterCredentialRoot(t.Context(), root)
	t.Cleanup(dupUnreg)
	repochange.NotifyCoverageResync(t.Context(), root)
	testutil.FailErr(t, "await after proven coverage resync", awaitCredentials(t.Context(), files))
	if got := rootPasses(t, files, "proj-1", "r1"); got != beforeResyncPasses {
		t.Fatalf("after proven pure opening resync passes = %d, want %d (no extra full walk)", got, beforeResyncPasses)
	}

	stepMu.Lock()
	dupSteps := append([]credentialStepRecord(nil), steps[beforeDupIdx:]...)
	stepMu.Unlock()
	foundSuppressed := false
	for _, rec := range dupSteps {
		if rec.CoverageCause == "opening_suppressed" && rec.SelectedScope == scopeEpochOnly &&
			rec.Counts.Enumerations == 0 && rec.EndEpoch > beforeDupEp {
			foundSuppressed = true
		}
	}
	if !foundSuppressed {
		t.Fatalf("expected scoped opening_suppressed epoch_only step advancing past %d with 0 enumerations; got %+v", beforeDupEp, dupSteps)
	}

	// A bare numeric OpenedEpoch without typed OpeningProvenance must NOT
	// suppress reconciliation.
	cov := repochange.CredentialCoverage(root)
	nextEp := repochange.Advance(root)
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir:         root,
		Kind:               repochange.WorktreeChanged,
		Source:             repochange.SourceWatcher,
		ProducerCause:      repochange.CauseOpeningBind,
		OpenedEpoch:        cov.Opened.Value,
		Changes:            []repochange.WorktreeChange{{Path: ".", Kind: repochange.WorktreeChangeResync}},
		FirstWorktreeEpoch: nextEp.Value,
		WorktreeEpoch:      nextEp.Value,
		EpochBootID:        nextEp.BootID,
	})
	testutil.FailErr(t, "await after bare OpenedEpoch", awaitCredentials(t.Context(), files))
	if got := rootPasses(t, files, "proj-1", "r1"); got <= beforeResyncPasses {
		t.Fatalf("bare numeric OpenedEpoch without OpeningProvenance was suppressed (passes=%d, want >%d)", got, beforeResyncPasses)
	}
}

// A2/A6: Real overflow alongside an opening, watch replacement at the same
// path, symlink alias, missing generation, and consumer unable to register each
// force conservative reconciliation (or fail closed).
func TestCI02ConservativeReconciliationOnLossReplacementAliasGapAndUnregistered(t *testing.T) {
	t.Run("overflow alongside opening", func(t *testing.T) {
		files, root, _ := startCI02Fixture(t)

		envPath := filepath.Join(root, ".env")
		testutil.FailErr(t, "write initial .env", os.WriteFile(envPath, []byte("TOKEN=ci02-ovf-init-1111\n"), 0o600))
		testutil.FailErr(t, "initial await", awaitCredentials(t.Context(), files))
		beforePasses := rootPasses(t, files, "proj-1", "r1")

		// Rotate secret, then merge an opening bind with a watcher overflow in one burst.
		testutil.FailErr(t, "rotate .env", os.WriteFile(envPath, []byte("TOKEN=ci02-ovf-rot-2222\n"), 0o600))
		restore := repochange.UseDebounce(t.Context(), 10*time.Second)
		var restoreOnce sync.Once
		releaseDebounce := func() { restoreOnce.Do(restore) }
		t.Cleanup(releaseDebounce)

		repochange.NotifyWorktreeChangesDebouncedWithCause(t.Context(), root,
			[]repochange.WorktreeChange{{Path: ".", Kind: repochange.WorktreeChangeResync}},
			repochange.SourceWatcher, repochange.CauseOpeningBind)
		done := repochange.NotifyWorktreeChangesDebouncedWithCause(t.Context(), root,
			[]repochange.WorktreeChange{{Path: ".", Kind: repochange.WorktreeChangeResync}},
			repochange.SourceWatcher, repochange.CauseWatcherOverflow)
		releaseDebounce()
		testutil.AwaitClosed(t, "merged opening+overflow delivered", done)

		testutil.FailErr(t, "await after overflow+opening", awaitCredentials(t.Context(), files))
		if got := rootPasses(t, files, "proj-1", "r1"); got <= beforePasses {
			t.Fatalf("passes = %d, want > %d after overflow alongside opening", got, beforePasses)
		}
		if !activeCredentialSecrets(files, "proj-1")["ci02-ovf-rot-2222"] {
			t.Fatalf("rotated secret not observed after overflow+opening: %v", activeCredentialSecrets(files, "proj-1"))
		}
	})

	t.Run("watch replacement at same path", func(t *testing.T) {
		files, root, _ := startCI02Fixture(t)

		envPath := filepath.Join(root, ".env")
		testutil.FailErr(t, "write initial .env", os.WriteFile(envPath, []byte("TOKEN=ci02-rep-init-1111\n"), 0o600))
		testutil.FailErr(t, "initial await", awaitCredentials(t.Context(), files))
		beforePasses := rootPasses(t, files, "proj-1", "r1")
		beforeInc := repochange.CredentialCoverage(root).Incarnation

		// Close and rebind the watcher at the same path while rotating .env.
		repochange.CloseRoot(root)
		testutil.FailErr(t, "rotate .env while unwatched", os.WriteFile(envPath, []byte("TOKEN=ci02-rep-rot-2222\n"), 0o600))
		repochange.EnsureRoot(t.Context(), root)
		testutil.WaitFor(t, "rebound watcher complete", func() bool {
			cov := repochange.CredentialCoverage(root)
			return cov.Complete && cov.Incarnation != beforeInc
		})

		testutil.FailErr(t, "await after watch replacement", awaitCredentials(t.Context(), files))
		if got := rootPasses(t, files, "proj-1", "r1"); got <= beforePasses {
			t.Fatalf("passes = %d, want > %d after watch replacement", got, beforePasses)
		}
		if !activeCredentialSecrets(files, "proj-1")["ci02-rep-rot-2222"] {
			t.Fatalf("rotated secret not observed after watch replacement: %v", activeCredentialSecrets(files, "proj-1"))
		}
	})

	t.Run("symlink alias", func(t *testing.T) {
		files, root, _ := startCI02Fixture(t)

		aliasParent := t.TempDir()
		alias := filepath.Join(aliasParent, "root-alias")
		testutil.FailErr(t, "symlink alias", os.Symlink(root, alias))

		envPath := filepath.Join(root, ".env")
		testutil.FailErr(t, "write initial .env", os.WriteFile(envPath, []byte("TOKEN=ci02-alias-init-1111\n"), 0o600))
		testutil.FailErr(t, "initial await", awaitCredentials(t.Context(), files))
		beforePasses := rootPasses(t, files, "proj-1", "r1")

		cov := repochange.CredentialCoverage(root)
		testutil.FailErr(t, "rotate .env", os.WriteFile(envPath, []byte("TOKEN=ci02-alias-rot-2222\n"), 0o600))
		nextEp := repochange.Advance(root)
		repochange.Notify(t.Context(), repochange.Event{
			ProjectDir:         alias,
			Kind:               repochange.WorktreeChanged,
			Source:             repochange.SourceWatcher,
			ProducerCause:      repochange.CauseCoverageResync,
			Opening:            repochange.OpeningProvenance{Incarnation: cov.Incarnation, Epoch: cov.Opened},
			OpenedEpoch:        cov.Opened.Value,
			Changes:            []repochange.WorktreeChange{{Path: ".", Kind: repochange.WorktreeChangeResync}},
			FirstWorktreeEpoch: nextEp.Value,
			WorktreeEpoch:      nextEp.Value,
			EpochBootID:        nextEp.BootID,
		})

		testutil.FailErr(t, "await after alias opening", awaitCredentials(t.Context(), files))
		if got := rootPasses(t, files, "proj-1", "r1"); got <= beforePasses {
			t.Fatalf("alias opening was suppressed (passes=%d, want > %d)", got, beforePasses)
		}
		if !activeCredentialSecrets(files, "proj-1")["ci02-alias-rot-2222"] {
			t.Fatalf("rotated secret not observed after alias event: %v", activeCredentialSecrets(files, "proj-1"))
		}
	})

	t.Run("missing generation", func(t *testing.T) {
		files, root, _ := startCI02Fixture(t)

		envPath := filepath.Join(root, ".env")
		testutil.FailErr(t, "write initial .env", os.WriteFile(envPath, []byte("TOKEN=ci02-gap-init-1111\n"), 0o600))
		testutil.FailErr(t, "initial await", awaitCredentials(t.Context(), files))
		beforePasses := rootPasses(t, files, "proj-1", "r1")

		cov := repochange.CredentialCoverage(root)
		testutil.FailErr(t, "rotate .env", os.WriteFile(envPath, []byte("TOKEN=ci02-gap-rot-2222\n"), 0o600))
		// Skip one generation so the incoming pure-looking opening is not contiguous.
		_ = repochange.Advance(root)
		nextEp := repochange.Advance(root)
		repochange.Notify(t.Context(), repochange.Event{
			ProjectDir:         root,
			Kind:               repochange.WorktreeChanged,
			Source:             repochange.SourceWatcher,
			ProducerCause:      repochange.CauseCoverageResync,
			Opening:            repochange.OpeningProvenance{Incarnation: cov.Incarnation, Epoch: cov.Opened},
			OpenedEpoch:        cov.Opened.Value,
			Changes:            []repochange.WorktreeChange{{Path: ".", Kind: repochange.WorktreeChangeResync}},
			FirstWorktreeEpoch: nextEp.Value,
			WorktreeEpoch:      nextEp.Value,
			EpochBootID:        nextEp.BootID,
		})

		testutil.FailErr(t, "await after missing generation", awaitCredentials(t.Context(), files))
		if got := rootPasses(t, files, "proj-1", "r1"); got <= beforePasses {
			t.Fatalf("missing generation was suppressed (passes=%d, want > %d)", got, beforePasses)
		}
		if !activeCredentialSecrets(files, "proj-1")["ci02-gap-rot-2222"] {
			t.Fatalf("rotated secret not observed after missing generation: %v", activeCredentialSecrets(files, "proj-1"))
		}
	})

	t.Run("consumer unable to register fails closed", func(t *testing.T) {
		files, root, _ := startCI02Fixture(t)

		files.index.register = noNativeCredentialRegistration
		files.index.coverage = func(string) repochange.CredentialWatchCoverage {
			return repochange.CredentialWatchCoverage{
				Root:               root,
				Watching:           true,
				Registered:         false,
				RegistrationFailed: true,
				Complete:           false,
				StableIncomplete:   false,
			}
		}

		err := awaitCredentials(t.Context(), files)
		if !errors.Is(err, errCredentialCoverageUnavailable) {
			t.Fatalf("await with consumer unable to register = %v, want errCredentialCoverageUnavailable", err)
		}
		current, curErr := files.Current(t.Context(), "proj-1")
		testutil.FailErr(t, "Current with unavailable coverage", curErr)
		if current {
			t.Fatal("Current reported true when consumer was unable to register")
		}
	})
}

// A2/A7: Startup wait in credentialIndex.run cannot deadlock the observer that
// closes the initial opening publication, even when that observer queries index
// readiness and watch coverage before returning.
func TestCI02StartupWaitDoesNotDeadlockInitialPublicationObserver(t *testing.T) {
	files, root, _ := startCI02Fixture(t)
	testutil.FailErr(t, "write .env", os.WriteFile(filepath.Join(root, ".env"), []byte("KEY=ci02-startup-1111\n"), 0o600))

	// Hold the initial opening publication in the debouncer until credentialIndex.run
	// has proven it reached the endCov.Ready startup wait.
	restore := repochange.UseDebounce(t.Context(), 10*time.Second)
	var restoreOnce sync.Once
	releaseDebounce := func() { restoreOnce.Do(restore) }
	t.Cleanup(releaseDebounce)

	startupWaitEntered := make(chan struct{})
	var startupWaitOnce sync.Once
	files.index.after = func(d time.Duration) <-chan time.Time {
		startupWaitOnce.Do(func() { close(startupWaitEntered) })
		return time.After(d)
	}

	observerDone := make(chan error, 1)
	var observerOnce sync.Once
	wantDir := filepath.Clean(root)
	t.Cleanup(repochange.RegisterObserver(func(ctx context.Context, ev repochange.Event) {
		if filepath.Clean(ev.ProjectDir) == wantDir && ev.ProducerCause == repochange.CauseOpeningBind {
			observerOnce.Do(func() {
				// Query readiness and coverage from inside the observer that must
				// return before the watcher can close endCov.Ready.
				_ = repochange.Coverage(root)
				_ = repochange.CredentialCoverage(root)
				current, err := files.Current(ctx, "proj-1")
				if err == nil && current {
					err = errors.New("Current reported true while initial startup wait was still pending")
				}
				observerDone <- err
			})
		}
	}))

	awaitDone := make(chan error, 1)
	go func() {
		awaitDone <- awaitCredentials(t.Context(), files)
	}()

	// Causal barrier: prove credentialIndex.run actually entered the startup wait.
	testutil.AwaitClosed(t, "credentialIndex.run entered startup wait", startupWaitEntered)

	// Flush the initial opening publication while credentialIndex.run is parked.
	releaseDebounce()

	// Bounded proof that the observer checking readiness completes without deadlocking,
	// allowing endCov.Ready to close and awaitCredentials to finish cleanly.
	testutil.FailErr(t, "initial opening observer completed without deadlock", testutil.Receive(t, "observer completion", observerDone))
	testutil.FailErr(t, "await completed without deadlock", testutil.Receive(t, "await result", awaitDone))
	if got := rootPasses(t, files, "proj-1", "r1"); got != 1 {
		t.Fatalf("passes after startup = %d, want 1", got)
	}
	if !activeCredentialSecrets(files, "proj-1")["ci02-startup-1111"] {
		t.Fatalf("startup secret not harvested: %v", activeCredentialSecrets(files, "proj-1"))
	}
}

// A7: Watch subscriptions are released cleanly on root replacement, removal,
// and index shutdown.
func TestCI02SubscriptionReleaseOnReplacementRemovalAndShutdown(t *testing.T) {
	files, root1, closeIndex := startCI02Fixture(t)

	testutil.FailErr(t, "await root1", awaitCredentials(t.Context(), files))
	if !repochange.CredentialCoverage(root1).Registered {
		t.Fatal("expected root1 to be registered after admission")
	}

	// Replace root1 with root2 under the same root ID.
	root2 := t.TempDir()
	t.Cleanup(func() { repochange.CloseRoot(root2) })
	testutil.FailErr(t, "delete root1 row", files.queries.DeleteProjectRoot(t.Context(), db.DeleteProjectRootParams{ProjectID: "proj-1", ID: "r1"}))
	testutil.FailErr(t, "create root2 row", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
		ID: "r1", ProjectID: "proj-1", Path: root2, Label: "replaced", IsPrimary: 1, AddedAt: "2026-01-01T00:00:01Z", Kind: "attached",
	}))
	testutil.FailErr(t, "await root2", awaitCredentials(t.Context(), files))

	if repochange.CredentialCoverage(root1).Registered {
		t.Fatal("root1 remained registered after replacement")
	}
	if !repochange.CredentialCoverage(root2).Registered {
		t.Fatal("root2 was not registered after replacement")
	}

	// Remove root2 completely and verify withdrawal releases its subscription.
	testutil.FailErr(t, "delete root2 row", files.queries.DeleteProjectRoot(t.Context(), db.DeleteProjectRootParams{ProjectID: "proj-1", ID: "r1"}))
	testutil.FailErr(t, "await after removal", awaitCredentials(t.Context(), files))
	testutil.WaitFor(t, "root2 unregistered after withdrawal", func() bool {
		return !repochange.CredentialCoverage(root2).Registered
	})

	// Attach root3 and shut down the index; verify shutdown releases subscription.
	root3 := t.TempDir()
	t.Cleanup(func() { repochange.CloseRoot(root3) })
	testutil.FailErr(t, "create root3 row", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
		ID: "r3", ProjectID: "proj-1", Path: root3, Label: "shutdown", IsPrimary: 1, AddedAt: "2026-01-01T00:00:02Z", Kind: "attached",
	}))
	testutil.FailErr(t, "await root3", awaitCredentials(t.Context(), files))
	if !repochange.CredentialCoverage(root3).Registered {
		t.Fatal("root3 was not registered before shutdown")
	}
	closeIndex()
	if repochange.CredentialCoverage(root3).Registered {
		t.Fatal("root3 remained registered after index shutdown")
	}
}

// A5/A11: Real OS watched writes inside nested checkouts (.git file and dir)
// and curated boundaries (build, node_modules, .venv) invalidate credential
// evidence with unchanged catalog geometry and private paths excluded.
func TestCI02WatchedNestedAndCuratedBoundaryWritesPreserveCatalogGeometry(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skipf("native watcher parity test targets darwin FSEvents and linux inotify; host=%s", runtime.GOOS)
	}
	files, root, _ := startCI02Fixture(t)

	cfg, err := sourcescope.DefaultConfig()
	testutil.FailErr(t, "load default sourcescope config", err)
	scope := sourcescope.New(root, sourcescope.Options{Plane: cfg.Catalog})

	cases := []struct {
		name    string
		rel     string
		initial string
		rotated string
		setup   func()
	}{
		{
			name:    "nested_git_file",
			rel:     "worktree-file/.env",
			initial: "ci02-nested-file-init-1111",
			rotated: "ci02-nested-file-rot-2222",
			setup: func() {
				dir := filepath.Join(root, "worktree-file")
				testutil.FailErr(t, "mkdir worktree-file", os.MkdirAll(dir, 0o755))
				testutil.FailErr(t, "write .git file", os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: ../.git/worktrees/wt\n"), 0o600))
			},
		},
		{
			name:    "nested_git_dir",
			rel:     "worktree-dir/.env",
			initial: "ci02-nested-dir-init-1111",
			rotated: "ci02-nested-dir-rot-2222",
			setup: func() {
				testutil.FailErr(t, "mkdir worktree-dir/.git", os.MkdirAll(filepath.Join(root, "worktree-dir", ".git"), 0o755))
			},
		},
		{
			name:    "build_boundary",
			rel:     "build/.env",
			initial: "ci02-build-init-1111",
			rotated: "ci02-build-rot-2222",
			setup: func() {
				testutil.FailErr(t, "mkdir build", os.MkdirAll(filepath.Join(root, "build"), 0o755))
			},
		},
		{
			name:    "node_modules_boundary",
			rel:     "node_modules/pkg/.env",
			initial: "ci02-nm-init-1111",
			rotated: "ci02-nm-rot-2222",
			setup: func() {
				testutil.FailErr(t, "mkdir node_modules/pkg", os.MkdirAll(filepath.Join(root, "node_modules", "pkg"), 0o755))
			},
		},
		{
			name:    "venv_boundary",
			rel:     ".venv/.env",
			initial: "ci02-venv-init-1111",
			rotated: "ci02-venv-rot-2222",
			setup: func() {
				testutil.FailErr(t, "mkdir .venv", os.MkdirAll(filepath.Join(root, ".venv"), 0o755))
			},
		},
	}

	for _, tc := range cases {
		tc.setup()
		if scope.BoundaryPath(tc.rel, false) == "" {
			t.Fatalf("%s: expected %q to remain a catalog boundary", tc.name, tc.rel)
		}
		testutil.FailErr(t, "write initial "+tc.rel, os.WriteFile(filepath.Join(root, filepath.FromSlash(tc.rel)), []byte("SECRET="+tc.initial+"\n"), 0o600))
	}

	testutil.FailErr(t, "initial await", awaitCredentials(t.Context(), files))
	testutil.WaitFor(t, "credential watcher complete", func() bool { return repochange.CredentialCoverage(root).Complete })

	// The initial native binding can replay setup events after coverage
	// becomes complete. Establish a cut before attributing epoch advances.
	settleCredentialFixture(t, root)
	testutil.FailErr(t, "reconcile setup publication", awaitCredentials(t.Context(), files))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sharedBefore := repochange.CurrentEpoch(root)
			credBefore := repochange.CurrentCredentialEpochByKey(repochange.PhysicalKey(root))
			testutil.FailErr(t, "rotate "+tc.rel, os.WriteFile(filepath.Join(root, filepath.FromSlash(tc.rel)), []byte("SECRET="+tc.rotated+"\n"), 0o600))

			settleCredentialFixture(t, root)
			if repochange.CredentialEpochCurrentByKey(repochange.PhysicalKey(root), credBefore) {
				t.Fatalf("native write did not advance credential epoch for %s", tc.rel)
			}
			testutil.FailErr(t, "await after "+tc.rel+" write", awaitCredentials(t.Context(), files))
			if !activeCredentialSecrets(files, "proj-1")[tc.rotated] {
				t.Fatalf("rotated secret %q for %s not harvested: %v", tc.rotated, tc.rel, activeCredentialSecrets(files, "proj-1"))
			}
			// Catalog boundary geometry is preserved: shared source epoch did not move.
			if !repochange.EpochCurrent(root, sharedBefore) {
				t.Fatalf("shared source epoch moved on boundary write %s (%+v -> %+v)", tc.rel, sharedBefore, repochange.CurrentEpoch(root))
			}
			if scope.BoundaryPath(tc.rel, false) == "" {
				t.Fatalf("catalog boundary geometry changed for %s", tc.rel)
			}
		})
	}
}
