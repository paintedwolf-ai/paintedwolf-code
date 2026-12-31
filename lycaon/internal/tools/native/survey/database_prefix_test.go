package survey

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
)

func sortedFilePaths(files []graph.File) []string {
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = f.Path
	}
	slices.Sort(out)
	return out
}

func sortGraphFiles(files []graph.File) []graph.File {
	out := slices.Clone(files)
	slices.SortFunc(out, func(a, b graph.File) int { return cmp.Compare(a.Path, b.Path) })
	return out
}

func writeSurveyFixtureFile(t *testing.T, root, rel string, data []byte) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(full), 0o700))
	testutil.FailErr(t, "write "+rel, os.WriteFile(full, data, 0o600))
}

// TestDatabaseViewPrefixAndPathBeyondFileCap verifies A10 at the listing layer:
// with a 3N-file fixture across a/, b/, c/ and file cap N, FilesUnder("c/") and
// FilesAt("c/...") return every matching file completely both before and after
// a full listing that hits the cap, without opening non-matching directories.
func TestDatabaseViewPrefixAndPathBeyondFileCap(t *testing.T) {
	const capN = 4
	root := t.TempDir()
	var wantC []string
	for _, dir := range []string{"a", "b", "c"} {
		for i := range capN {
			rel := fmt.Sprintf("%s/%02d.py", dir, i)
			writeSurveyFixtureFile(t, root, rel, []byte(fmt.Sprintf("def f_%s_%d(): return %d\n", dir, i, i)))
			if dir == "c" {
				wantC = append(wantC, rel)
			}
		}
	}
	repochangetest.Watch(t, root)
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"

	t.Run("prefix_before_and_after_full_listing", func(t *testing.T) {
		ctx := t.Context()
		viewBefore, _, _ := scopedSource(t, root, tc)
		viewBefore.MaxFiles = capN
		var opened []string
		origCapture := viewBefore.Capture
		viewBefore.Capture = func(ctx context.Context, path string) (sourceview.InventoryCapture, error) {
			rel, err := filepath.Rel(root, path)
			if err == nil {
				opened = append(opened, filepath.ToSlash(rel))
			}
			return origCapture(ctx, path)
		}

		underFirst, err := viewBefore.FilesUnder(ctx, graph.ReadsPath, "c/")
		testutil.FailErr(t, "FilesUnder before full listing", err)
		if got := sortedFilePaths(underFirst); !slices.Equal(got, wantC) {
			t.Fatalf("FilesUnder(c/) before full listing = %v, want %v", got, wantC)
		}
		for _, p := range opened {
			if !strings.HasPrefix(p, "c/") {
				t.Fatalf("FilesUnder(c/) opened file outside prefix: %s", p)
			}
		}

		full, err := viewBefore.Files(ctx, graph.ReadsPath)
		if !errors.Is(err, graph.ErrInventoryPartial) || len(full) != capN {
			t.Fatalf("Files() = (%d files, %v), want (%d, ErrInventoryPartial)", len(full), err, capN)
		}

		underAgain, err := viewBefore.FilesUnder(ctx, graph.ReadsPath, "C/")
		testutil.FailErr(t, "FilesUnder cached case-folded", err)
		if !slices.Equal(sortGraphFiles(underAgain), sortGraphFiles(underFirst)) {
			t.Fatalf("cached FilesUnder(C/) diverged from FilesUnder(c/)")
		}

		viewAfter, _, _ := scopedSource(t, root, tc)
		viewAfter.MaxFiles = capN
		fullAfter, err := viewAfter.Files(ctx, graph.ReadsPath)
		if !errors.Is(err, graph.ErrInventoryPartial) || len(fullAfter) != capN {
			t.Fatalf("viewAfter.Files() = (%d files, %v), want (%d, ErrInventoryPartial)", len(fullAfter), err, capN)
		}
		underAfter, err := viewAfter.FilesUnder(ctx, graph.ReadsPath, "c/")
		testutil.FailErr(t, "FilesUnder after partial full listing", err)
		if !slices.Equal(sortGraphFiles(underAfter), sortGraphFiles(underFirst)) {
			t.Fatalf("FilesUnder(c/) after full listing = %v, want %v", sortedFilePaths(underAfter), wantC)
		}

		viewPath, _, _ := scopedSource(t, root, tc)
		viewPath.MaxFiles = capN
		if _, err := viewPath.Files(ctx, graph.ReadsPath); !errors.Is(err, graph.ErrInventoryPartial) {
			t.Fatalf("viewPath.Files() err = %v, want ErrInventoryPartial", err)
		}
		target := "c/02.py"
		exact, err := viewPath.FilesAt(ctx, graph.ReadsPath, target)
		testutil.FailErr(t, "FilesAt beyond cap after partial full listing", err)
		if len(exact) != 1 || exact[0].Path != target {
			t.Fatalf("FilesAt(%q) = %+v, want single %s", target, exact, target)
		}
	})

	t.Run("exact_cap_complete_and_cap_plus_one_partial", func(t *testing.T) {
		ctx := t.Context()
		capRoot := t.TempDir()
		for i := range capN {
			writeSurveyFixtureFile(t, capRoot, fmt.Sprintf("exact/%02d.py", i), []byte("x = 1\n"))
			writeSurveyFixtureFile(t, capRoot, fmt.Sprintf("over/%02d.py", i), []byte("x = 1\n"))
		}
		writeSurveyFixtureFile(t, capRoot, fmt.Sprintf("over/%02d.py", capN), []byte("x = 1\n"))
		for i := range capN {
			writeSurveyFixtureFile(t, capRoot, fmt.Sprintf("draftover/%02d.py", i), []byte("x = 1\n"))
		}
		repochangetest.Watch(t, capRoot)
		tcCap := testfixture.Context(capRoot)
		tcCap.Identity.ProjectID = "p"
		docs := &databaseDrafts{drafts: map[string]tools.EditorDocumentText{
			"draftover/extra.py": {ID: "draft-extra", RootID: "r1", Path: "draftover/extra.py", Revision: 1, Text: "x = 2\n", Dirty: true, Absent: true},
		}}
		tcCap.Source.EditorDocuments = docs

		v, _, _ := scopedSource(t, capRoot, tcCap)
		v.MaxFiles = capN

		exactFiles, err := v.FilesUnder(ctx, graph.ReadsPath, "exact/")
		testutil.FailErr(t, "FilesUnder exact cap", err)
		if len(exactFiles) != capN {
			t.Fatalf("FilesUnder(exact/) = %d files, want %d", len(exactFiles), capN)
		}

		overFiles, err := v.FilesUnder(ctx, graph.ReadsPath, "over/")
		if !errors.Is(err, graph.ErrInventoryPartial) || len(overFiles) != capN {
			t.Fatalf("FilesUnder(over/) = (%d files, %v), want (%d, ErrInventoryPartial)", len(overFiles), err, capN)
		}

		draftOverFiles, err := v.FilesUnder(ctx, graph.ReadsPath, "draftover/")
		if !errors.Is(err, graph.ErrInventoryPartial) || len(draftOverFiles) != capN {
			t.Fatalf("FilesUnder(draftover/) = (%d files, %v), want (%d, ErrInventoryPartial)", len(draftOverFiles), err, capN)
		}
	})

	t.Run("directory_pruning_skips_non_matching_subtrees", func(t *testing.T) {
		ctx := t.Context()
		pruneRoot := t.TempDir()
		for _, rel := range []string{"src/a.py", "src/sub/b.py", "src2/c.py", "lib/d.py", "other/deep/e.py"} {
			writeSurveyFixtureFile(t, pruneRoot, rel, []byte("x = 1\n"))
		}
		tcPrune := testfixture.Context(pruneRoot)
		tcPrune.Identity.ProjectID = "p"
		v, _, _ := scopedSource(t, pruneRoot, tcPrune)
		visitedDirs := map[string]int{}
		origFilter := v.Scope.Filter
		v.Scope.Filter = func(rel string, dir bool) bool {
			if dir {
				visitedDirs[rel]++
			}
			return origFilter == nil || origFilter(rel, dir)
		}
		files, err := v.FilesUnder(ctx, graph.ReadsPath, "src/")
		testutil.FailErr(t, "FilesUnder(src/)", err)
		if got := sortedFilePaths(files); !slices.Equal(got, []string{"src/a.py", "src/sub/b.py"}) {
			t.Fatalf("FilesUnder(src/) = %v", got)
		}
		for _, skipped := range []string{"src2", "lib", "other", "other/deep"} {
			if visitedDirs[skipped] != 0 {
				t.Fatalf("non-matching directory %q was visited %d times", skipped, visitedDirs[skipped])
			}
		}
	})
}

