package search

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workcount"
)

func TestReadtagsProjectTagsPassiveWarmRevokedAndRescoped(t *testing.T) {
	h := newHarness(t, map[string]string{
		"public/a.go": "package public\n\nfunc PublicSym() {}\n",
		"secret/b.go": "package secret\n\nfunc SecretSym() {}\n",
		"extra/c.go":  "package extra\n\nfunc ExtraSym() {}\n",
		".env":        "API_KEY=do-not-read\n",
	})
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("HOME", cfgDir)

	// Configure sandbox profiles with distinct ReadGlobs so CompileReadScope produces
	// distinct AdmitsCacheKeys for initial, revoked, and re-scoped authority.
	toolsMap := map[string]bool{"read": true, "grep": true, "find": true, "stat": true, "list_dir": true}
	boundary := sandbox.NewBoundary(sandbox.Config{
		ProjectRootRequired: true,
		RejectSymlinkEscape: true,
	}, []sandbox.ToolProfile{
		{ID: "scope-public-secret", Tools: toolsMap, ReadGlobs: []string{".", "public/**", "secret/**"}},
		{ID: "scope-public-only", Tools: toolsMap, ReadGlobs: []string{".", "public/**"}},
		{ID: "scope-public-extra", Tools: toolsMap, ReadGlobs: []string{".", "public/**", "extra/**"}},
	})
	h.boundary = boundary
	h.owners.Revisions.Boundary = boundary

	cat := sourcecatalog.New()
	t.Cleanup(func() { _ = cat.Drain(context.Background()) })
	h.owners.Catalog = cat

	unbind := repochange.RegisterObserver(func(_ context.Context, event repochange.Event) {
		if event.ProjectDir == h.root && event.Kind == repochange.WorktreeChanged && len(event.Paths) > 0 {
			cat.InvalidateRoot(h.root, event.Paths...)
		}
	})
	t.Cleanup(unbind)
	repochangetest.Watch(t, h.root)
	testutil.WaitFor(t, "watcher coverage complete for readtags", func() bool {
		cov := repochange.Coverage(h.root)
		return cov.Watching && cov.Complete && !cov.Faulted
	})

	rootID := h.tc.Source.Roots[0].ID
	walksBefore := workcount.For("catalog_walks_completed").Count(rootID)
	writeAdmitsBefore := workcount.For("catalog_write_admissions").Count("acquired")
	declScanned := workcount.For("catalog_declaration_files_scanned")

	// 1. Cold readtags --project-tags under scope-public-secret (skips .env and extra/).
	h.tc.Identity.Agent = "scope-public-secret"
	cold := h.exec("", "readtags", "--project-tags", "-l")
	if cold.err != nil || cold.result.Status != 0 {
		t.Fatalf("cold readtags failed: status=%d err=%v stderr=%q", cold.result.Status, cold.err, cold.stderr)
	}
	if !strings.Contains(cold.stdout, "PublicSym\t") || !strings.Contains(cold.stdout, "SecretSym\t") {
		t.Fatalf("cold readtags missing expected symbols:\n%s", cold.stdout)
	}
	if strings.Contains(cold.stdout, "ExtraSym\t") {
		t.Fatalf("cold readtags leaked denied ExtraSym:\n%s", cold.stdout)
	}
	if got := workcount.For("catalog_walks_completed").Count(rootID) - walksBefore; got != 0 {
		t.Fatalf("cold readtags started %d tree-index walks, want 0", got)
	}
	if got := workcount.For("catalog_write_admissions").Count("acquired") - writeAdmitsBefore; got != 0 {
		t.Fatalf("cold readtags triggered %d tree-index write admissions, want 0", got)
	}

	// 2. Warm readtags --project-tags under the same AdmitsCacheKey scans 0 files and 0 tree-index walks.
	scannedBeforeWarm := declScanned.Count(rootID)
	warm := h.exec("", "readtags", "--project-tags", "PublicSym")
	if warm.err != nil || warm.result.Status != 0 {
		t.Fatalf("warm readtags failed: status=%d err=%v stderr=%q", warm.result.Status, warm.err, warm.stderr)
	}
	if !strings.Contains(warm.stdout, "PublicSym\t") {
		t.Fatalf("warm readtags missing PublicSym:\n%s", warm.stdout)
	}
	if got := declScanned.Count(rootID) - scannedBeforeWarm; got != 0 {
		t.Fatalf("warm readtags scanned %d files, want 0", got)
	}
	if got := workcount.For("catalog_write_admissions").Count("acquired") - writeAdmitsBefore; got != 0 {
		t.Fatalf("warm readtags triggered %d tree-index write admissions, want 0", got)
	}

	// 3. Revoked authority (scope-public-only): SecretSym MUST NOT leak.
	h.tc.Identity.Agent = "scope-public-only"
	revoked := h.exec("", "readtags", "--project-tags", "-l")
	if revoked.err != nil || revoked.result.Status != 0 {
		t.Fatalf("revoked readtags failed: status=%d err=%v stderr=%q", revoked.result.Status, revoked.err, revoked.stderr)
	}
	if !strings.Contains(revoked.stdout, "PublicSym\t") {
		t.Fatalf("revoked readtags missing PublicSym:\n%s", revoked.stdout)
	}
	if strings.Contains(revoked.stdout, "SecretSym\t") || strings.Contains(revoked.stdout, "ExtraSym\t") {
		t.Fatalf("revoked readtags leaked unauthorized symbol:\n%s", revoked.stdout)
	}

	// 4. Re-scoped authority (scope-public-extra): ExtraSym appears, SecretSym stays excluded,
	//    and a repeated lookup under scope-public-extra reuses without rescanning.
	h.tc.Identity.Agent = "scope-public-extra"
	rescoped := h.exec("", "readtags", "--project-tags", "-l")
	if rescoped.err != nil || rescoped.result.Status != 0 {
		t.Fatalf("rescoped readtags failed: status=%d err=%v stderr=%q", rescoped.result.Status, rescoped.err, rescoped.stderr)
	}
	if !strings.Contains(rescoped.stdout, "PublicSym\t") || !strings.Contains(rescoped.stdout, "ExtraSym\t") {
		t.Fatalf("rescoped readtags missing expected symbols:\n%s", rescoped.stdout)
	}
	if strings.Contains(rescoped.stdout, "SecretSym\t") {
		t.Fatalf("rescoped readtags leaked SecretSym:\n%s", rescoped.stdout)
	}

	scannedBeforeRescopedWarm := declScanned.Count(rootID)
	rescopedWarm := h.exec("", "readtags", "--project-tags", "ExtraSym")
	if rescopedWarm.err != nil || rescopedWarm.result.Status != 0 {
		t.Fatalf("rescoped warm readtags failed: status=%d err=%v stderr=%q", rescopedWarm.result.Status, rescopedWarm.err, rescopedWarm.stderr)
	}
	if !strings.Contains(rescopedWarm.stdout, "ExtraSym\t") {
		t.Fatalf("rescoped warm readtags missing ExtraSym:\n%s", rescopedWarm.stdout)
	}
	if got := declScanned.Count(rootID) - scannedBeforeRescopedWarm; got != 0 {
		t.Fatalf("rescoped warm readtags scanned %d files, want 0", got)
	}
	if got := workcount.For("catalog_walks_completed").Count(rootID) - walksBefore; got != 0 {
		t.Fatalf("total readtags tree-index walks = %d, want 0", got)
	}
	if got := workcount.For("catalog_write_admissions").Count("acquired") - writeAdmitsBefore; got != 0 {
		t.Fatalf("total readtags tree-index write admissions = %d, want 0", got)
	}
}

