package search

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestWorktreeDirectoryReuseFourDirectoryFixtureAndMutations(t *testing.T) {
	logs := discoveryCapture(t)
	h := newHarness(t, map[string]string{
		"a.go": "package main\n",
	})
	initGitCheckout(t, h.root, nil)

	extBase := externalNonTempDir(t)
	wt := filepath.Join(extBase, "wt-discovery")
	gitCmd(t, h.root, "worktree", "add", "-q", "-b", "feat/discovery", wt)

	// Make wt contain exactly four directories: ".", ".hidden", "pkg", "src" (".git" is a regular pointer file).
	files := map[string]string{
		"src/target.go":     "source",
		".hidden/target.go": "hidden",
		"pkg/target.go":     "package",
	}
	for i := range 20 {
		files[fmt.Sprintf("src/noise-%02d.txt", i)] = "noise"
	}
	seed(t, wt, files)

	installTreeGrants(t, h, wt)
	catalog := discoveryCatalog(t)
	h.owners.Catalog = catalog
	h.cwd = wt

	root := sourcecatalog.Root{ID: h.tc.Source.ActiveRootID, Path: wt}
	project := h.tc.Identity.ProjectID
	var previous sourcecatalog.WorkCounters
	checkReads := func(preparations, reuses, mutations int64) {
		t.Helper()
		work, err := catalog.Trees.ProductWorkCounters(t.Context(), project, root)
		testutil.FailErr(t, "read catalog work counters", err)
		validations := work.MembershipValidationReads - previous.MembershipValidationReads
		reads := work.DirReads - previous.DirReads
		// Each warm reuse needs one validation. A changed directory can need
		// one too when its timestamps match the previous observation.
		if validations < reuses || validations > reuses+mutations || reads != preparations+validations || work.PublishedBatches != 0 {
			t.Fatalf("catalog work %+v -> %+v for preparations=%d reuses=%d mutations=%d", previous, work, preparations, reuses, mutations)
		}
		if repochange.DirWatched(wt, ".") {
			t.Fatal("external worktree acquired a watcher")
		}
		previous = work
	}

	for attempt := range 2 {
		r := h.exec("", "find", ".", "-name", "target.go")
		r.expect(t, "linked worktree find", "./.hidden/target.go\n./pkg/target.go\n./src/target.go\n", "", 0)
		work := logs.records[r.execution]
		if work["held_directory_remaining"] != 0 || work["identity_descriptor_remaining"] != 0 {
			t.Fatalf("attempt %d leaked descriptors: %v", attempt, work)
		}
		checkReads(work["directory_preparations"], work["directory_reuses"], 0)
		if attempt == 0 && work["directory_preparations"] != 4 {
			t.Fatalf("cold preparations = %v, want 4", work)
		}
		if attempt == 1 && (work["directory_reuses"] != 4 || work["directory_live_lists"] != 0 || work["directory_preparations"] != 0 || work["shared_root_opens"] != 1) {
			t.Fatalf("warm membership work = %v", work)
		}
	}

	// Mutate only src. The other three directories can still reuse their observations.
	testutil.FailErr(t, "add descendant", os.WriteFile(filepath.Join(wt, "src/added-target.go"), []byte("added"), 0o644))
	testutil.FailErr(t, "rename descendant", os.Rename(filepath.Join(wt, "src/target.go"), filepath.Join(wt, "src/moved.go")))
	afterMut := h.exec("", "find", ".", "-name", "*target.go")
	afterMut.expect(t, "after src mutation", "./.hidden/target.go\n./pkg/target.go\n./src/added-target.go\n", "", 0)
	mutWork := logs.records[afterMut.execution]
	if mutWork["directory_reuses"] != 3 || mutWork["directory_preparations"] != 1 {
		t.Fatalf("expected 3 reuses and 1 rebuild after single-dir mutation, got %v", mutWork)
	}

	// Another reader may publish the changed membership before find reaches src.
	checkReads(1, 3, 1)
	if mutWork["held_directory_remaining"] != 0 || mutWork["identity_descriptor_remaining"] != 0 {
		t.Fatalf("mutation leaked descriptors: %v", mutWork)
	}
	testutil.FailErr(t, "rename published descendant", os.Rename(filepath.Join(wt, "src/added-target.go"), filepath.Join(wt, "src/refreshed-target.go")))
	observation, err := catalog.Directories.ObserveDirectory(t.Context(), project, root, "src", sourcecatalog.DirectoryRead{})
	testutil.FailErr(t, "publish changed src membership", err)
	if !observation.Complete {
		t.Fatalf("src membership is incomplete: %+v", observation)
	}
	checkReads(1, 0, 1)
	refreshed := h.exec("", "find", ".", "-name", "*target.go")
	refreshed.expect(t, "after published src mutation", "./.hidden/target.go\n./pkg/target.go\n./src/refreshed-target.go\n", "", 0)
	if work := logs.records[refreshed.execution]; work["directory_reuses"] != 4 || work["directory_preparations"] != 0 || work["held_directory_remaining"] != 0 || work["identity_descriptor_remaining"] != 0 {
		t.Fatalf("expected 4 reuses after src membership was published, got %v", work)
	}

	checkReads(0, 4, 0)
}

