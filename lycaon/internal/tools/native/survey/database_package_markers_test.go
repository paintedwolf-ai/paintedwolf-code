package survey

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func qualifiedFunctionNames(rows [][]any, targetPath string) []string {
	var out []string
	for _, row := range rows {
		if row[3] == "function" && row[4] == targetPath {
			out = append(out, row[2].(string))
		}
	}
	slices.Sort(out)
	return out
}

func TestPythonPackageMarkersConsistentAcrossWideAndExactScans(t *testing.T) {
	defaultLimits := toolcontract.ProgramMemoryLimits{Working: 64 << 20, State: 64 << 20}

	assertWideAndExactMatch := func(t *testing.T, root string, mutateView func(*DatabaseView), want []string) {
		t.Helper()
		for _, order := range []string{"wide_then_exact", "exact_then_wide"} {
			t.Run(order, func(t *testing.T) {
				tc := testfixture.Context(root)
				tc.Identity.ProjectID = "p"
				v, src := scopedSourceWithOptions(t, root, tc, testfixture.Boundary(t), defaultLimits)
				if mutateView != nil {
					mutateView(v)
				}
				var wideSnap, exactSnap [][]any
				if order == "wide_then_exact" {
					w, err := src.Load(t.Context(), []string{"definitions"})
					testutil.FailErr(t, "wide Load", err)
					e, err := src.LoadPath(t.Context(), []string{"definitions"}, "src/pkg/core.py")
					testutil.FailErr(t, "exact LoadPath", err)
					wideSnap, exactSnap = w.Tables["definitions"], e.Tables["definitions"]
				} else {
					e, err := src.LoadPath(t.Context(), []string{"definitions"}, "src/pkg/core.py")
					testutil.FailErr(t, "exact LoadPath", err)
					w, err := src.Load(t.Context(), []string{"definitions"})
					testutil.FailErr(t, "wide Load", err)
					wideSnap, exactSnap = w.Tables["definitions"], e.Tables["definitions"]
				}
				gotWide := qualifiedFunctionNames(wideSnap, "src/pkg/core.py")
				gotExact := qualifiedFunctionNames(exactSnap, "src/pkg/core.py")
				if !slices.Equal(gotWide, want) || !slices.Equal(gotExact, want) {
					t.Fatalf("%s: wide=%v exact=%v, want %v", order, gotWide, gotExact, want)
				}
			})
		}
	}

	t.Run("oversized_init_marker_still_counts_as_present", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(root, "src", "pkg"), 0700))
		oversized := strings.Repeat("#", int(graph.MaxFileBytes)+64) + "\n"
		testutil.FailErr(t, "write oversized init", os.WriteFile(filepath.Join(root, "src", "pkg", "__init__.py"), []byte(oversized), 0600))
		testutil.FailErr(t, "write core", os.WriteFile(filepath.Join(root, "src", "pkg", "core.py"), []byte("def f(): return 1\n"), 0600))

		assertWideAndExactMatch(t, root, nil, []string{"pkg.core.f"})
	})

	t.Run("unreadable_init_marker_content_still_counts_as_present", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(root, "src", "pkg"), 0700))
		testutil.FailErr(t, "write init", os.WriteFile(filepath.Join(root, "src", "pkg", "__init__.py"), []byte("# init\n"), 0600))
		testutil.FailErr(t, "write core", os.WriteFile(filepath.Join(root, "src", "pkg", "core.py"), []byte("def f(): return 1\n"), 0600))

		assertWideAndExactMatch(t, root, func(v *DatabaseView) {
			orig := v.Capture
			v.Capture = func(ctx context.Context, abs string) (string, func(), error) {
				if filepath.Base(abs) == "__init__.py" {
					return "", nil, errors.New("simulated unreadable init content")
				}
				return orig(ctx, abs)
			}
		}, []string{"pkg.core.f"})
	})

	t.Run("unknown_folder_withholds_only_its_files_leaving_intact_package_unchanged", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "mkdir bad", os.MkdirAll(filepath.Join(root, "bad", "pkg"), 0700))
		testutil.FailErr(t, "mkdir good", os.MkdirAll(filepath.Join(root, "good", "pkg"), 0700))
		testutil.FailErr(t, "write bad init", os.WriteFile(filepath.Join(root, "bad", "pkg", "__init__.py"), []byte(""), 0600))
		testutil.FailErr(t, "write bad core", os.WriteFile(filepath.Join(root, "bad", "pkg", "a.py"), []byte("def bad_f(): return 1\n"), 0600))
		testutil.FailErr(t, "write good init", os.WriteFile(filepath.Join(root, "good", "pkg", "__init__.py"), []byte(""), 0600))
		testutil.FailErr(t, "write good core", os.WriteFile(filepath.Join(root, "good", "pkg", "b.py"), []byte("def good_f(): return 2\n"), 0600))

		boundary := sandbox.NewBoundary(sandbox.Config{
			ProjectRootRequired: true,
			RejectSymlinkEscape: true,
		}, []sandbox.ToolProfile{{
			ID:        toolprofiles.DefaultToolProfileID,
			Tools:     map[string]bool{"read": true, "survey_repo": true},
			ReadGlobs: []string{"good/**", "bad/pkg/a.py"},
		}})
		tc := testfixture.Context(root)
		tc.Identity.ProjectID = "p"
		_, src := scopedSourceWithOptions(t, root, tc, boundary, defaultLimits)

		snap, err := src.Load(t.Context(), []string{"definitions"})
		testutil.FailErr(t, "wide Load", err)
		if got := qualifiedFunctionNames(snap.Tables["definitions"], "bad/pkg/a.py"); len(got) != 0 {
			t.Fatalf("bad/pkg/a.py emitted definitions %v despite withheld marker", got)
		}
		if got := qualifiedFunctionNames(snap.Tables["definitions"], "good/pkg/b.py"); !slices.Equal(got, []string{"pkg.b.good_f"}) {
			t.Fatalf("good/pkg/b.py definitions = %v, want [pkg.b.good_f]", got)
		}
	})

	t.Run("comparison_base_uses_same_marker_rule_for_oversized_init", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(root, "src", "pkg"), 0700))
		oversized := strings.Repeat("#", int(graph.MaxFileBytes)+64) + "\n"
		testutil.FailErr(t, "write oversized init", os.WriteFile(filepath.Join(root, "src", "pkg", "__init__.py"), []byte(oversized), 0600))
		testutil.FailErr(t, "write core v1", os.WriteFile(filepath.Join(root, "src", "pkg", "core.py"), []byte("def f(): return 1\n"), 0600))
		gittest.InitCommit(t, root, "base")
		testutil.FailErr(t, "write core v2", os.WriteFile(filepath.Join(root, "src", "pkg", "core.py"), []byte("def f(): return 2\n"), 0600))

		tc := testfixture.Context(root)
		tc.Identity.ProjectID = "p"
		_, src := scopedSourceWithOptions(t, root, tc, testfixture.Boundary(t), defaultLimits)

		snap, err := src.Load(t.Context(), []string{"changes"})
		testutil.FailErr(t, "load changes", err)
		var changes []string
		for _, row := range snap.Tables["changes"] {
			changes = append(changes, row[1].(string)+":"+row[2].(string))
		}
		if !slices.Equal(changes, []string{"modified:pkg.core.f"}) {
			t.Fatalf("changes = %v, want [modified:pkg.core.f] (diagnostics=%v)", changes, snap.Tables["diagnostics"])
		}
	})

	t.Run("repaired_unreadable_ref_is_seen_by_same_caller", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "write v1", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 1\n"), 0600))
		gittest.InitCommit(t, root, "base")
		testutil.FailErr(t, "write v2", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 2\n"), 0600))

		branch := strings.TrimSpace(gittest.Run(t, root, "symbolic-ref", "HEAD"))
		refPath := filepath.Join(root, ".git", filepath.FromSlash(branch))
		origRef, err := os.ReadFile(refPath)
		testutil.FailErr(t, "read orig ref", err)
		testutil.FailErr(t, "empty loose ref", os.WriteFile(refPath, nil, 0600))

		tc := testfixture.Context(root)
		tc.Identity.ProjectID = "p"
		_, src := scopedSourceWithOptions(t, root, tc, testfixture.Boundary(t), defaultLimits)

		first, err := src.Load(t.Context(), []string{"changes"})
		testutil.FailErr(t, "first Load(changes)", err)
		if got := comparisonDiagnosticReasons(first.Tables["diagnostics"]); !slices.Equal(got, []string{"history_read_failed"}) {
			t.Fatalf("first diagnostics = %v, want [history_read_failed]", got)
		}

		testutil.FailErr(t, "restore ref", os.WriteFile(refPath, origRef, 0600))

		second, err := src.Load(t.Context(), []string{"changes"})
		testutil.FailErr(t, "second Load(changes)", err)
		if got := comparisonDiagnosticReasons(second.Tables["diagnostics"]); len(got) != 0 {
			t.Fatalf("second diagnostics = %v, want none", got)
		}
		var changes []string
		for _, row := range second.Tables["changes"] {
			changes = append(changes, row[1].(string)+":"+row[2].(string))
		}
		if !slices.Equal(changes, []string{"modified:a.f"}) {
			t.Fatalf("second changes = %v, want [modified:a.f]", changes)
		}
	})
}

