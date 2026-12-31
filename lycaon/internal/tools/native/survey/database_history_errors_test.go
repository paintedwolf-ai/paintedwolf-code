package survey

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func comparisonDiagnosticReasons(rows [][]any) []string {
	seen := map[string]bool{}
	var out []string
	for _, row := range rows {
		if row[1] == "comparison" {
			reason, _ := row[0].(string)
			if !seen[reason] {
				seen[reason] = true
				out = append(out, reason)
			}
		}
	}
	slices.Sort(out)
	return out
}

func scopedSourceWithOptions(
	t *testing.T,
	root string,
	tc tools.ToolContext,
	boundary *sandbox.Boundary,
	limits toolcontract.ProgramMemoryLimits,
) (*DatabaseView, *graph.Source) {
	t.Helper()
	inventory := databaseRoots{workspace.Inventory{
		Scope: workspace.Scope{Project: "p", Session: tc.Identity.SessionID, Actor: "reader"},
		Roots: []workspace.Root{{ID: "r1", Label: "root", Visible: true, ReadOnly: true, Authority: "visible"}},
	}}
	dir := workspace.NewDirectory(filepath.Join(t.TempDir(), "session"), func() error {
		t.Error("read-only comparison created state")
		return graph.ErrRevoked
	})
	t.Cleanup(func() { testutil.FailErr(t, "close directory", dir.Close()) })
	frame, err := dir.Capture(t.Context(), inventory, inventory.Scope)
	testutil.FailErr(t, "frame", err)
	tc.Host.Databases = frame
	scope, err := boundary.CompileReadScope(t.Context(), root, tc.ProfileID())
	testutil.FailErr(t, "scope", err)
	m, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "budget", err)
	revisions := native.ExecutionRevisions{Boundary: boundary, Memory: m}
	reads := revisions.InventorySources(tc, tc.Source.Roots[0].ID, graph.MaxFileBytes, graph.MaxHeaderBytes)
	t.Cleanup(reads.Close)
	v := &DatabaseView{
		Root:          tc.Source.Roots[0],
		Tools:         tc,
		Scope:         scope,
		IdentityValue: graph.Identity{RootID: frame.Entries()[0].Key, SnapshotID: "head", Label: "root", Visibility: scope.Key},
		Boundary:      boundary,
		Memory:        m,
		Capture:       reads.Capture,
	}
	cache := graph.NewCacheWithBudget(projectpaths.DatabaseBudget{Memory: m})
	src := graph.NewSourceWithBudget(cache, v, sourceparse.New(), projectpaths.DatabaseBudget{Memory: m})
	t.Cleanup(func() {
		src.Close()
		v.Close()
		cache.Close()
		if usage := m.InUse(); usage != (toolcontract.ProgramMemoryUsage{}) {
			t.Errorf("retained after close: %+v", usage)
		}
	})
	return v, src
}