// TestDatabaseViewPrefixMatchesSQLPrefixSemantics verifies A11: for prefixes
// covering mid-filename splits, ASCII case folding, sibling directories,
// '_' for any character, literal '%', unsaved drafts, draft-only files, ignored/filtered
// paths, and oversized files, FilesUnder returns the exact subset of the full
// listing accepted by relation.MatchesPrefix.
func TestDatabaseViewPrefixMatchesSQLPrefixSemantics(t *testing.T) {
	root := t.TempDir()
	ctx := t.Context()
	writeSurveyFixtureFile(t, root, ".gitignore", []byte("src/ignored.py\n"))
	diskFiles := map[string][]byte{
		"src/alpha.py":        []byte("def disk_alpha(): return 1\n"),
		"src/alpha_extra.py":  []byte("def extra(): return 2\n"),
		"src/nested/beta.py":  []byte("def beta(): return 3\n"),
		"src/ignored.py":      []byte("def ignored(): return 4\n"),
		"src/blocked/hide.py": []byte("def hidden(): return 5\n"),
		"SrcDir/MixedCase.py": []byte("def mixed(): return 6\n"),
		"src2/sibling.py":     []byte("def sibling(): return 7\n"),
		"lit_under/a_b.py":    []byte("def under(): return 8\n"),
		"litXunder/aXb.py":    []byte("def xunder(): return 9\n"),
		"lit%pct/a%b.py":      []byte("def pct(): return 10\n"),
		"litXpct/aXb.py":      []byte("def xpct(): return 11\n"),
		"src/huge.go":         makeOversizedPayload("package src\nfunc Huge() {}\n", graph.MaxFileBytes+128, 'Z'),
	}
	for rel, data := range diskFiles {
		writeSurveyFixtureFile(t, root, rel, data)
	}
	repochangetest.Watch(t, root)

	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	docs := &databaseDrafts{drafts: map[string]tools.EditorDocumentText{
		"src/alpha.py":        {ID: "d-alpha", RootID: "r1", Path: "src/alpha.py", Revision: 2, Text: "def draft_alpha(): return 100\n", Dirty: true, Absent: false},
		"src/draft_only.py":   {ID: "d-only", RootID: "r1", Path: "src/draft_only.py", Revision: 1, Text: "def draft_only(): return 200\n", Dirty: true, Absent: true},
		"src/blocked/open.py": {ID: "d-block", RootID: "r1", Path: "src/blocked/open.py", Revision: 1, Text: "def blocked(): return 0\n", Dirty: true, Absent: true},
	}}
	tc.Source.EditorDocuments = docs

	newView := func() *DatabaseView {
		v, _, _ := scopedSource(t, root, tc)
		origFilter := v.Scope.Filter
		v.Scope.Filter = func(rel string, dir bool) bool {
			if dir && rel == "src/blocked" {
				return false
			}
			return origFilter == nil || origFilter(rel, dir)
		}
		return v
	}

	oracleView := newView()
	fullFiles, err := oracleView.Files(ctx, graph.ReadsPath)
	testutil.FailErr(t, "full oracle listing", err)
	fullFiles = sortGraphFiles(fullFiles)

	prefixes := []string{
		"",
		"src/",
		"SRC/",
		"src",
		"src/alpha",
		"src/ALPHA_",
		"src/nested/",
		"SrcDir/",
		"srcdir/mixed",
		"SRCDIR/",
		"src2/",
		"lit_under/",
		"lit_under/a_b",
		"lit_under/a__",
		"_it_",
		"lit%pct/",
		"lit%pct/a%b",
		"nonexistent/",
	}

	for _, prefix := range prefixes {
		t.Run("prefix="+prefix, func(t *testing.T) {
			var want []graph.File
			for _, f := range fullFiles {
				if relation.MatchesPrefix(f.Path, prefix) {
					want = append(want, f)
				}
			}

			// Verify both on a cold view (direct prefix scan) and on a view
			// where full listing already completed.
			coldView := newView()
			gotCold, err := coldView.FilesUnder(ctx, graph.ReadsPath, prefix)
			testutil.FailErr(t, "cold FilesUnder", err)
			if !slices.Equal(sortGraphFiles(gotCold), want) {
				t.Fatalf("cold FilesUnder(%q) = %v, want %v", prefix, sortedFilePaths(gotCold), sortedFilePaths(want))
			}

			warmGot, err := oracleView.FilesUnder(ctx, graph.ReadsPath, prefix)
			testutil.FailErr(t, "warm FilesUnder", err)
			if !slices.Equal(sortGraphFiles(warmGot), want) {
				t.Fatalf("warm FilesUnder(%q) = %v, want %v", prefix, sortedFilePaths(warmGot), sortedFilePaths(want))
			}

			if prefix == "src/" {
				for _, f := range gotCold {
					switch f.Path {
					case "src/alpha.py":
						got, err := coldView.Read(ctx, f)
						testutil.FailErr(t, "read modified draft", err)
						if string(got) != "def draft_alpha(): return 100\n" {
							t.Fatalf("src/alpha.py returned %q, want draft text", got)
						}
					case "src/draft_only.py":
						got, err := coldView.Read(ctx, f)
						testutil.FailErr(t, "read draft-only file", err)
						if string(got) != "def draft_only(): return 200\n" {
							t.Fatalf("src/draft_only.py returned %q, want draft text", got)
						}
					case "src/huge.go":
						if _, err := coldView.Read(ctx, f); !errors.Is(err, graph.ErrOversized) {
							t.Fatalf("Read(src/huge.go) err = %v, want ErrOversized", err)
						}
						hdr, err := coldView.Header(ctx, f)
						testutil.FailErr(t, "Header oversized under prefix", err)
						if !strings.HasPrefix(string(hdr), "package src\n") {
							t.Fatalf("Header(src/huge.go) prefix mismatch")
						}
					}
				}
			}
		})
	}
}