func TestExactLookupBeforeAndAfterPartialWideScanOversizedInit(t *testing.T) {
	defaultLimits := toolcontract.ProgramMemoryLimits{Working: 64 << 20, State: 64 << 20}
	root := t.TempDir()
	testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(root, "src", "pkg"), 0700))
	oversized := strings.Repeat("#", int(graph.MaxFileBytes)+64) + "\n"
	testutil.FailErr(t, "write oversized init", os.WriteFile(filepath.Join(root, "src", "pkg", "__init__.py"), []byte(oversized), 0600))
	testutil.FailErr(t, "write core", os.WriteFile(filepath.Join(root, "src", "pkg", "core.py"), []byte("def f(): return 1\n"), 0600))

	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	_, src := scopedSourceWithOptions(t, root, tc, testfixture.Boundary(t), defaultLimits)

	before, err := src.LoadPath(t.Context(), []string{"definitions"}, "src/pkg/core.py")
	testutil.FailErr(t, "exact LoadPath before wide", err)
	wide, err := src.Load(t.Context(), []string{"definitions", "files", "coverage"})
	testutil.FailErr(t, "partial wide Load", err)
	after, err := src.LoadPath(t.Context(), []string{"definitions"}, "src/pkg/core.py")
	testutil.FailErr(t, "exact LoadPath after wide", err)

	filesComplete := false
	oversizedPartial := false
	for _, row := range wide.Tables["coverage"] {
		if row[0] == "" && row[1] == "files" && row[2] == int64(1) {
			filesComplete = true
		}
		if row[0] == "src/pkg/__init__.py" && row[1] == "definitions" && row[2] == int64(0) {
			oversizedPartial = true
		}
	}
	if !filesComplete || !oversizedPartial {
		t.Fatalf("wide scan coverage = %v, want complete files (1) and partial oversized init definitions (0)", wide.Tables["coverage"])
	}
	for label, rows := range map[string][][]any{
		"before": before.Tables["definitions"],
		"wide":   wide.Tables["definitions"],
		"after":  after.Tables["definitions"],
	} {
		if got := qualifiedFunctionNames(rows, "src/pkg/core.py"); !slices.Equal(got, []string{"pkg.core.f"}) {
			t.Fatalf("%s definitions = %v, want [pkg.core.f]", label, got)
		}
	}
}