func TestDatabaseHistoryClassifiesNoHistoryWithheldLimitReadFailureAndCancel(t *testing.T) {
	defaultLimits := toolcontract.ProgramMemoryLimits{Working: 64 << 20, State: 64 << 20}

	t.Run("no_git_repository", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 1\n"), 0600))
		tc := testfixture.Context(root)
		tc.Identity.ProjectID = "p"
		_, src := scopedSourceWithOptions(t, root, tc, testfixture.Boundary(t), defaultLimits)

		snap, err := src.Load(t.Context(), []string{"changes"})
		testutil.FailErr(t, "load changes without git", err)
		got := comparisonDiagnosticReasons(snap.Tables["diagnostics"])
		if !slices.Equal(got, []string{"history_unavailable"}) {
			t.Fatalf("diagnostics reasons = %v, want [history_unavailable]", got)
		}
	})

	t.Run("unborn_head", func(t *testing.T) {
		root := t.TempDir()
		gittest.Init(t, root)
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 1\n"), 0600))
		tc := testfixture.Context(root)
		tc.Identity.ProjectID = "p"
		_, src := scopedSourceWithOptions(t, root, tc, testfixture.Boundary(t), defaultLimits)

		snap, err := src.Load(t.Context(), []string{"changes"})
		testutil.FailErr(t, "load changes on unborn head", err)
		got := comparisonDiagnosticReasons(snap.Tables["diagnostics"])
		if !slices.Equal(got, []string{"history_unavailable"}) {
			t.Fatalf("diagnostics reasons = %v, want [history_unavailable]", got)
		}
	})

	t.Run("linked_worktree_history_outside_folder", func(t *testing.T) {
		mainRoot := t.TempDir()
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(mainRoot, "a.py"), []byte("def f(): return 1\n"), 0600))
		gittest.InitCommit(t, mainRoot, "base")
		wtRoot := filepath.Join(t.TempDir(), "linked-wt")
		gittest.Run(t, mainRoot, "worktree", "add", "-b", "wt-branch", wtRoot)
		testutil.FailErr(t, "edit worktree file", os.WriteFile(filepath.Join(wtRoot, "a.py"), []byte("def f(): return 2\n"), 0600))
		tc := testfixture.Context(wtRoot)
		tc.Identity.ProjectID = "p"
		_, src := scopedSourceWithOptions(t, wtRoot, tc, testfixture.Boundary(t), defaultLimits)

		snap, err := src.Load(t.Context(), []string{"changes"})
		testutil.FailErr(t, "load changes in linked worktree", err)
		got := comparisonDiagnosticReasons(snap.Tables["diagnostics"])
		if !slices.Equal(got, []string{"history_outside_folder"}) {
			t.Fatalf("diagnostics reasons = %v, want [history_outside_folder]", got)
		}
	})

	t.Run("dot_git_withheld_by_boundary", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 1\n"), 0600))
		gittest.InitCommit(t, root, "base")
		testutil.FailErr(t, "edit file", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 2\n"), 0600))
		tc := testfixture.Context(root)
		tc.Identity.ProjectID = "p"
		boundary := sandbox.NewBoundary(sandbox.Config{
			ProjectRootRequired: true,
			RejectSymlinkEscape: true,
		}, []sandbox.ToolProfile{{
			ID:        toolprofiles.DefaultToolProfileID,
			Tools:     map[string]bool{"read": true, "survey_repo": true},
			ReadGlobs: []string{"*.py"},
		}})
		_, src := scopedSourceWithOptions(t, root, tc, boundary, defaultLimits)

		snap, err := src.Load(t.Context(), []string{"changes"})
		testutil.FailErr(t, "load changes with .git withheld", err)
		got := comparisonDiagnosticReasons(snap.Tables["diagnostics"])
		if !slices.Equal(got, []string{"history_withheld"}) {
			t.Fatalf("diagnostics reasons = %v, want [history_withheld]", got)
		}
	})

	t.Run("memory_limit_reached", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 1\n"), 0600))
		gittest.InitCommit(t, root, "base")
		testutil.FailErr(t, "edit file", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 2\n"), 0600))
		tc := testfixture.Context(root)
		tc.Identity.ProjectID = "p"
		// Large enough to parse a.py, smaller than 5*graph.MaxFileBytes reserved by Base.
		tightLimits := toolcontract.ProgramMemoryLimits{Working: 2 * graph.MaxFileBytes, State: 64 << 20}
		_, src := scopedSourceWithOptions(t, root, tc, testfixture.Boundary(t), tightLimits)

		snap, err := src.Load(t.Context(), []string{"changes"})
		testutil.FailErr(t, "load changes at memory limit", err)
		got := comparisonDiagnosticReasons(snap.Tables["diagnostics"])
		if !slices.Equal(got, []string{"resource_limit"}) {
			t.Fatalf("diagnostics reasons = %v, want [resource_limit]", got)
		}
	})

	t.Run("open_local_tree_read_failure", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 1\n"), 0600))
		gittest.InitCommit(t, root, "base")
		testutil.FailErr(t, "edit file", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 2\n"), 0600))
		// Corrupt HEAD to a non-branch ref so OpenLocalTree fails to read the repository state.
		testutil.FailErr(t, "corrupt head", os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/tags/not-a-branch\n"), 0600))
		tc := testfixture.Context(root)
		tc.Identity.ProjectID = "p"
		_, src := scopedSourceWithOptions(t, root, tc, testfixture.Boundary(t), defaultLimits)

		snap, err := src.Load(t.Context(), []string{"changes"})
		testutil.FailErr(t, "load changes with unreadable git state", err)
		got := comparisonDiagnosticReasons(snap.Tables["diagnostics"])
		if !slices.Equal(got, []string{"history_read_failed"}) {
			t.Fatalf("diagnostics reasons = %v, want [history_read_failed]", got)
		}
	})

	t.Run("canceled_base_is_returned_not_cached_and_retry_succeeds", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 1\n"), 0600))
		gittest.InitCommit(t, root, "base")
		testutil.FailErr(t, "edit file", os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): return 2\n"), 0600))
		tc := testfixture.Context(root)
		tc.Identity.ProjectID = "p"
		v, src := scopedSourceWithOptions(t, root, tc, testfixture.Boundary(t), defaultLimits)

		// Warm live definitions first so Load(["changes"]) reaches Base directly.
		_, err := src.Load(t.Context(), []string{"definitions"})
		testutil.FailErr(t, "warm definitions", err)

		// Cancel context when Base is invoked.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := v.Base(ctx, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Base error = %v, want context.Canceled", err)
		}
		if _, err := src.Load(ctx, []string{"changes"}); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Load(changes) error = %v, want context.Canceled", err)
		}

		// Asking again with a live context must get the full comparison answer.
		snap, err := src.Load(t.Context(), []string{"changes"})
		testutil.FailErr(t, "retry Load(changes)", err)
		if got := comparisonDiagnosticReasons(snap.Tables["diagnostics"]); len(got) != 0 {
			t.Fatalf("retry diagnostics = %v, want none", got)
		}
		var changes []string
		for _, row := range snap.Tables["changes"] {
			changes = append(changes, row[1].(string)+":"+row[2].(string))
		}
		if !slices.Equal(changes, []string{"modified:a.f"}) {
			t.Fatalf("retry changes = %v, want [modified:a.f]", changes)
		}
	})
}
