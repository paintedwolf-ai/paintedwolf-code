package search

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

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
		testutil.FailErr(t, "chmod denied", os.Chmod(deniedDir, 0o000))
		t.Cleanup(func() { _ = os.Chmod(deniedDir, 0o755) })
		// Allow fsnotify chmod event to advance repochange epoch before warming catalog.
		time.Sleep(150 * time.Millisecond)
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
			work := logs.records[onRun.execution]
			if work["indexed_plans"] < 1 {
				t.Fatalf("expected indexed_plans >= 1 for %v, got work=%v", argv, work)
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