func TestWorktreeDirectoryLiveParityAndRevocation(t *testing.T) {
	logs := discoveryCapture(t)
	h := newHarness(t, map[string]string{
		".gitignore":        "ignored.txt\n",
		"a.txt":             "alpha\n",
		"ignored.txt":       "ignored\n",
		"sub/target.go":     "NeedleToken\n",
		".hidden/secret.go": "NeedleToken\n",
	})
	initGitCheckout(t, h.root, nil)

	extBase := externalNonTempDir(t)
	wt := filepath.Join(extBase, "wt-parity")
	gitCmd(t, h.root, "worktree", "add", "-q", "-b", "feat/parity", wt)
	seed(t, wt, map[string]string{
		"ignored.txt":       "ignored\n",
		".hidden/secret.go": "NeedleToken\n",
	})
	symlink(t, "sub", filepath.Join(wt, "link-sub"))
	symlink(t, "missing-target", filepath.Join(wt, "dangling"))

	installTreeGrants(t, h, wt)

	catalog := discoveryCatalog(t)
	h.cwd = wt
	for _, argv := range [][]string{
		{"find", "."},
		{"find", "-L", ".", "-name", "*.go"},
		{"grep", "-rn", "NeedleToken", "."},
		{"rg", "NeedleToken"},
		{"rg", "-uu", "NeedleToken"},
		{"tree", "-a"},
	} {
		t.Run(fmt.Sprint(argv), func(t *testing.T) {
			h.owners.Catalog = nil
			live := h.exec("", argv...)
			h.owners.Catalog = catalog
			cold := h.exec("", argv...)
			warm := h.exec("", argv...)
			for name, got := range map[string]run{"cold": cold, "warm": warm} {
				if got.stdout != live.stdout || got.stderr != live.stderr || got.result != live.result || fmt.Sprint(got.err) != fmt.Sprint(live.err) {
					t.Fatalf("%s diverged from live:\ngot  %+v\nlive %+v", name, got, live)
				}
			}
		})
	}

	// Restricted ReadGlobs on an external checkout must take the live fallback without caching partial views.
	origBoundary := h.boundary
	h.boundary = sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{{
		ID: h.tc.ProfileID(), Tools: map[string]bool{"read": true, "find": true}, ReadGlobs: []string{".", "sub", "sub/**"},
	}})
	h.owners.Revisions.Boundary = h.boundary
	h.owners.Catalog = catalog
	restrictedRun := h.exec("", "find", "sub", "-name", "*.go")
	restrictedRun.expect(t, "restricted glob sub walk", "sub/target.go\n", "", 0)
	if logs.records[restrictedRun.execution]["directory_reuses"] != 0 || logs.records[restrictedRun.execution]["directory_preparations"] != 0 {
		t.Fatalf("restricted visibility floor should use live fallback, got %v", logs.records[restrictedRun.execution])
	}
	h.boundary = origBoundary
	h.owners.Revisions.Boundary = origBoundary

	// Revoking the grant must immediately deny access despite warm catalog entries.
	h.tc.Files.PathGrants = nil
	h.cwd = "."
	revoked := h.exec("", "find", wt, "-name", "*.go")
	revoked.refused(t, "revoked grant denied", "SURVEY_PATH_ESCAPE")

	// Cancellation releases reader pins cleanly.
	installTreeGrants(t, h, wt)
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	paths, err := projectpaths.NewProgramPaths(t.Context(), h.boundary, h.tc, wt)
	testutil.FailErr(t, "bind paths", err)
	_, _ = invokeSearch(h.owners, canceledCtx, h.tc, paths, h.dispatch, requestFor(h, "find", "."), streamsFor())
	testutil.FailErr(t, "drain catalog after canceled walk", catalog.Drain(context.Background()))
}