func TestReadtagsPassiveCoverageAcrossReopen(t *testing.T) {
	h := newHarness(t, map[string]string{
		"a.go":     "package p\nfunc SearchOne() {}\n",
		"src/b.go": "package p\nfunc SearchTwo() {}\n",
	})
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	repochangetest.Watch(t, h.root)
	rootID := h.tc.Source.Roots[0].ID
	declarationWalks := workcount.For("catalog_declaration_tree_walks")
	scans := workcount.For("catalog_declaration_files_scanned")
	treeWalks := workcount.For("catalog_walks_completed")
	read := func(want string, wantWalks, wantScans int64, query ...string) {
		t.Helper()
		beforeWalk, beforeScan, beforeTree := declarationWalks.Count(rootID), scans.Count(rootID), treeWalks.Count(rootID)
		args := []string{"readtags", "--project-tags", "-F", `(list $name ":" $input ":" $line #t)`}
		got := h.exec("", append(args, query...)...)
		testutil.FailErr(t, "read project tags", got.err)
		if got.result.Status != 0 || got.stdout != want {
			t.Fatalf("query %q status %d output %q stderr %q", query, got.result.Status, got.stdout, got.stderr)
		}
		walks, scanned, trees := declarationWalks.Count(rootID)-beforeWalk, scans.Count(rootID)-beforeScan, treeWalks.Count(rootID)-beforeTree
		if walks != wantWalks || scanned != wantScans || trees != 0 {
			t.Fatalf("query %q declaration walks/scans and catalog walks = %d/%d/%d, want %d/%d/0", query, walks, scanned, trees, wantWalks, wantScans)
		}
	}
	const exact = "SearchOne:a.go:2\n"
	for _, expectedScans := range []int64{2, 0} {
		cat := sourcecatalog.New()
		h.owners.Catalog = cat
		read(exact, 1, expectedScans, "SearchOne")
		read(exact+"SearchTwo:src/b.go:2\n", 0, 0, "-p", "Search")
		testutil.FailErr(t, "close catalog", cat.Drain(t.Context()))
	}
}

