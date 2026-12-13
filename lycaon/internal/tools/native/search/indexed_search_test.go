package search

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

// chmodAndSyncWatch applies mode after Watch is bound and waits for the watcher
// to observe and settle the inode metadata change so no late event arrives
// mid-assertion after the catalog settles.
func chmodAndSyncWatch(t *testing.T, root, dir string, mode os.FileMode) {
	t.Helper()
	before := repochange.CurrentEpoch(root)
	testutil.FailErr(t, "chmod "+dir, os.Chmod(dir, mode))
	testutil.WaitFor(t, "watcher observes chmod on "+dir, func() bool {
		return repochange.CurrentEpoch(root) != before
	})
	if status := repochange.SettleRootStatus(t.Context(), root, 5*time.Second); status != repochange.SettleQuiet {
		t.Fatalf("watcher did not settle quiet after chmod on %s: status=%v", dir, status)
	}
}

func warmWatchedCatalog(t *testing.T, h *harness) *sourcecatalog.Catalog {
	t.Helper()
	repochangetest.Acquire(t)
	repochangetest.Watch(t, h.root)
	cat := discoveryCatalog(t)
	root := sourcecatalog.Root{ID: h.tc.Source.Roots[0].ID, Path: h.root}
	deadline := time.Now().Add(15 * time.Second)
	for {
		reader, status, err := cat.Trees.OpenIndex(t.Context(), h.tc.Identity.ProjectID, root, 2*time.Second)
		testutil.FailErr(t, "open warm catalog index", err)
		if reader != nil {
			testutil.FailErr(t, "close warm catalog reader", reader.Close())
		}
		if status.State == sourcecatalog.StateReady && status.Complete && !status.Refreshing {
			return cat
		}
		if time.Now().After(deadline) {
			t.Fatalf("catalog did not settle ready+complete: status=%+v", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func assertParity(t *testing.T, h *harness, cat *sourcecatalog.Catalog, label string, argv ...string) (offRun, onRun run) {
	t.Helper()
	h.owners.Catalog = cat
	h.owners.PlanMode = PlanModeForceOff
	offRun = h.exec("", argv...)

	h.owners.PlanMode = PlanModeForceOn
	onRun = h.exec("", argv...)
	h.owners.PlanMode = PlanModeAuto

	if offRun.stdout != onRun.stdout || offRun.stderr != onRun.stderr || offRun.result != onRun.result || fmt.Sprint(offRun.err) != fmt.Sprint(onRun.err) {
		t.Fatalf("%s parity mismatch for %v:\nOFF: status=%d err=%v stdout=%q stderr=%q\nON:  status=%d err=%v stdout=%q stderr=%q",
			label, argv,
			offRun.result.Status, offRun.err, offRun.stdout, offRun.stderr,
			onRun.result.Status, onRun.err, onRun.stdout, onRun.stderr)
	}
	return offRun, onRun
}

func TestRgNullFlagContentAndFileList(t *testing.T) {
	h := newHarness(t, map[string]string{
		"a.go":      "needle one\n",
		"b.go":      "other line\n",
		"sub/c.go":  "needle two\n",
		"sub/d.txt": "plain\n",
	})
	h.exec("", "rg", "--files", "-0").expect(t, "rg --files -0", "a.go\x00b.go\x00sub/c.go\x00sub/d.txt\x00", "", 0)
	h.exec("", "rg", "--files", "--null").expect(t, "rg --files --null", "a.go\x00b.go\x00sub/c.go\x00sub/d.txt\x00", "", 0)
	h.exec("", "rg", "-0", "needle").expect(t, "rg -0 content", "a.go\x00needle one\nsub/c.go\x00needle two\n", "", 0)
	h.exec("", "rg", "--null", "-l", "needle").expect(t, "rg --null -l", "a.go\x00sub/c.go\x00", "", 0)
	h.exec("", "rg", "-0", "--files-without-match", "needle").expect(t, "rg -0 files-without-match", "b.go\x00sub/d.txt\x00", "", 0)
	h.exec("", "rg", "-0", "-c", "needle").expect(t, "rg -0 -c", "a.go\x001\nsub/c.go\x001\n", "", 0)
}

func TestIndexedRgFileListParityA01(t *testing.T) {
	files := map[string]string{
		".gitignore":               "ignored/\n*.log\n!important.log\n",
		".hidden/secret.go":        "package secret\n",
		"a!b":                      "punct1\n",
		"a-b":                      "punct2\n",
		"a.b":                      "punct3\n",
		"a/b/c.txt":                "nested\n",
		"a/b-1.txt":                "sibling\n",
		"a_b":                      "punct4\n",
		"app.log":                  "ignored log\n",
		"important.log":            "reincluded log\n",
		"ignored/drop.go":          "ignored dir\n",
		"src/main.go":              "package main\n",
		"src/main_test.go":         "package main\n",
		"src/helper.py":            "print('hi')\n",
		"docs/readme.md":           "# docs\n",
		"docs/notes.txt":           "notes\n",
		".paintedwolf/rules.yaml":  "rules: true\n",
		".paintedwolf/recovery/r1": "recovery\n",
	}
	h := newHarness(t, files)
	symlink(t, "src/main.go", filepath.Join(h.root, "link_file.go"))
	symlink(t, "docs", filepath.Join(h.root, "link_docs"))
	symlink(t, "..", filepath.Join(h.root, "src/loop"))

	deniedDir := filepath.Join(h.root, "denied")
	if os.Geteuid() != 0 {
		testutil.FailErr(t, "mkdir denied", os.MkdirAll(deniedDir, 0o755))
		testutil.FailErr(t, "write denied child", os.WriteFile(filepath.Join(deniedDir, "secret.txt"), []byte("x"), 0o644))
	}

	repochangetest.Acquire(t)
	repochangetest.Watch(t, h.root)
	if os.Geteuid() != 0 {
		t.Cleanup(func() { _ = os.Chmod(deniedDir, 0o755) })
		chmodAndSyncWatch(t, h.root, deniedDir, 0o000)
	}
	cat := discoveryCatalog(t)
	root := sourcecatalog.Root{ID: h.tc.Source.Roots[0].ID, Path: h.root}
	deadline := time.Now().Add(15 * time.Second)
	for {
		reader, status, err := cat.Trees.OpenIndex(t.Context(), h.tc.Identity.ProjectID, root, 2*time.Second)
		testutil.FailErr(t, "open warm catalog index", err)
		if reader != nil {
			testutil.FailErr(t, "close warm catalog reader", reader.Close())
		}
		if status.State == sourcecatalog.StateReady && status.Complete && !status.Refreshing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("catalog did not settle ready+complete: status=%+v", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	logs := discoveryCapture(t)

	cases := [][]string{
		{"rg", "--files"},
		{"rg", "--files", "."},
		{"rg", "--files", "-0"},
		{"rg", "--files", "--null", "src"},
		{"rg", "--files", "-g", "*.go"},
		{"rg", "--files", "-g", "*.go", "-g", "!*_test.go"},
		{"rg", "--files", "-g", "!*.log"},
		{"rg", "--files", "-g", "src/*.go"},
		{"rg", "--files", "-g", "!docs"},
		{"rg", "--files", "-t", "go"},
		{"rg", "--files", "-t", "py"},
		{"rg", "--files", "-T", "txt", "-T", "md"},
		{"rg", "--files", "--hidden"},
		{"rg", "--files", "--no-ignore"},
		{"rg", "--files", "-u"},
		{"rg", "--files", "-uu"},
		{"rg", "--files", "src", "docs"},
		{"rg", "--files", "src", "src"},
		{"rg", "--files", "src/main.go", "docs"},
		{"rg", "--files", "-L", "docs"},
		{"rg", "--files", "-L", "src"},
	}

	for _, argv := range cases {
		t.Run(strings.Join(argv, " "), func(t *testing.T) {
			_, onRun := assertParity(t, h, cat, "rg-files", argv...)
			// Multi-operand runs with pruning conservatively decline indexed
			// narrowing under traversal_visits limits to preserve exact
			// cross-root/live-only limit crossings; single-operand cases must
			// still take the indexed plan.
			isMultiOperand := strings.Join(argv, " ") == "rg --files src docs" ||
				strings.Join(argv, " ") == "rg --files src src" ||
				strings.Join(argv, " ") == "rg --files src/main.go docs"
			if !isMultiOperand {
				work := logs.records[onRun.execution]
				if work["indexed_plans"] < 1 {
					t.Fatalf("expected indexed_plans >= 1 for %v, got work=%v", argv, work)
				}
			}
		})
	}

	// Subdirectory cwd parity.
	h.cwd = "src"
	for _, argv := range [][]string{
		{"rg", "--files"},
		{"rg", "--files", "."},
		{"rg", "--files", "-g", "*.go"},
		{"rg", "--files", "-0"},
	} {
		t.Run("cwd-src "+strings.Join(argv, " "), func(t *testing.T) {
			assertParity(t, h, cat, "rg-cwd", argv...)
		})
	}
	h.cwd = "."

	// Text search regression control: content search still matches identically.
	h.owners.Catalog = nil
	liveContent := h.exec("", "rg", "-n", "package", "src")
	h.owners.Catalog = cat
	indexedContent := h.exec("", "rg", "-n", "package", "src")
	if liveContent.stdout != indexedContent.stdout || liveContent.stderr != indexedContent.stderr || liveContent.result != indexedContent.result {
		t.Fatalf("text search regression: live=%+v indexed=%+v", liveContent, indexedContent)
	}
}

func TestIndexedFindParityAndProvenKindA02(t *testing.T) {
	files := map[string]string{
		".git/HEAD":               "ref: refs/heads/main\n",
		".hidden/target.go":       "hidden\n",
		"a!b":                     "p1\n",
		"a-b":                     "p2\n",
		"a.b":                     "p3\n",
		"a/b/c.txt":               "nested\n",
		"a/b-1.txt":               "sibling\n",
		"a_b":                     "p4\n",
		"src/Target.go":           "upper\n",
		"src/target.go":           "lower\n",
		"src/nested/deep.txt":     "deep\n",
		"docs/guide.md":           "guide\n",
		".paintedwolf/rules.yaml": "rules\n",
	}
	h := newHarness(t, files)
	symlink(t, "src/target.go", filepath.Join(h.root, "link_file"))
	symlink(t, "docs", filepath.Join(h.root, "link_dir"))

	cat := warmWatchedCatalog(t, h)
	logs := discoveryCapture(t)

	// Eligible read-only conjunctions must use indexed_plans >= 1 and achieve
	// exact byte-for-byte parity with PlanModeForceOff.
	indexedCases := [][]string{
		{"find", "."},
		{"find", ".", "-print0"},
		{"find", ".", "-name", "target.go"},
		{"find", ".", "-iname", "target.go"},
		{"find", ".", "-path", "./src/*.go"},
		{"find", ".", "-ipath", "./src/*target*"},
		{"find", ".", "-type", "f"},
		{"find", ".", "-type", "d"},
		{"find", ".", "-type", "l"},
		{"find", ".", "-type", "f", "-name", "*.go", "-print0"},
		{"find", ".", "-mindepth", "1", "-maxdepth", "1"},
		{"find", ".", "-maxdepth", "0"},
		{"find", ".", "-mindepth", "2", "-type", "f"},
		{"find", "src", "docs", "-type", "f"},
		{"find", ".", "-type", "f", "-type", "d"},
	}

	for _, argv := range indexedCases {
		t.Run("indexed "+strings.Join(argv, " "), func(t *testing.T) {
			_, onRun := assertParity(t, h, cat, "find-indexed", argv...)
			work := logs.records[onRun.execution]
			if work["indexed_plans"] < 1 {
				t.Fatalf("expected indexed_plans >= 1 for %v, got work=%v", argv, work)
			}
		})
	}

	// Proven-kind matrix verification: warm non-following -type f/d/l on a
	// clean catalog without .git must perform zero per-candidate lstat calls.
	cleanH := newHarness(t, map[string]string{
		"src/a.go":   "a",
		"src/b.txt":  "b",
		"docs/c.md":  "c",
		"docs/d.txt": "d",
	})
	symlink(t, "src/a.go", filepath.Join(cleanH.root, "lnk"))
	cleanCat := warmWatchedCatalog(t, cleanH)
	for _, typ := range []string{"f", "d", "l"} {
		t.Run("proven-kind-"+typ, func(t *testing.T) {
			offRun, onRun := assertParity(t, cleanH, cleanCat, "proven-kind", "find", ".", "-type", typ)
			offWork := logs.records[offRun.execution]
			onWork := logs.records[onRun.execution]
			if onWork["indexed_plans"] < 1 {
				t.Fatalf("expected indexed_plans >= 1, got %v", onWork)
			}
			// Only the starting operand "." is statted (entry_metadata_reads == 1).
			if onWork["entry_metadata_reads"] != 1 {
				t.Fatalf("type %s: expected 1 metadata read (start operand only), got on=%v off=%v", typ, onWork, offWork)
			}
		})
	}

	// Kind replacement + invalidation fallback: replace a regular file with a
	// directory and invalidate the catalog; verify parity with live traversal.
	testutil.FailErr(t, "remove src/a.go", os.Remove(filepath.Join(cleanH.root, "src/a.go")))
	testutil.FailErr(t, "mkdir src/a.go", os.MkdirAll(filepath.Join(cleanH.root, "src/a.go"), 0o755))
	testutil.FailErr(t, "write nested", os.WriteFile(filepath.Join(cleanH.root, "src/a.go/child.go"), []byte("x"), 0o644))
	cleanCat.InvalidateRoot(cleanH.root, "src/a.go", "src/a.go/child.go")
	assertParity(t, cleanH, cleanCat, "kind-replacement-dir", "find", ".", "-type", "d")
	assertParity(t, cleanH, cleanCat, "kind-replacement-file", "find", ".", "-type", "f")

	// Unhandled expressions, follow modes, -prune, -exec, -delete, OR/NOT, and
	// metadata predicates without proof must stay on the ordinary walker.
	ordinaryCases := [][]string{
		{"find", "-L", ".", "-type", "f"},
		{"find", "-H", "link_dir", "-type", "f"},
		{"find", ".", "-path", "./src", "-prune", "-o", "-type", "f", "-print"},
		{"find", ".", "!", "-name", "*.txt", "-type", "f"},
		{"find", ".", "-name", "*.go", "-o", "-name", "*.md"},
		{"find", ".", "-type", "f", "-size", "+0c"},
		{"find", ".", "-type", "f", "-perm", "644"},
		{"find", ".", "-name", "target.go", "-exec", "echo", "{}", ";"},
		{"find", "-d", ".", "-type", "f"},
	}

	for _, argv := range ordinaryCases {
		t.Run("ordinary "+strings.Join(argv, " "), func(t *testing.T) {
			_, onRun := assertParity(t, h, cat, "find-ordinary", argv...)
			work := logs.records[onRun.execution]
			if work["indexed_plans"] != 0 {
				t.Fatalf("expected ordinary walker (indexed_plans == 0) for %v, got work=%v", argv, work)
			}
		})
	}

	// -delete stays on ordinary walker and preserves deletion semantics.
	delH := newHarness(t, map[string]string{"keep.txt": "k", "drop.tmp": "d"})
	delCat := warmWatchedCatalog(t, delH)
	delH.owners.Catalog = delCat
	delH.owners.PlanMode = PlanModeForceOn
	delRun := delH.exec("", "find", ".", "-name", "*.tmp", "-delete")
	delRun.expect(t, "find -delete", "", "", 0)
	if work := logs.records[delRun.execution]; work["indexed_plans"] != 0 {
		t.Fatalf("expected -delete to use ordinary walker, got %v", work)
	}
	if len(delH.removals.removed) != 1 || delH.removals.removed[0] != "drop.tmp" {
		t.Fatalf("unexpected removals: %v", delH.removals.removed)
	}
}

func TestWarm10kSelectiveReductionAndParity(t *testing.T) {
	files := make(map[string]string, 10010)
	for d := range 100 {
		dir := fmt.Sprintf("pkg%02d", d)
		for f := range 100 {
			files[fmt.Sprintf("%s/file_%03d.txt", dir, f)] = "noise\n"
		}
		if d%10 == 0 {
			files[fmt.Sprintf("%s/target_needle.go", dir)] = "package target\n"
		}
	}
	h := newHarness(t, files)
	cat := warmWatchedCatalog(t, h)
	logs := discoveryCapture(t)

	sha := func(s string) string {
		sum := sha256.Sum256([]byte(s))
		return hex.EncodeToString(sum[:])
	}

	checkGate := func(name string, argv ...string) {
		t.Helper()
		h.owners.Catalog = cat
		h.owners.PlanMode = PlanModeForceOff
		offRun := h.exec("", argv...)
		if offRun.err != nil || offRun.result.Status != 0 {
			t.Fatalf("%s forced-off failed: err=%v result=%+v stderr=%q", name, offRun.err, offRun.result, offRun.stderr)
		}

		h.owners.PlanMode = PlanModeAuto
		onRun := h.exec("", argv...)
		if onRun.err != nil || onRun.result.Status != 0 {
			t.Fatalf("%s auto failed: err=%v result=%+v stderr=%q", name, onRun.err, onRun.result, onRun.stderr)
		}

		if sha(offRun.stdout) != sha(onRun.stdout) || offRun.result.Status != onRun.result.Status {
			t.Fatalf("%s SHA-256/status mismatch:\noff sha=%s status=%d\non  sha=%s status=%d",
				name, sha(offRun.stdout), offRun.result.Status, sha(onRun.stdout), onRun.result.Status)
		}

		offWork := logs.records[offRun.execution]
		onWork := logs.records[onRun.execution]
		if onWork["indexed_plans"] < 1 {
			t.Fatalf("%s expected indexed_plans >= 1, got %v", name, onWork)
		}
		if offWork["entries"] < 10000 {
			t.Fatalf("%s expected forced-off entries >= 10000, got %v", name, offWork)
		}
		maxAllowedEntries := offWork["entries"] / 10 // >= 90% reduction
		if onWork["entries"] > maxAllowedEntries {
			t.Fatalf("%s failed >=90%% entry reduction: on=%d off=%d (max allowed %d)",
				name, onWork["entries"], offWork["entries"], maxAllowedEntries)
		}
		if onWork["entry_metadata_reads"] >= offWork["entry_metadata_reads"] {
			t.Fatalf("%s expected fewer metadata reads: on=%d off=%d",
				name, onWork["entry_metadata_reads"], offWork["entry_metadata_reads"])
		}
		if onWork["directory_live_lists"] != 0 {
			t.Fatalf("%s expected 0 directory_live_lists on warm catalog, got %d", name, onWork["directory_live_lists"])
		}
		t.Logf("%s: entries %d -> %d (%.2f%% reduction), metadata_reads %d -> %d, rows_examined=%d",
			name,
			offWork["entries"], onWork["entries"],
			100.0*(1.0-float64(onWork["entries"])/float64(offWork["entries"])),
			offWork["entry_metadata_reads"], onWork["entry_metadata_reads"],
			onWork["indexed_rows_examined"])
	}

	checkGate("rg-files-selective", "rg", "--files", "-g", "*target_needle*")
	checkGate("rg-files-type-go", "rg", "--files", "-t", "go")
	checkGate("find-selective-name-type", "find", ".", "-type", "f", "-name", "target_needle.go")
}

func TestIndexedTraversalVisitsParity(t *testing.T) {
	// Directory-heavy tree: 60 empty directories and only 2 regular files.
	files := map[string]string{
		"a_first.go": "package a\n",
		"z_late.go":  "package z\n",
	}
	for i := range 60 {
		files[fmt.Sprintf("dir_%02d/", i)] = ""
	}
	h := newHarness(t, files)
	cat := warmWatchedCatalog(t, h)

	// Total entries under "." = 1 (root) + 62 (60 dirs + 2 files) = 63.
	for _, limit := range []int64{10, 30, 62, 63, 64} {
		h.owners.overrides = map[string]int64{"traversal_visits": limit}
		for _, argv := range [][]string{
			{"rg", "--files", "-g", "*.nomatch"},
			{"rg", "--files", "-g", "*z_late.go"},
			{"find", ".", "-name", "*.nomatch"},
			{"find", ".", "-type", "f", "-name", "z_late.go"},
		} {
			t.Run(fmt.Sprintf("dirheavy-limit-%d-%s", limit, strings.Join(argv, "_")), func(t *testing.T) {
				offRun, onRun := assertParity(t, h, cat, "traversal-visits-dirheavy", argv...)
				if limit < 63 {
					offRun.refused(t, "off over limit", "COMMAND_LIMIT_EXCEEDED")
					onRun.refused(t, "on over limit", "COMMAND_LIMIT_EXCEEDED")
				}
			})
		}
	}

	// Multiple operands where d1 fits under traversal_visits and d2 crosses it.
	multiFiles := map[string]string{}
	for i := range 25 {
		multiFiles[fmt.Sprintf("d1/f_%02d.go", i)] = "package d1\n"
		multiFiles[fmt.Sprintf("d2/f_%02d.go", i)] = "package d2\n"
	}
	mh := newHarness(t, multiFiles)
	mcat := warmWatchedCatalog(t, mh)
	// d1 = 1 + 25 = 26 visits; d1 + d2 = 52 visits.
	for _, limit := range []int64{25, 26, 40, 51, 52, 53} {
		mh.owners.overrides = map[string]int64{"traversal_visits": limit}
		for _, argv := range [][]string{
			{"find", "d1", "d2", "-type", "f", "-name", "*.go"},
			{"find", "d1", "d2", "-name", "*.nomatch"},
			{"rg", "--files", "-g", "*.go", "d1", "d2"},
			{"rg", "--files", "-g", "*.nomatch", "d1", "d2"},
		} {
			t.Run(fmt.Sprintf("multi-limit-%d-%s", limit, strings.Join(argv, "_")), func(t *testing.T) {
				assertParity(t, mh, mcat, "traversal-visits-multi", argv...)
			})
		}
	}
}

func TestIndexedMidIterationInvalidation(t *testing.T) {
	files := map[string]string{
		"a/f1.go": "a1\n",
		"a/f2.go": "a2\n",
		"b/f3.go": "b3\n",
		"c/f4.go": "c4\n",
		"d/f5.go": "d5\n",
		"e/f6.go": "e6\n",
	}
	for _, cmd := range []struct {
		name string
		argv []string
		want []string
	}{
		{
			name: "rg-files-mid-invalidation",
			argv: []string{"rg", "--files", "-g", "*.go"},
			want: []string{"a/f1.go", "a/f2.go", "b/f3.go", "c/f4.go", "d/f5.go", "e/f6.go", "e/f7_new.go"},
		},
		{
			name: "find-mid-invalidation",
			argv: []string{"find", ".", "-type", "f", "-name", "*.go"},
			want: []string{"./a/f1.go", "./a/f2.go", "./b/f3.go", "./c/f4.go", "./d/f5.go", "./e/f6.go", "./e/f7_new.go"},
		},
	} {
		t.Run(cmd.name, func(t *testing.T) {
			h := newHarness(t, files)
			// Include an early denied directory ("0_denied") so an already-consumed
			// live frontier precedes the mid-iteration invalidation and must NOT be re-walked.
			deniedDir := filepath.Join(h.root, "0_denied")
			if os.Geteuid() != 0 {
				testutil.FailErr(t, "mkdir 0_denied", os.MkdirAll(deniedDir, 0o755))
				testutil.FailErr(t, "write 0_denied/x.txt", os.WriteFile(filepath.Join(deniedDir, "x.txt"), []byte("x"), 0o644))
			}
			repochangetest.Acquire(t)
			repochangetest.Watch(t, h.root)
			if os.Geteuid() != 0 {
				t.Cleanup(func() { _ = os.Chmod(deniedDir, 0o755) })
				chmodAndSyncWatch(t, h.root, deniedDir, 0o000)
			}
			cat := discoveryCatalog(t)
			root := sourcecatalog.Root{ID: h.tc.Source.Roots[0].ID, Path: h.root}
			deadline := time.Now().Add(15 * time.Second)
			for {
				reader, status, err := cat.Trees.OpenIndex(t.Context(), h.tc.Identity.ProjectID, root, 2*time.Second)
				testutil.FailErr(t, "open warm catalog", err)
				if reader != nil {
					testutil.FailErr(t, "close warm reader", reader.Close())
				}
				if status.State == sourcecatalog.StateReady && status.Complete && !status.Refreshing {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("catalog did not settle: %+v", status)
				}
				time.Sleep(10 * time.Millisecond)
			}

			h.owners.Catalog = cat
			h.owners.PlanMode = PlanModeAuto
			h.owners.indexedPageSize = 2
			triggered := false
			h.owners.onIndexedPage = func(pageNum int) {
				if pageNum == 1 && !triggered {
					triggered = true
					// Mutate the tree and invalidate catalog after page 1 has been read
					// (and after 0_denied frontier is consumed), so page 2 hits ErrCoverageInvalidated.
					_ = os.WriteFile(filepath.Join(h.root, "e/f7_new.go"), []byte("new\n"), 0o644)
					cat.InvalidateRoot(h.root, "e/f7_new.go")
				}
			}
			defer func() { h.owners.onIndexedPage = nil }()

			var stdout, stderr bytes.Buffer
			req := requestFor(h, cmd.argv...)
			streams := commandprogram.Streams{Input: commandprogram.NullInput(), Output: &stdout, Error: &stderr}
			res, err := invokeSearch(h.owners, t.Context(), h.tc, mustPaths(t, h), h.dispatch, req, streams)
			if err != nil {
				t.Fatalf("ErrCoverageInvalidated or unexpected error leaked: %v (res=%+v)", err, res)
			}
			if !triggered {
				t.Fatal("expected mid-iteration invalidation hook to fire on page 1")
			}
			gotLines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
			seen := map[string]int{}
			for _, line := range gotLines {
				seen[line]++
				if seen[line] > 1 {
					t.Fatalf("duplicate output line %q in %v", line, gotLines)
				}
			}
			for _, wantLine := range cmd.want {
				if seen[wantLine] != 1 {
					t.Fatalf("missing expected line %q in output %v", wantLine, gotLines)
				}
			}
			if os.Geteuid() != 0 {
				if count := strings.Count(stderr.String(), "0_denied"); count != 1 {
					t.Fatalf("expected 0_denied diagnostic exactly once (no re-walk), got %d in %q", count, stderr.String())
				}
			}
		})
	}
}

func TestIndexedDeniedSubtreeWithoutHits(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 000 does not deny root")
	}
	files := map[string]string{
		"src/target.go":     "package src\n",
		"denied/other.txt":  "no go files here\n",
		"denied2/secret.go": "package secret\n",
	}
	h := newHarness(t, files)
	denied := filepath.Join(h.root, "denied")
	denied2 := filepath.Join(h.root, "denied2")

	repochangetest.Acquire(t)
	repochangetest.Watch(t, h.root)
	t.Cleanup(func() {
		_ = os.Chmod(denied, 0o755)
		_ = os.Chmod(denied2, 0o755)
	})
	chmodAndSyncWatch(t, h.root, denied, 0o000)

	cat := discoveryCatalog(t)
	root := sourcecatalog.Root{ID: h.tc.Source.Roots[0].ID, Path: h.root}
	deadline := time.Now().Add(15 * time.Second)
	for {
		reader, status, err := cat.Trees.OpenIndex(t.Context(), h.tc.Identity.ProjectID, root, 2*time.Second)
		testutil.FailErr(t, "open warm catalog", err)
		if reader != nil {
			testutil.FailErr(t, "close warm reader", reader.Close())
		}
		if status.State == sourcecatalog.StateReady && status.Complete && !status.Refreshing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("catalog did not settle: %+v", status)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Selective queries with NO hits inside denied/ must still emit Permission
	// denied and match forced-off status/stderr/stdout byte-for-byte.
	for _, argv := range [][]string{
		{"rg", "--files", "-g", "*.go"},
		{"find", ".", "-name", "*.go"},
	} {
		t.Run("zero-hit-denied-"+argv[0], func(t *testing.T) {
			offRun, onRun := assertParity(t, h, cat, "zero-hit-denied", argv...)
			if !strings.Contains(onRun.stderr, "denied") {
				t.Fatalf("expected denied diagnostic on stderr, got on=%q off=%q", onRun.stderr, offRun.stderr)
			}
			if onRun.result.Status == 0 {
				t.Fatalf("expected non-zero status for denied dir, got %+v", onRun.result)
			}
		})
	}

	// Now chmod 000 denied2 AFTER warm (contains matching secret.go) -> must
	// not leak denied2/secret.go and must match forced-off parity.
	testutil.FailErr(t, "chmod denied2 after warm", os.Chmod(denied2, 0o000))
	for _, argv := range [][]string{
		{"rg", "--files", "-g", "*.go"},
		{"find", ".", "-name", "*.go"},
	} {
		t.Run("post-warm-denied-"+argv[0], func(t *testing.T) {
			_, onRun := assertParity(t, h, cat, "post-warm-denied", argv...)
			if strings.Contains(onRun.stdout, "secret.go") {
				t.Fatalf("denied2/secret.go leaked on stdout: %q", onRun.stdout)
			}
			if !strings.Contains(onRun.stderr, "denied2") {
				t.Fatalf("expected denied2 diagnostic on stderr, got %q", onRun.stderr)
			}
		})
	}
}

func TestIndexedEarlyPipeClose(t *testing.T) {
	files := make(map[string]string, 200)
	for i := range 200 {
		files[fmt.Sprintf("dir_%02d/file_%03d.go", i/20, i)] = "package p\n"
	}
	h := newHarness(t, files)
	cat := warmWatchedCatalog(t, h)
	h.owners.Catalog = cat
	h.owners.PlanMode = PlanModeAuto
	h.owners.indexedPageSize = 4

	for _, tc := range []struct {
		name string
		argv []string
		want string
	}{
		{name: "rg-files", argv: []string{"rg", "--files"}, want: "dir_00/file_000.go\n"},
		{name: "find", argv: []string{"find", ".", "-type", "f"}, want: "./dir_00/file_000.go\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr, pw, err := os.Pipe()
			testutil.FailErr(t, "create os pipe", err)
			t.Cleanup(func() {
				_ = pr.Close()
				_ = pw.Close()
			})
			var stderr bytes.Buffer
			done := make(chan error, 1)
			go func() {
				req := requestFor(h, tc.argv...)
				streams := commandprogram.Streams{Input: commandprogram.NullInput(), Output: pw, Error: &stderr}
				_, err := invokeSearch(h.owners, t.Context(), h.tc, mustPaths(t, h), h.dispatch, req, streams)
				_ = pw.Close()
				done <- err
			}()
			line, readErr := bufio.NewReader(pr).ReadString('\n')
			testutil.FailErr(t, "read first line", readErr)
			testutil.FailErr(t, "close pipe reader early", pr.Close())
			if line != tc.want {
				t.Fatalf("first line = %q, want %q", line, tc.want)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("indexed producer hung after early pipe close")
			}
		})
	}
}

func TestIndexedFindUnicodeCaseFoldParity(t *testing.T) {
	h := newHarness(t, map[string]string{
		"src/sample.go":      "ascii\n",
		"src/\u017fample.go": "long-s\n",
		"src/k\u212a.go":     "kelvin\n",
		"src/other.txt":      "noise\n",
	})
	cat := warmWatchedCatalog(t, h)
	for _, argv := range [][]string{
		{"find", ".", "-iname", "sample.go"},
		{"find", ".", "-iname", "*ample*"},
		{"find", ".", "-iname", "k*.go"},
	} {
		t.Run(strings.Join(argv, " "), func(t *testing.T) {
			assertParity(t, h, cat, "unicode-casefold", argv...)
		})
	}
}

func assertThreeWayParity(t *testing.T, h *harness, cat *sourcecatalog.Catalog, label string, argv ...string) (offRun, onRun, autoRun run) {
	t.Helper()
	h.owners.Catalog = cat
	h.owners.PlanMode = PlanModeForceOff
	offRun = h.exec("", argv...)

	h.owners.PlanMode = PlanModeForceOn
	onRun = h.exec("", argv...)

	h.owners.PlanMode = PlanModeAuto
	autoRun = h.exec("", argv...)

	for _, pair := range []struct {
		mode string
		got  run
	}{{"ForceOn", onRun}, {"Auto", autoRun}} {
		if offRun.stdout != pair.got.stdout || offRun.stderr != pair.got.stderr || offRun.result != pair.got.result || fmt.Sprint(offRun.err) != fmt.Sprint(pair.got.err) {
			t.Fatalf("%s (%s) parity mismatch for %v:\nOFF: status=%d err=%v stdout=%q stderr=%q\n%s:  status=%d err=%v stdout=%q stderr=%q",
				label, pair.mode, argv,
				offRun.result.Status, offRun.err, offRun.stdout, offRun.stderr,
				pair.mode, pair.got.result.Status, pair.got.err, pair.got.stdout, pair.got.stderr)
		}
	}
	return offRun, onRun, autoRun
}

func TestIndexedPOSIXGlobClassParity(t *testing.T) {
	h := newHarness(t, map[string]string{
		"1.go":          "digit\n",
		"9.go":          "digit9\n",
		"a.go":          "alpha\n",
		"_.go":          "underscore\n",
		"Z.go":          "upper\n",
		"1a.go":         "digit-alpha\n",
		"foo3bar.go":    "mixed\n",
		"sub/2.go":      "sub-digit\n",
		"sub/notes.txt": "noise\n",
	})
	cat := warmWatchedCatalog(t, h)
	cases := [][]string{
		{"find", ".", "-name", "[[:digit:]].go"},
		{"find", ".", "-name", "[[:alpha:]_0-9].go"},
		{"find", ".", "-name", "[!0-9].go"},
		{"find", ".", "-name", "foo[[:digit:]]bar.go"},
		{"find", ".", "-name", "[[:digit:]][[:alpha:]].go"},
		{"find", ".", "-iname", "[[:digit:]][[:alpha:]].go"},
		{"find", ".", "-path", "./sub/[[:digit:]].go"},
		{"rg", "--files", "-g", "[[:digit:]].go"},
		{"rg", "--files", "-g", "[[:alpha:]_0-9].go"},
		{"rg", "--files", "-g", "[!0-9].go"},
		{"rg", "--files", "-g", "foo[[:digit:]]bar.go"},
		{"rg", "--files", "-g", "[[:digit:]][[:alpha:]].go"},
		{"rg", "--files", "-g", "sub/[[:digit:]].go"},
	}
	for _, argv := range cases {
		t.Run(strings.Join(argv, " "), func(t *testing.T) {
			offRun, _, _ := assertThreeWayParity(t, h, cat, "posix-glob", argv...)
			if offRun.stdout == "" {
				t.Fatalf("expected non-empty matches for %v", argv)
			}
		})
	}
}

func TestIndexedRgMultiOperandPrunedLimitAndResumedLimit(t *testing.T) {
	// (a) Small first operand with a pruned ignored subtree (25 files) + larger
	// second operand (40 visible files), tested at limits between actual (45)
	// and inflated (70) visit totals.
	files := map[string]string{
		".gitignore":      "small/ignored/\n",
		"small/keep_1.go": "package s1\n",
		"small/keep_2.go": "package s2\n",
	}
	for i := range 25 {
		files[fmt.Sprintf("small/ignored/drop_%02d.go", i)] = "ignored\n"
	}
	for i := range 40 {
		files[fmt.Sprintf("large/file_%02d.go", i)] = "package l\n"
	}
	h := newHarness(t, files)
	cat := warmWatchedCatalog(t, h)

	for _, limit := range []int64{44, 45, 55, 60, 75} {
		h.owners.overrides = map[string]int64{"traversal_visits": limit}
		t.Run(fmt.Sprintf("pruned-multi-limit-%d", limit), func(t *testing.T) {
			offRun, onRun, autoRun := assertThreeWayParity(t, h, cat, "pruned-multi-limit", "rg", "--files", "-g", "*.go", "small", "large")
			if limit == 44 {
				offRun.refused(t, "off over actual limit", "COMMAND_LIMIT_EXCEEDED")
				onRun.refused(t, "on over actual limit", "COMMAND_LIMIT_EXCEEDED")
				autoRun.refused(t, "auto over actual limit", "COMMAND_LIMIT_EXCEEDED")
			} else if offRun.result.Status != 0 {
				t.Fatalf("limit %d: expected success, got %+v err=%v", limit, offRun.result, offRun.err)
			}
		})
	}

	// (a2) Mixed roots / unindexed live-only second operand substantially larger
	// than root1*2 (~140): small indexed root1 (with pruned ignored subtree) +
	// larger unindexed authorized second root (250 visible .go files). Verify
	// exact output prefix, status, and diagnostics around the actual crossing (254).
	extDir := t.TempDir()
	for i := range 250 {
		p := filepath.Join(extDir, fmt.Sprintf("ext_%03d.go", i))
		testutil.FailErr(t, "write ext file", os.WriteFile(p, []byte("package ext\n"), 0o644))
	}
	extRoot := h.tc.Source.Roots[0]
	extRoot.ID = "ext-root"
	extRoot.Path = extDir
	h.tc.Source.Roots = append(h.tc.Source.Roots, extRoot)
	for _, limit := range []int64{240, 254, 255, 260, 270} {
		h.owners.overrides = map[string]int64{"traversal_visits": limit}
		t.Run(fmt.Sprintf("mixed-root-live-only-limit-%d", limit), func(t *testing.T) {
			offRun, onRun, autoRun := assertThreeWayParity(t, h, cat, "mixed-root-limit", "rg", "--files", "-g", "*.go", "small", extDir)
			if limit < 255 {
				offRun.refused(t, "off over mixed-root limit", "COMMAND_LIMIT_EXCEEDED")
				onRun.refused(t, "on over mixed-root limit", "COMMAND_LIMIT_EXCEEDED")
				autoRun.refused(t, "auto over mixed-root limit", "COMMAND_LIMIT_EXCEEDED")
			} else if offRun.result.Status != 0 {
				t.Fatalf("mixed-root limit %d: expected success, got %+v err=%v", limit, offRun.result, offRun.err)
			}
			if onRun.stdout != offRun.stdout || autoRun.stdout != offRun.stdout || onRun.stderr != offRun.stderr || autoRun.stderr != offRun.stderr {
				t.Fatalf("limit %d output/stderr mismatch vs ordinary traversal", limit)
			}
		})
	}

	// (b) Resumed path (ErrCoverageInvalidated) under a tight traversal_visits
	// limit: mid-iteration file additions push the resumed walk over the limit
	// and must return COMMAND_LIMIT_EXCEEDED cleanly with no duplicates.
	for _, tc := range []struct {
		name string
		argv []string
	}{
		{name: "resumed-limit-rg", argv: []string{"rg", "--files", "-g", "*.go"}},
		{name: "resumed-limit-find", argv: []string{"find", ".", "-type", "f", "-name", "*.go"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rh := newHarness(t, map[string]string{
				"a/f1.go": "a1\n",
				"a/f2.go": "a2\n",
				"b/f3.go": "b3\n",
				"c/f4.go": "c4\n",
				"d/f5.go": "d5\n",
			})
			rcat := warmWatchedCatalog(t, rh)
			rh.owners.Catalog = rcat
			rh.owners.PlanMode = PlanModeAuto
			rh.owners.indexedPageSize = 2
			// Initial tree has 10 entries (fits under 18); adding 20 files mid-run
			// pushes the resumed walk over 18.
			rh.owners.overrides = map[string]int64{"traversal_visits": 18}
			triggered := false
			rh.owners.onIndexedPage = func(pageNum int) {
				if pageNum == 1 && !triggered {
					triggered = true
					for i := range 20 {
						_ = os.WriteFile(filepath.Join(rh.root, fmt.Sprintf("d/extra_%02d.go", i)), []byte("x\n"), 0o644)
					}
					rcat.InvalidateRoot(rh.root, "d")
				}
			}
			defer func() { rh.owners.onIndexedPage = nil }()

			r := rh.exec("", tc.argv...)
			if !triggered {
				t.Fatal("expected mid-iteration invalidation hook to fire")
			}
			r.refused(t, "resumed tight limit", "COMMAND_LIMIT_EXCEEDED")
			lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
			seen := map[string]bool{}
			for _, line := range lines {
				if line == "" {
					continue
				}
				if seen[line] {
					t.Fatalf("duplicate line %q in resumed prefix %v", line, lines)
				}
				seen[line] = true
			}
		})
	}
}

func TestWarm100kBaselineVsIndexed(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 100k tree test in -short mode")
	}
	root := t.TempDir()
	resolved, err := filepath.EvalSymlinks(root)
	testutil.FailErr(t, "resolve temp root", err)

	// Build 200 dirs x 500 files = 100,000 files + 10 scattered targets.
	for d := range 200 {
		dirPath := filepath.Join(resolved, fmt.Sprintf("pkg%03d", d))
		testutil.FailErr(t, "mkdir", os.MkdirAll(dirPath, 0o755))
		for f := range 500 {
			p := filepath.Join(dirPath, fmt.Sprintf("file_%04d.txt", f))
			testutil.FailErr(t, "write file", os.WriteFile(p, nil, 0o644))
		}
		if d%20 == 0 {
			p := filepath.Join(dirPath, "target_needle.go")
			testutil.FailErr(t, "write target", os.WriteFile(p, []byte("package target\n"), 0o644))
		}
	}

	h := newHarness(t, nil)
	h.root = resolved
	h.tc.Source.Roots[0].Path = resolved

	repochangetest.Acquire(t)
	repochangetest.Watch(t, h.root)
	cat := discoveryCatalog(t)
	catRoot := sourcecatalog.Root{ID: h.tc.Source.Roots[0].ID, Path: h.root}
	suiteDeadline := time.Now().Add(5 * time.Minute)
	if dl, ok := t.Deadline(); ok {
		if headroom := dl.Add(-30 * time.Second); headroom.Before(suiteDeadline) {
			suiteDeadline = headroom
		}
	}
	var lastRev uint64
	lastAdvance := time.Now()
	const stallTimeout = 45 * time.Second
	for {
		reader, status, err := cat.Trees.OpenIndex(t.Context(), h.tc.Identity.ProjectID, catRoot, 5*time.Second)
		testutil.FailErr(t, "open warm 100k catalog", err)
		if reader != nil {
			testutil.FailErr(t, "close warm 100k reader", reader.Close())
		}
		if status.State == sourcecatalog.StateReady && status.Complete && !status.Refreshing {
			break
		}
		if status.Revision != lastRev {
			lastRev = status.Revision
			lastAdvance = time.Now()
		}
		now := time.Now()
		if now.After(suiteDeadline) {
			t.Fatalf("100k catalog did not settle within suite deadline (last_rev=%d): %+v", lastRev, status)
		}
		if now.Sub(lastAdvance) > stallTimeout {
			t.Fatalf("100k catalog stalled without revision progress for %s (rev=%d): %+v", stallTimeout, lastRev, status)
		}
		time.Sleep(25 * time.Millisecond)
	}

	logs := discoveryCapture(t)
	sha := func(s string) string {
		sum := sha256.Sum256([]byte(s))
		return hex.EncodeToString(sum[:])
	}

	for _, tc := range []struct {
		name string
		argv []string
	}{
		{name: "100k-rg-files-selective", argv: []string{"rg", "--files", "-g", "*target_needle*"}},
		{name: "100k-find-selective", argv: []string{"find", ".", "-type", "f", "-name", "target_needle.go"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.owners.Catalog = cat
			h.owners.PlanMode = PlanModeForceOff
			t0 := time.Now()
			offRun := h.exec("", tc.argv...)
			offDur := time.Since(t0)
			if offRun.err != nil || offRun.result.Status != 0 {
				t.Fatalf("baseline failed: err=%v res=%+v", offRun.err, offRun.result)
			}

			h.owners.PlanMode = PlanModeAuto
			t1 := time.Now()
			onRun := h.exec("", tc.argv...)
			onDur := time.Since(t1)
			if onRun.err != nil || onRun.result.Status != 0 {
				t.Fatalf("indexed failed: err=%v res=%+v", onRun.err, onRun.result)
			}

			if sha(offRun.stdout) != sha(onRun.stdout) || offRun.result.Status != onRun.result.Status {
				t.Fatalf("100k parity mismatch: off=%q on=%q", offRun.stdout, onRun.stdout)
			}
			offWork := logs.records[offRun.execution]
			onWork := logs.records[onRun.execution]
			if onWork["indexed_plans"] < 1 {
				t.Fatalf("expected indexed_plans >= 1, got %v", onWork)
			}
			if onWork["entries"] > offWork["entries"]/10 {
				t.Fatalf("failed >=90%% reduction: on=%d off=%d", onWork["entries"], offWork["entries"])
			}
			if onWork["directory_live_lists"] != 0 {
				t.Fatalf("expected 0 directory_live_lists, got %d", onWork["directory_live_lists"])
			}
			t.Logf("%s: off=%v on=%v (%.1fx) | entries %d -> %d (%.3f%% reduction) | metadata_reads %d -> %d | dir_live_lists %d -> %d | dir_reuses %d -> %d | rows_examined=%d candidates=%d",
				tc.name, offDur, onDur, float64(offDur)/float64(max(1, onDur)),
				offWork["entries"], onWork["entries"],
				100.0*(1.0-float64(onWork["entries"])/float64(offWork["entries"])),
				offWork["entry_metadata_reads"], onWork["entry_metadata_reads"],
				offWork["directory_live_lists"], onWork["directory_live_lists"],
				offWork["directory_reuses"], onWork["directory_reuses"],
				onWork["indexed_rows_examined"], onWork["indexed_candidates"])
		})
	}
}