func TestWithheldMarkerMatchesBetweenLiveAndComparisonBase(t *testing.T) {
	defaultLimits := toolcontract.ProgramMemoryLimits{Working: 64 << 20, State: 64 << 20}
	root := t.TempDir()
	testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(root, "src", "pkg"), 0700))
	testutil.FailErr(t, "write init", os.WriteFile(filepath.Join(root, "src", "pkg", "__init__.py"), []byte("# init\n"), 0600))
	testutil.FailErr(t, "write core v1", os.WriteFile(filepath.Join(root, "src", "pkg", "core.py"), []byte("def f(): return 1\n"), 0600))
	gittest.InitCommit(t, root, "base")
	testutil.FailErr(t, "write core v2", os.WriteFile(filepath.Join(root, "src", "pkg", "core.py"), []byte("def f(): return 2\n"), 0600))

	// Read scope allows directory listing of src/pkg, while Boundary.AssertReadScope
	// withholds reading src/pkg/__init__.py's content on both live and history sides.
	withholdBoundary := sandbox.NewBoundary(sandbox.Config{
		ProjectRootRequired: true,
		RejectSymlinkEscape: true,
	}, []sandbox.ToolProfile{{
		ID:        toolprofiles.DefaultToolProfileID,
		Tools:     map[string]bool{"read": true, "survey_repo": true},
		ReadGlobs: []string{"src/pkg/core.py", ".git"},
	}})
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	v, src := scopedSourceWithOptions(t, root, tc, withholdBoundary, defaultLimits)
	// Keep directory listing broad while Boundary.AssertReadScope withholds
	// reading src/pkg/__init__.py's content on both live and history sides.
	v.Scope.Filter = nil

	liveSnap, err := src.Load(t.Context(), []string{"definitions"})
	testutil.FailErr(t, "live Load(definitions)", err)
	if got := qualifiedFunctionNames(liveSnap.Tables["definitions"], "src/pkg/core.py"); !slices.Equal(got, []string{"pkg.core.f"}) {
		t.Fatalf("live definitions = %v, want [pkg.core.f]", got)
	}

	changesSnap, err := src.Load(t.Context(), []string{"changes"})
	testutil.FailErr(t, "Load(changes)", err)
	var changes []string
	for _, row := range changesSnap.Tables["changes"] {
		changes = append(changes, row[1].(string)+":"+row[2].(string))
	}
	if !slices.Equal(changes, []string{"modified:pkg.core.f"}) {
		t.Fatalf("changes = %v, want [modified:pkg.core.f] (diagnostics=%v)", changes, changesSnap.Tables["diagnostics"])
	}
}