// An independent index consumer may already have discovered files outside the
// command's read scope. The command can reuse its own verified subset, without
// extending that proof to a different profile.
func TestReadtagsScopedReuseAlongsideCatalog(t *testing.T) {
	h := newHarness(t, map[string]string{
		"public/a.go": "package p\nfunc VisibleOne() {}\n",
		"secret/b.go": "package p\nfunc VisibleTwo() {}\n",
		".env":        "TOKEN=unreadable\n",
	})
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("HOME", cfg)
	tools := map[string]bool{"read": true, "grep": true, "find": true, "stat": true, "list_dir": true}
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{
		{ID: "one", Tools: tools, ReadGlobs: []string{".", "public/**"}},
		{ID: "two", Tools: tools, ReadGlobs: []string{".", "public/**", "secret/**"}},
	})
	h.boundary = boundary
	h.owners.Revisions.Boundary = boundary
	cat := sourcecatalog.New()
	t.Cleanup(func() { testutil.FailErr(t, "close catalog", cat.Drain(context.Background())) })
	h.owners.Catalog = cat
	repochangetest.Watch(t, h.root)
	root := sourcecatalog.Root{ID: h.tc.Source.Roots[0].ID, Path: h.root}
	testutil.WaitFor(t, "independent catalog ready", func() bool {
		reader, _, err := cat.Trees.OpenIndex(t.Context(), h.tc.Identity.ProjectID, root, 0)
		testutil.FailErr(t, "independent discovery", err)
		if reader == nil {
			return false
		}
		proof, frontier, err := reader.ValidateScopeCoverage(t.Context(), ".")
		testutil.FailErr(t, "validate catalog", err)
		testutil.FailErr(t, "close reader", reader.Close())
		return proof.Clean() && len(frontier) == 0
	})
	discoveries := workcount.For("catalog_declaration_catalog_discoveries")
	scans := workcount.For("catalog_declaration_files_scanned")
	for _, profile := range []string{"one", "two"} {
		h.tc.Identity.Agent = profile
		want := "VisibleOne\n"
		if profile == "two" {
			want += "VisibleTwo\n"
		}
		for attempt := range 2 {
			before, read := discoveries.Count(root.ID), scans.Count(root.ID)
			r := h.exec("", "readtags", "--project-tags", "-F", "(list $name #t)", "-p", "Visible")
			testutil.FailErr(t, "scoped readtags", r.err)
			if r.result.Status != 0 || r.stdout != want {
				t.Fatalf("%s status=%d stdout=%q stderr=%q", profile, r.result.Status, r.stdout, r.stderr)
			}
			wantWork := int64(1 - attempt)
			if d, n := discoveries.Count(root.ID)-before, scans.Count(root.ID)-read; d != wantWork || n != wantWork {
				t.Fatalf("%s query %d catalog discoveries=%d scans=%d, want %d each", profile, attempt, d, n, wantWork)
			}
		}
	}
}

// One file that cannot be used takes away its own declarations only. The rest is
// printed, and the status says that the list is not complete.
func TestReadtagsProjectTagsPrintsWhatIsKnown(t *testing.T) {
	large := strings.Repeat("// padding\n", 5<<20/len("// padding\n"))
	h := newHarness(t, map[string]string{
		"good.go":   "package p\n\nfunc UsableGood() {}\n",
		"broken.go": "package p\n\nfunc UsableBefore() {}\n\nfunc (\n",
		"huge.go":   "package p\n\nfunc UsableHuge() {}\n" + large,
		"video.bin": "\x00\x01" + large,
	})
	cat := sourcecatalog.New()
	t.Cleanup(func() { _ = cat.Drain(context.Background()) })
	h.owners.Catalog = cat
	scanned := workcount.For("catalog_declaration_files_scanned")
	rootID := h.tc.Source.Roots[0].ID
	for _, scans := range []int64{4, 0} {
		before := scanned.Count(rootID)
		got := h.exec("", "readtags", "--project-tags", "-l")
		if got.err != nil || got.result.Status == 0 {
			t.Fatalf("status = %d (%v), want an incomplete list", got.result.Status, got.err)
		}
		if !strings.Contains(got.stdout, "UsableGood") || !strings.Contains(got.stdout, "UsableBefore") || strings.Contains(got.stdout, "UsableHuge") {
			t.Fatalf("tags:\n%s", got.stdout)
		}
		if !strings.Contains(got.stderr, "broken.go") || !strings.Contains(got.stderr, "huge.go") || strings.Contains(got.stderr, "video.bin") {
			t.Fatalf("files named as incomplete:\n%s", got.stderr)
		}
		if n := scanned.Count(rootID) - before; n != scans {
			t.Fatalf("scanned %d files, want %d", n, scans)
		}
	}
}
