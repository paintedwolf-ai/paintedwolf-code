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

func rootPasses(files *credentialFiles, projectID, rootID string) int {
	files.index.mu.Lock()
	defer files.index.mu.Unlock()
	if root := files.index.roots[credentialRootKey(projectID, rootID)]; root != nil {
		return root.passes
	}
	return 0
}

// A2: A proven pure opening resync on the same continuously covered watcher
// incarnation advances the delivery epoch with zero enumerations, whereas a
// bare numeric OpenedEpoch without typed OpeningProvenance reconciles.
func TestCI02PureOpeningSuppressedWithoutEnumeration(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	t.Cleanup(func() { repochange.CloseRoot(root) })

	testutil.FailErr(t, "write .env", os.WriteFile(filepath.Join(root, ".env"), []byte("API_KEY=ci02-opening-init-1111\n"), 0o600))

	var stepMu sync.Mutex
	var steps []credentialStepRecord
	files.index.onStep = func(rec credentialStepRecord) {
		stepMu.Lock()
		steps = append(steps, rec)
		stepMu.Unlock()
	}

	testutil.FailErr(t, "initial cold await", awaitCredentials(t.Context(), files))
	testutil.WaitFor(t, "credential watcher complete", func() bool { return repochange.CredentialCoverage(root).Complete })
	if got := rootPasses(files, "p", "r"); got != 1 {
		t.Fatalf("after cold await passes = %d, want 1", got)
	}

	// Duplicate bind + NotifyCoverageResync on the same incarnation must
	// suppress enumeration and advance the epoch cleanly.
	dupUnreg := repochange.RegisterCredentialRoot(t.Context(), root)
	t.Cleanup(dupUnreg)
	repochange.NotifyCoverageResync(t.Context(), root)
	testutil.FailErr(t, "await after proven coverage resync", awaitCredentials(t.Context(), files))
	if got := rootPasses(files, "p", "r"); got != 1 {
		t.Fatalf("after proven pure opening resync passes = %d, want 1 (no extra full walk)", got)
	}

	stepMu.Lock()
	foundSuppressed := false
	for _, rec := range steps {
		if rec.CoverageCause == "opening_suppressed" && rec.SelectedScope == scopeEpochOnly && rec.Counts.Enumerations == 0 {
			foundSuppressed = true
		}
	}
	stepMu.Unlock()
	if !foundSuppressed {
		t.Fatalf("expected an opening_suppressed epoch_only step with 0 enumerations; got %+v", steps)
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
	if got := rootPasses(files, "p", "r"); got < 2 {
		t.Fatalf("bare numeric OpenedEpoch without OpeningProvenance was suppressed (passes=%d, want >=2)", got)
	}
}

// A2/A6: Real overflow alongside an opening, watch replacement at the same
// path, symlink alias, missing generation, and consumer unable to register each
// force conservative reconciliation (or fail closed).
func TestCI02ConservativeReconciliationOnLossReplacementAliasGapAndUnregistered(t *testing.T) {
	t.Run("overflow alongside opening", func(t *testing.T) {
		repochangetest.Acquire(t)
		files := credentialFilesFixture(t)
		root := attachCredentialRoot(t, files)
		t.Cleanup(func() { repochange.CloseRoot(root) })

		envPath := filepath.Join(root, ".env")
		testutil.FailErr(t, "write initial .env", os.WriteFile(envPath, []byte("TOKEN=ci02-ovf-init-1111\n"), 0o600))
		testutil.FailErr(t, "initial await", awaitCredentials(t.Context(), files))
		beforePasses := rootPasses(files, "p", "r")

		// Rotate secret, then merge an opening bind with a watcher overflow in one burst.
		testutil.FailErr(t, "rotate .env", os.WriteFile(envPath, []byte("TOKEN=ci02-ovf-rot-2222\n"), 0o600))
		restore := repochange.UseDebounce(t.Context(), 10*time.Second)
		repochange.NotifyWorktreeChangesDebouncedWithCause(t.Context(), root,
			[]repochange.WorktreeChange{{Path: ".", Kind: repochange.WorktreeChangeResync}},
			repochange.SourceWatcher, repochange.CauseOpeningBind)
		done := repochange.NotifyWorktreeChangesDebouncedWithCause(t.Context(), root,
			[]repochange.WorktreeChange{{Path: ".", Kind: repochange.WorktreeChangeResync}},
			repochange.SourceWatcher, repochange.CauseWatcherOverflow)
		restore()
		testutil.AwaitClosed(t, "merged opening+overflow delivered", done)

		testutil.FailErr(t, "await after overflow+opening", awaitCredentials(t.Context(), files))
		if got := rootPasses(files, "p", "r"); got <= beforePasses {
			t.Fatalf("passes = %d, want > %d after overflow alongside opening", got, beforePasses)
		}
		if !activeCredentialSecrets(files, "p")["ci02-ovf-rot-2222"] {
			t.Fatalf("rotated secret not observed after overflow+opening: %v", activeCredentialSecrets(files, "p"))
		}
	})

	t.Run("watch replacement at same path", func(t *testing.T) {
		repochangetest.Acquire(t)
		files := credentialFilesFixture(t)
		root := attachCredentialRoot(t, files)
		t.Cleanup(func() { repochange.CloseRoot(root) })

		envPath := filepath.Join(root, ".env")
		testutil.FailErr(t, "write initial .env", os.WriteFile(envPath, []byte("TOKEN=ci02-rep-init-1111\n"), 0o600))
		testutil.FailErr(t, "initial await", awaitCredentials(t.Context(), files))
		beforePasses := rootPasses(files, "p", "r")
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
		if got := rootPasses(files, "p", "r"); got <= beforePasses {
			t.Fatalf("passes = %d, want > %d after watch replacement", got, beforePasses)
		}
		if !activeCredentialSecrets(files, "p")["ci02-rep-rot-2222"] {
			t.Fatalf("rotated secret not observed after watch replacement: %v", activeCredentialSecrets(files, "p"))
		}
	})

	t.Run("symlink alias", func(t *testing.T) {
		repochangetest.Acquire(t)
		files := credentialFilesFixture(t)
		root := attachCredentialRoot(t, files)
		t.Cleanup(func() { repochange.CloseRoot(root) })

		aliasParent := t.TempDir()
		alias := filepath.Join(aliasParent, "root-alias")
		testutil.FailErr(t, "symlink alias", os.Symlink(root, alias))

		envPath := filepath.Join(root, ".env")
		testutil.FailErr(t, "write initial .env", os.WriteFile(envPath, []byte("TOKEN=ci02-alias-init-1111\n"), 0o600))
		testutil.FailErr(t, "initial await", awaitCredentials(t.Context(), files))
		beforePasses := rootPasses(files, "p", "r")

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
		if got := rootPasses(files, "p", "r"); got <= beforePasses {
			t.Fatalf("alias opening was suppressed (passes=%d, want > %d)", got, beforePasses)
		}
		if !activeCredentialSecrets(files, "p")["ci02-alias-rot-2222"] {
			t.Fatalf("rotated secret not observed after alias event: %v", activeCredentialSecrets(files, "p"))
		}
	})

	t.Run("missing generation", func(t *testing.T) {
		repochangetest.Acquire(t)
		files := credentialFilesFixture(t)
		root := attachCredentialRoot(t, files)
		t.Cleanup(func() { repochange.CloseRoot(root) })

		envPath := filepath.Join(root, ".env")
		testutil.FailErr(t, "write initial .env", os.WriteFile(envPath, []byte("TOKEN=ci02-gap-init-1111\n"), 0o600))
		testutil.FailErr(t, "initial await", awaitCredentials(t.Context(), files))
		beforePasses := rootPasses(files, "p", "r")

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
		if got := rootPasses(files, "p", "r"); got <= beforePasses {
			t.Fatalf("missing generation was suppressed (passes=%d, want > %d)", got, beforePasses)
		}
		if !activeCredentialSecrets(files, "p")["ci02-gap-rot-2222"] {
			t.Fatalf("rotated secret not observed after missing generation: %v", activeCredentialSecrets(files, "p"))
		}
	})

	t.Run("consumer unable to register fails closed", func(t *testing.T) {
		repochangetest.Acquire(t)
		files := credentialFilesFixture(t)
		root := attachCredentialRoot(t, files)
		t.Cleanup(func() { repochange.CloseRoot(root) })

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
		current, curErr := files.Current(t.Context(), "p")
		testutil.FailErr(t, "Current with unavailable coverage", curErr)
		if current {
			t.Fatal("Current reported true when consumer was unable to register")
		}
	})
}

// A2/A7: Startup wait in credentialIndex.run cannot deadlock the observer that
// closes the initial opening publication.
func TestCI02StartupWaitDoesNotDeadlockInitialPublicationObserver(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	t.Cleanup(func() { repochange.CloseRoot(root) })

	testutil.FailErr(t, "write .env", os.WriteFile(filepath.Join(root, ".env"), []byte("KEY=ci02-startup-1111\n"), 0o600))

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	wantDir := filepath.Clean(root)
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if filepath.Clean(ev.ProjectDir) == wantDir && ev.ProducerCause == repochange.CauseOpeningBind {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
	}))

	awaitDone := make(chan error, 1)
	go func() {
		awaitDone <- awaitCredentials(t.Context(), files)
	}()

	testutil.AwaitClosed(t, "initial opening observer entered", entered)
	// Allow credentialIndex.run to reach its startup wait on endCov.Ready.
	time.Sleep(30 * time.Millisecond)
	close(release)

	testutil.FailErr(t, "await completed without deadlock", testutil.Receive(t, "await result", awaitDone))
	if got := rootPasses(files, "p", "r"); got != 1 {
		t.Fatalf("passes after startup = %d, want 1", got)
	}
}