func TestPythonPackageMarkerCaseMismatchConsistentAcrossExactAndWide(t *testing.T) {
	defaultLimits := toolcontract.ProgramMemoryLimits{Working: 64 << 20, State: 64 << 20}
	dir := t.TempDir()
	testutil.FailErr(t, "mkdir src/pkg", os.MkdirAll(filepath.Join(dir, "src", "pkg"), 0o755))
	testutil.FailErr(t, "write uppercase marker", os.WriteFile(filepath.Join(dir, "src", "pkg", "__INIT__.py"), nil, 0o600))
	testutil.FailErr(t, "write core.py", os.WriteFile(filepath.Join(dir, "src", "pkg", "core.py"), []byte("def f(): return 1\n"), 0o600))

	tc1 := testfixture.Context(dir)
	tc1.Identity.ProjectID = "p"
	_, exactSrc := scopedSourceWithOptions(t, dir, tc1, testfixture.Boundary(t), defaultLimits)
	exactSnap, err := exactSrc.LoadPath(t.Context(), []string{"definitions"}, "src/pkg/core.py")
	testutil.FailErr(t, "exact LoadPath", err)

	tc2 := testfixture.Context(dir)
	tc2.Identity.ProjectID = "p"
	_, wideSrc := scopedSourceWithOptions(t, dir, tc2, testfixture.Boundary(t), defaultLimits)
	wideSnap, err := wideSrc.Load(t.Context(), []string{"definitions"})
	testutil.FailErr(t, "wide Load", err)

	want := []string{"src.pkg.core.f"}
	if got := qualifiedFunctionNames(exactSnap.Tables["definitions"], "src/pkg/core.py"); !slices.Equal(got, want) {
		t.Fatalf("exact definitions with __INIT__.py = %v, want %v", got, want)
	}
	if got := qualifiedFunctionNames(wideSnap.Tables["definitions"], "src/pkg/core.py"); !slices.Equal(got, want) {
		t.Fatalf("wide definitions with __INIT__.py = %v, want %v", got, want)
	}
}

