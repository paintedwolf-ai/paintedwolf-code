//go:build darwin || linux

package sessions

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Real OS watched writes inside nested checkouts (.git file and dir)
// and curated boundaries (build, node_modules, .venv) invalidate credential
// evidence with unchanged catalog geometry and private paths excluded.
func TestCredentialWatchedNestedAndCuratedBoundaryWritesPreserveCatalogGeometry(t *testing.T) {
	files, root, _ := startOpeningFixture(t)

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
			initial: "opening-nested-file-init-1111",
			rotated: "opening-nested-file-rot-2222",
			setup: func() {
				dir := filepath.Join(root, "worktree-file")
				testutil.FailErr(t, "mkdir worktree-file", os.MkdirAll(dir, 0o755))
				testutil.FailErr(t, "write .git file", os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: ../.git/worktrees/wt\n"), 0o600))
			},
		},
		{
			name:    "nested_git_dir",
			rel:     "worktree-dir/.env",
			initial: "opening-nested-dir-init-1111",
			rotated: "opening-nested-dir-rot-2222",
			setup: func() {
				testutil.FailErr(t, "mkdir worktree-dir/.git", os.MkdirAll(filepath.Join(root, "worktree-dir", ".git"), 0o755))
			},
		},
		{
			name:    "build_boundary",
			rel:     "build/.env",
			initial: "opening-build-init-1111",
			rotated: "opening-build-rot-2222",
			setup: func() {
				testutil.FailErr(t, "mkdir build", os.MkdirAll(filepath.Join(root, "build"), 0o755))
			},
		},
		{
			name:    "node_modules_boundary",
			rel:     "node_modules/pkg/.env",
			initial: "opening-nm-init-1111",
			rotated: "opening-nm-rot-2222",
			setup: func() {
				testutil.FailErr(t, "mkdir node_modules/pkg", os.MkdirAll(filepath.Join(root, "node_modules", "pkg"), 0o755))
			},
		},
		{
			name:    "venv_boundary",
			rel:     ".venv/.env",
			initial: "opening-venv-init-1111",
			rotated: "opening-venv-rot-2222",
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
			// Darwin settles without proving delivery, so the write is attributed
			// by the credential publication that names it.
			published := publicationOf(t, repochange.RegisterCredentialObserver, root, tc.rel, credBefore)
			testutil.FailErr(t, "rotate "+tc.rel, os.WriteFile(filepath.Join(root, filepath.FromSlash(tc.rel)), []byte("SECRET="+tc.rotated+"\n"), 0o600))
			testutil.AwaitClosed(t, "credential epoch advanced by the "+tc.rel+" write", published)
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

func TestReviewBoundaryCredentialEditsReachIndex(t *testing.T) {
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
		const addedSecret = "seam-adopted-sub-3333"
		testutil.FailErr(t, "mkdir build/added", os.MkdirAll(addedDir, 0o755))
		testutil.FailErr(t, "write build/added/.env", os.WriteFile(addedEnv, []byte("TOKEN="+addedSecret+"\n"), 0o600))
		testutil.WaitFor(t, "adopted boundary subtree secret observed", func() bool {
			_ = awaitCredentials(t.Context(), fx.files)
			return activeCredentialSecrets(fx.files, "proj-1")[addedSecret]
		})
	})

	// Recipient controls for rotated boundary value through real screened provider
	// and controlled http_request tool transport.
	const rotatedVal = "seam-build-rot-2222"
	const allowedControl = "seam-allowed-control-plain-text"
	matcher := buildTestSecretMatcher(t, fx.files, "proj-1")
	assertScreenedProviderRecipientControl(t, fx.files, matcher, rotatedVal, allowedControl)
	assertControlledToolRecipientControl(t, fx.root, fx.files, matcher, rotatedVal, allowedControl)
}