// A7: Watch subscriptions are released cleanly on root replacement, removal,
// and index shutdown.
func TestCI02SubscriptionReleaseOnReplacementRemovalAndShutdown(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	root1 := attachCredentialRoot(t, files)
	t.Cleanup(func() { repochange.CloseRoot(root1) })

	testutil.FailErr(t, "await root1", awaitCredentials(t.Context(), files))
	if !repochange.CredentialCoverage(root1).Registered {
		t.Fatal("expected root1 to be registered after admission")
	}

	// Replace root1 with root2 under the same root ID.
	root2 := t.TempDir()
	t.Cleanup(func() { repochange.CloseRoot(root2) })
	testutil.FailErr(t, "delete root1 row", files.queries.DeleteProjectRoot(t.Context(), db.DeleteProjectRootParams{ProjectID: "p", ID: "r"}))
	testutil.FailErr(t, "insert root2 row", files.queries.InsertProjectRoot(t.Context(), db.InsertProjectRootParams{
		ID: "r", ProjectID: "p", Path: root2, Label: "replaced", SortOrder: 0,
	}))
	testutil.FailErr(t, "await root2", awaitCredentials(t.Context(), files))

	if repochange.CredentialCoverage(root1).Registered {
		t.Fatal("root1 remained registered after replacement")
	}
	if !repochange.CredentialCoverage(root2).Registered {
		t.Fatal("root2 was not registered after replacement")
	}

	// Remove root2 completely and verify withdrawal releases its subscription.
	testutil.FailErr(t, "delete root2 row", files.queries.DeleteProjectRoot(t.Context(), db.DeleteProjectRootParams{ProjectID: "p", ID: "r"}))
	testutil.FailErr(t, "await after removal", awaitCredentials(t.Context(), files))
	testutil.WaitFor(t, "root2 unregistered after withdrawal", func() bool {
		return !repochange.CredentialCoverage(root2).Registered
	})

	// Attach root3 and shut down the index; verify shutdown releases subscription.
	root3 := t.TempDir()
	t.Cleanup(func() { repochange.CloseRoot(root3) })
	testutil.FailErr(t, "insert root3 row", files.queries.InsertProjectRoot(t.Context(), db.InsertProjectRootParams{
		ID: "r3", ProjectID: "p", Path: root3, Label: "shutdown", SortOrder: 0,
	}))
	testutil.FailErr(t, "await root3", awaitCredentials(t.Context(), files))
	if !repochange.CredentialCoverage(root3).Registered {
		t.Fatal("root3 was not registered before shutdown")
	}
	testutil.FailErr(t, "close credential index", files.closeCredentialIndex(t.Context()))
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
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	t.Cleanup(func() { repochange.CloseRoot(root) })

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

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sharedBefore := repochange.CurrentEpoch(root)
			credBefore := repochange.CurrentCredentialEpoch(root)
			testutil.FailErr(t, "rotate "+tc.rel, os.WriteFile(filepath.Join(root, filepath.FromSlash(tc.rel)), []byte("SECRET="+tc.rotated+"\n"), 0o600))

			testutil.WaitFor(t, "credential stream observes "+tc.rel, func() bool {
				return !repochange.CredentialEpochCurrent(root, credBefore)
			})
			testutil.FailErr(t, "await after "+tc.rel+" write", awaitCredentials(t.Context(), files))
			if !activeCredentialSecrets(files, "p")[tc.rotated] {
				t.Fatalf("rotated secret %q for %s not harvested: %v", tc.rotated, tc.rel, activeCredentialSecrets(files, "p"))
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