func TestPythonPackageMarkerChangeBetweenExactAndWideRevokes(t *testing.T) {
	defaultLimits := toolcontract.ProgramMemoryLimits{Working: 64 << 20, State: 64 << 20}

	t.Run("marker_created_between_exact_and_wide", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir src/pkg", os.MkdirAll(filepath.Join(dir, "src", "pkg"), 0o755))
		testutil.FailErr(t, "write core.py", os.WriteFile(filepath.Join(dir, "src", "pkg", "core.py"), []byte("def f(): return 1\n"), 0o600))

		tc := testfixture.Context(dir)
		tc.Identity.ProjectID = "p"
		_, src := scopedSourceWithOptions(t, dir, tc, testfixture.Boundary(t), defaultLimits)

		exactSnap, err := src.LoadPath(t.Context(), []string{"definitions"}, "src/pkg/core.py")
		testutil.FailErr(t, "exact LoadPath", err)
		if got := qualifiedFunctionNames(exactSnap.Tables["definitions"], "src/pkg/core.py"); !slices.Equal(got, []string{"src.pkg.core.f"}) {
			t.Fatalf("exact definitions before marker create = %v, want [src.pkg.core.f]", got)
		}

		testutil.FailErr(t, "create __init__.py", os.WriteFile(filepath.Join(dir, "src", "pkg", "__init__.py"), nil, 0o600))
		if _, err := src.Load(t.Context(), []string{"definitions"}); !errors.Is(err, graph.ErrRevoked) {
			t.Fatalf("wide Load after marker created: err = %v, want graph.ErrRevoked", err)
		}
	})

	t.Run("marker_removed_between_exact_and_wide", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir src/pkg", os.MkdirAll(filepath.Join(dir, "src", "pkg"), 0o755))
		testutil.FailErr(t, "write __init__.py", os.WriteFile(filepath.Join(dir, "src", "pkg", "__init__.py"), nil, 0o600))
		testutil.FailErr(t, "write core.py", os.WriteFile(filepath.Join(dir, "src", "pkg", "core.py"), []byte("def f(): return 1\n"), 0o600))

		tc := testfixture.Context(dir)
		tc.Identity.ProjectID = "p"
		_, src := scopedSourceWithOptions(t, dir, tc, testfixture.Boundary(t), defaultLimits)

		exactSnap, err := src.LoadPath(t.Context(), []string{"definitions"}, "src/pkg/core.py")
		testutil.FailErr(t, "exact LoadPath", err)
		if got := qualifiedFunctionNames(exactSnap.Tables["definitions"], "src/pkg/core.py"); !slices.Equal(got, []string{"pkg.core.f"}) {
			t.Fatalf("exact definitions before marker remove = %v, want [pkg.core.f]", got)
		}

		testutil.FailErr(t, "remove __init__.py", os.Remove(filepath.Join(dir, "src", "pkg", "__init__.py")))
		if _, err := src.Load(t.Context(), []string{"definitions"}); !errors.Is(err, graph.ErrRevoked) {
			t.Fatalf("wide Load after marker removed: err = %v, want graph.ErrRevoked", err)
		}
	})
}

func TestTopLevelInitMarkerDoesNotRevokeReads(t *testing.T) {
	defaultLimits := toolcontract.ProgramMemoryLimits{Working: 64 << 20, State: 64 << 20}

	for _, asDraft := range []bool{false, true} {
		name := "on_disk"
		if asDraft {
			name = "as_draft"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(dir, "pkg"), 0o755))
			testutil.FailErr(t, "write core.py", os.WriteFile(filepath.Join(dir, "core.py"), []byte("def f(): return 1\n"), 0o600))
			testutil.FailErr(t, "write pkg/__init__.py", os.WriteFile(filepath.Join(dir, "pkg", "__init__.py"), nil, 0o600))
			testutil.FailErr(t, "write pkg/sub.py", os.WriteFile(filepath.Join(dir, "pkg", "sub.py"), []byte("def g(): return 2\n"), 0o600))
			if !asDraft {
				testutil.FailErr(t, "write top-level __init__.py", os.WriteFile(filepath.Join(dir, "__init__.py"), nil, 0o600))
			}

			newSource := func(t *testing.T) *graph.Source {
				t.Helper()
				tc := testfixture.Context(dir)
				tc.Identity.ProjectID = "p"
				if asDraft {
					tc.Source.EditorDocuments = &databaseDrafts{
						drafts: map[string]tools.EditorDocumentText{
							"__init__.py": {
								ID:       "draft-top-init",
								Path:     "__init__.py",
								RootID:   tc.Source.Roots[0].ID,
								Revision: 1,
								Text:     "",
								Dirty:    true,
								Absent:   true,
							},
						},
					}
				}
				_, src := scopedSourceWithOptions(t, dir, tc, testfixture.Boundary(t), defaultLimits)
				return src
			}

			// 1. Exact
			exactSnap, err := newSource(t).LoadPath(t.Context(), []string{"definitions"}, "core.py")
			testutil.FailErr(t, "exact LoadPath", err)
			if got := qualifiedFunctionNames(exactSnap.Tables["definitions"], "core.py"); !slices.Equal(got, []string{"core.f"}) {
				t.Fatalf("exact definitions = %v, want [core.f]", got)
			}

			// 2. Prefix
			prefixSnap, err := newSource(t).LoadPrefix(t.Context(), []string{"definitions"}, "pkg/")
			testutil.FailErr(t, "prefix LoadPrefix", err)
			if got := qualifiedFunctionNames(prefixSnap.Tables["definitions"], "pkg/sub.py"); !slices.Equal(got, []string{"pkg.sub.g"}) {
				t.Fatalf("prefix definitions = %v, want [pkg.sub.g]", got)
			}

			// 3. Wide and wide twice
			wideSrc := newSource(t)
			firstWide, err := wideSrc.Load(t.Context(), []string{"definitions"})
			testutil.FailErr(t, "first wide Load", err)
			if got := qualifiedFunctionNames(firstWide.Tables["definitions"], "core.py"); !slices.Equal(got, []string{"core.f"}) {
				t.Fatalf("first wide definitions = %v, want [core.f]", got)
			}
			secondWide, err := wideSrc.Load(t.Context(), []string{"definitions", "calls"})
			testutil.FailErr(t, "second wide Load", err)
			if got := qualifiedFunctionNames(secondWide.Tables["definitions"], "pkg/sub.py"); !slices.Equal(got, []string{"pkg.sub.g"}) {
				t.Fatalf("second wide definitions = %v, want [pkg.sub.g]", got)
			}
		})
	}
}

func TestUncertainPythonFileDoesNotTaintOtherLanguagesOrUnrelatedPythonCalls(t *testing.T) {
	defaultLimits := toolcontract.ProgramMemoryLimits{Working: 64 << 20, State: 64 << 20}

	callPairs := func(rows [][]any) []string {
		var out []string
		for _, row := range rows {
			out = append(out, fmt.Sprintf("%s->%s", row[0], row[1]))
		}
		slices.Sort(out)
		return out
	}

	var got31, got32 []string
	for _, fillerCount := range []int{28, 29} {
		pyTotal := fillerCount + 3 // src/pkg/core.py + pylib.py + pyuse.py + fillers
		t.Run(fmt.Sprintf("python_files=%d", pyTotal), func(t *testing.T) {
			dir := t.TempDir()
			write := func(rel, body string) {
				p := filepath.Join(dir, filepath.FromSlash(rel))
				testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(p), 0o755))
				testutil.FailErr(t, "write "+rel, os.WriteFile(p, []byte(body), 0o600))
			}
			write("src/pkg/__init__.py", "")
			write("src/pkg/core.py", "def hidden_f(): return 1\n")
			write("pylib.py", "def py_callee(): return 1\n")
			write("pyuse.py", "from pylib import py_callee\ndef py_caller(): return py_callee()\n")
			write("gpkg/a.go", "package gpkg\nfunc GoCallee() {}\n")
			write("gpkg/b.go", "package gpkg\nfunc GoCaller() { GoCallee() }\n")
			write("ts/a.ts", "export function tsCallee() { return 1; }\n")
			write("ts/b.ts", "import { tsCallee } from './a';\nexport function tsCaller() { return tsCallee(); }\n")
			for i := range fillerCount {
				write(fmt.Sprintf("filler/m%02d.py", i), "def noop(): return 0\n")
			}

			tc := testfixture.Context(dir)
			tc.Identity.ProjectID = "p"
			v, src := scopedSourceWithOptions(t, dir, tc, testfixture.Boundary(t), defaultLimits)
			baseFilter := v.Scope.Filter
			v.Scope.Filter = func(rel string, isDir bool) bool {
				if rel == "src/pkg/__init__.py" {
					return false
				}
				return baseFilter == nil || baseFilter(rel, isDir)
			}

			snap, err := src.Load(t.Context(), []string{"definitions", "calls"})
			testutil.FailErr(t, "wide Load(definitions, calls)", err)

			if defs := qualifiedFunctionNames(snap.Tables["definitions"], "src/pkg/core.py"); len(defs) != 0 {
				t.Fatalf("src/pkg/core.py definitions = %v, want 0", defs)
			}
			pairs := callPairs(snap.Tables["calls"])
			for _, want := range []string{
				"gpkg.GoCaller->gpkg.GoCallee",
				"ts.b.tsCaller->ts.a.tsCallee",
				"pyuse.py_caller->pylib.py_callee",
			} {
				if !slices.Contains(pairs, want) {
					t.Fatalf("calls = %v, missing %q", pairs, want)
				}
			}
			if pyTotal == 31 {
				got31 = pairs
			} else {
				got32 = pairs
			}
		})
	}
	if !slices.Equal(got31, got32) {
		t.Fatalf("calls differ across 32-file threshold:\n 31: %v\n 32: %v", got31, got32)
	}
}

func TestPackageMarkerVerificationCostOnLargeProject(t *testing.T) {
	const packageCount = 2000
	defaultLimits := toolcontract.ProgramMemoryLimits{Working: 128 << 20, State: 128 << 20}

	dir := t.TempDir()
	pkgsDir := filepath.Join(dir, "pkgs")
	testutil.FailErr(t, "mkdir pkgs", os.MkdirAll(pkgsDir, 0o755))
	for i := range packageCount {
		pkgDir := filepath.Join(pkgsDir, fmt.Sprintf("p%04d", i))
		testutil.FailErr(t, "mkdir pkg", os.Mkdir(pkgDir, 0o755))
		testutil.FailErr(t, "write init", os.WriteFile(filepath.Join(pkgDir, "__init__.py"), nil, 0o600))
		if i < 2 {
			testutil.FailErr(t, "write mod", os.WriteFile(filepath.Join(pkgDir, "a.py"), []byte("def f(): return 1\n"), 0o600))
		}
	}

	t.Run("wide_complete_listing_reuses_single_verify_walk", func(t *testing.T) {
		tc := testfixture.Context(dir)
		tc.Identity.ProjectID = "p"
		v, src := scopedSourceWithOptions(t, dir, tc, testfixture.Boundary(t), defaultLimits)
		baseFilter := v.Scope.Filter
		markerChecks := 0
		dirVisits := 0
		v.Scope.Filter = func(rel string, isDir bool) bool {
			if isDir {
				dirVisits++
			} else if filepath.Base(rel) == "__init__.py" {
				markerChecks++
			}
			return baseFilter == nil || baseFilter(rel, isDir)
		}

		snap, err := src.Load(t.Context(), []string{"definitions"})
		testutil.FailErr(t, "wide Load on 2000 packages", err)
		if got := qualifiedFunctionNames(snap.Tables["definitions"], "pkgs/p0000/a.py"); !slices.Equal(got, []string{"p0000.a.f"}) {
			t.Fatalf("p0000 definitions = %v, want [p0000.a.f]", got)
		}
		// One walk for collectScan (2000), one walk for verifyListings (2000),
		// plus in-memory scope checks in resolvePythonPackages (2001); zero
		// verifyMarkers checks across the 2,000 packages.
		if want := 3*packageCount + 1; markerChecks != want {
			t.Fatalf("markerChecks = %d, want %d (collectScan + verifyListings + resolvePythonPackages)", markerChecks, want)
		}
		if want := 2 * (packageCount + 1); dirVisits != want {
			t.Fatalf("dirVisits = %d, want %d (collectScan + verifyListings only)", dirVisits, want)
		}
	})

	t.Run("narrow_read_deduplicates_folder_listings", func(t *testing.T) {
		tc := testfixture.Context(dir)
		tc.Identity.ProjectID = "p"
		v, src := scopedSourceWithOptions(t, dir, tc, testfixture.Boundary(t), defaultLimits)
		baseFilter := v.Scope.Filter
		markerChecks := 0
		v.Scope.Filter = func(rel string, isDir bool) bool {
			if !isDir && filepath.Base(rel) == "__init__.py" {
				markerChecks++
			}
			return baseFilter == nil || baseFilter(rel, isDir)
		}

		snap0, err := src.LoadPath(t.Context(), []string{"definitions"}, "pkgs/p0000/a.py")
		testutil.FailErr(t, "first narrow LoadPath", err)
		if got := qualifiedFunctionNames(snap0.Tables["definitions"], "pkgs/p0000/a.py"); !slices.Equal(got, []string{"p0000.a.f"}) {
			t.Fatalf("narrow p0000 definitions = %v, want [p0000.a.f]", got)
		}
		snap1, err := src.LoadPath(t.Context(), []string{"definitions"}, "pkgs/p0001/a.py")
		testutil.FailErr(t, "second narrow LoadPath", err)
		if got := qualifiedFunctionNames(snap1.Tables["definitions"], "pkgs/p0001/a.py"); !slices.Equal(got, []string{"p0001.a.f"}) {
			t.Fatalf("narrow p0001 definitions = %v, want [p0001.a.f]", got)
		}
		// Narrow reads probe only the ancestor dirs of the two files, never the 2,000 packages.
		if markerChecks > 16 {
			t.Fatalf("narrow markerChecks = %d, want <= 16 (bounded by path depth)", markerChecks)
		}

		// Verify dirListingCache lists each ancestor folder at most once across pinned markers.
		root, err := os.OpenRoot(dir)
		testutil.FailErr(t, "open root", err)
		defer func() { _ = root.Close() }()
		cache := &dirListingCache{}
		for _, target := range []string{"pkgs/__init__.py", "pkgs/p0000/__init__.py", "pkgs/p0001/__init__.py"} {
			_, err := lookupRegularFileCached(t.Context(), root, target, cache)
			testutil.FailErr(t, "lookup "+target, err)
		}
		// Only ".", "pkgs", "pkgs/p0000", "pkgs/p0001" — 4 unique folders total.
		if got := len(cache.entries); got != 4 {
			t.Fatalf("dirListingCache listed %d folders (%v), want 4", got, cache.entries)
		}
	})
}

func TestSingleFileScanConfirmsAncestorMarkersWithBytes(t *testing.T) {
	defaultLimits := toolcontract.ProgramMemoryLimits{Working: 64 << 20, State: 64 << 20}
	root := t.TempDir()
	testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(root, "src", "pkg"), 0700))
	initPath := filepath.Join(root, "src", "pkg", "__init__.py")
	testutil.FailErr(t, "write init", os.WriteFile(initPath, []byte(""), 0600))
	testutil.FailErr(t, "write core", os.WriteFile(filepath.Join(root, "src", "pkg", "core.py"), []byte("def f(): return 1\n"), 0600))

	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	v, _ := scopedSourceWithOptions(t, root, tc, testfixture.Boundary(t), defaultLimits)

	files, err := v.FilesAt(t.Context(), "src/pkg/core.py")
	testutil.FailErr(t, "FilesAt", err)
	if len(files) != 1 || files[0].Path != "src/pkg/core.py" {
		t.Fatalf("FilesAt = %+v, want [src/pkg/core.py]", files)
	}
	// Remove the marker after FilesAt confirmed the file and its ancestor markers.
	testutil.FailErr(t, "remove init after FilesAt", os.Remove(initPath))

	gotPkg, err := v.PythonPackageMarker(t.Context(), "src/pkg")
	testutil.FailErr(t, "PythonPackageMarker src/pkg", err)
	if gotPkg != graph.PackageMarkerPresent {
		t.Fatalf("src/pkg marker = %v, want PackageMarkerPresent from confirmed scan", gotPkg)
	}
	gotSrc, err := v.PythonPackageMarker(t.Context(), "src")
	testutil.FailErr(t, "PythonPackageMarker src", err)
	if gotSrc != graph.PackageMarkerAbsent {
		t.Fatalf("src marker = %v, want PackageMarkerAbsent from confirmed scan", gotSrc)
	}
}
