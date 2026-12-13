package projectpaths_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestResolveWriteUnderMultiRootWorkerBranch(t *testing.T) {
	base := t.TempDir()
	primary := filepath.Join(base, "a")
	secondary := filepath.Join(base, "b")
	testutil.FailErr(t, "mkdir a", os.MkdirAll(filepath.Join(primary, "pkg"), 0o755))
	testutil.FailErr(t, "mkdir b", os.MkdirAll(filepath.Join(secondary, "pkg"), 0o755))
	branch := filepath.Join(base, "branch")
	primaryDir, err := projectroot.BranchDirForID("p")
	testutil.FailErr(t, "primary branch dir", err)
	secondaryDir, err := projectroot.BranchDirForID("s")
	testutil.FailErr(t, "secondary branch dir", err)
	testutil.FailErr(t, "mkdir branch", os.MkdirAll(filepath.Join(branch, primaryDir, "pkg"), 0o755))
	testutil.FailErr(t, "mkdir branch b", os.MkdirAll(filepath.Join(branch, secondaryDir, "pkg"), 0o755))
	rel := "pkg/x.go"
	testutil.FailErr(t, "write branch", os.WriteFile(filepath.Join(branch, secondaryDir, rel), []byte("v"), 0o644))

	roots := []projectroot.RootRef{
		{ID: "p", Label: "a", Path: primary, IsPrimary: true},
		{ID: "s", Label: "b", Path: secondary, IsPrimary: false},
	}
	tctx := tools.ToolContext{
		Source: tools.InvocationSource{Roots: roots,
			ActiveRootID:     "p",
			WorkerBranchRoot: branch,
			BranchWorkspace:  testutil.CompleteBranchWorkspace{}},
		Identity: tools.InvocationIdentity{Agent: "implementer"},
	}
	res, err := projectpaths.ResolveWrite(context.Background(), nil, tctx, "@b/"+rel)
	testutil.FailErr(t, "ResolveWrite", err)
	want := filepath.Join(branch, secondaryDir, rel)
	if res.Abs != want {
		t.Fatalf("abs = %q want %q display=%q", res.Abs, want, res.DisplayPath)
	}
	if res.DisplayPath != "@b/"+rel {
		t.Fatalf("display = %q", res.DisplayPath)
	}
	if res.Root.Path != branch {
		t.Fatalf("root path = %q want branch %q", res.Root.Path, branch)
	}
}

func TestUnionDiscoveryRootsPrefersWorkerBranch(t *testing.T) {
	base := t.TempDir()
	primary := filepath.Join(base, "proj")
	branch := filepath.Join(base, "branch")
	testutil.FailErr(t, "mkdir primary", os.MkdirAll(primary, 0o755))
	testutil.FailErr(t, "mkdir branch", os.MkdirAll(branch, 0o755))
	tctx := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "p", Path: primary, IsPrimary: true}},
			ActiveRootID:     "p",
			WorkerBranchRoot: branch,
			BranchWorkspace:  testutil.CompleteBranchWorkspace{}},
	}
	roots, err := projectpaths.UnionDiscoveryRoots(context.Background(), tctx, ".")
	testutil.FailErr(t, "UnionDiscoveryRoots", err)
	if len(roots) != 1 || roots[0].Path != branch {
		t.Fatalf("roots=%v want branch %q", roots, branch)
	}
}

func TestResolveReadAcceptsWorkerBranchAbsolutePath(t *testing.T) {
	base := t.TempDir()
	primary := filepath.Join(base, "primary")
	branch := filepath.Join(base, "branch")
	testutil.FailErr(t, "mkdir primary", os.MkdirAll(primary, 0o755))
	testutil.FailErr(t, "mkdir branch", os.MkdirAll(branch, 0o755))
	target := filepath.Join(branch, "pkg", "x.go")
	testutil.FailErr(t, "mkdir target", os.MkdirAll(filepath.Dir(target), 0o755))
	testutil.FailErr(t, "write target", os.WriteFile(target, []byte("package pkg\n"), 0o644))
	tctx := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "p", Path: primary, IsPrimary: true}},
			ActiveRootID:     "p",
			WorkerBranchRoot: branch,
			BranchWorkspace:  testutil.CompleteBranchWorkspace{}},
	}
	resolved, err := projectpaths.ResolveRead(context.Background(), nil, tctx, target)
	testutil.FailErr(t, "ResolveRead", err)
	if resolved.Abs != target || resolved.ScopeRel != "pkg/x.go" {
		t.Fatalf("resolved = %+v", resolved)
	}
}

func TestResolveReadRejectsRelativeWorkerBranchEscapeWithoutBoundary(t *testing.T) {
	primary := t.TempDir()
	branch := t.TempDir()
	tctx := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "p", Path: primary, IsPrimary: true}},
			ActiveRootID:     "p",
			WorkerBranchRoot: branch,
			BranchWorkspace:  testutil.CompleteBranchWorkspace{}},
	}
	_, err := projectpaths.ResolveRead(t.Context(), nil, tctx, "../outside")
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.SurveyPathEscape {
		t.Fatalf("relative worker escape = %v, want SURVEY_PATH_ESCAPE", err)
	}
}

func TestResolveReadDisplaysStableMultiRootBranchPathByLabel(t *testing.T) {
	base := t.TempDir()
	primary := filepath.Join(base, "primary")
	secondary := filepath.Join(base, "secondary")
	branch := filepath.Join(base, "branch")
	testutil.FailErr(t, "mkdir primary", os.MkdirAll(primary, 0o755))
	testutil.FailErr(t, "mkdir secondary", os.MkdirAll(secondary, 0o755))
	secondaryDir, err := projectroot.BranchDirForID("secondary-id")
	testutil.FailErr(t, "secondary branch directory", err)
	target := filepath.Join(branch, secondaryDir, "notes..draft.md")
	testutil.FailErr(t, "mkdir target", os.MkdirAll(filepath.Dir(target), 0o755))
	testutil.FailErr(t, "write target", os.WriteFile(target, []byte("draft\n"), 0o644))
	tctx := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{
			{ID: "primary-id", Label: "app", Path: primary, IsPrimary: true},
			{ID: "secondary-id", Label: "docs", Path: secondary},
		},
			ActiveRootID:     "primary-id",
			WorkerBranchRoot: branch,
			BranchWorkspace:  testutil.CompleteBranchWorkspace{}},
	}
	resolved, err := projectpaths.ResolveRead(context.Background(), nil, tctx, target)
	testutil.FailErr(t, "resolve multi-root absolute path", err)
	if resolved.DisplayPath != "@docs/notes..draft.md" {
		t.Fatalf("display path = %q", resolved.DisplayPath)
	}
}

func TestResolveReadWorkerBranchDisplaysActiveFolderBare(t *testing.T) {
	base := t.TempDir()
	primary := filepath.Join(base, "primary")
	secondary := filepath.Join(base, "secondary")
	branch := filepath.Join(base, "branch")
	testutil.FailErr(t, "mkdir primary", os.MkdirAll(primary, 0o755))
	testutil.FailErr(t, "mkdir secondary", os.MkdirAll(secondary, 0o755))
	primaryDir, err := projectroot.BranchDirForID("primary-id")
	testutil.FailErr(t, "primary branch directory", err)
	secondaryDir, err := projectroot.BranchDirForID("secondary-id")
	testutil.FailErr(t, "secondary branch directory", err)
	for _, dir := range []string{primaryDir, secondaryDir} {
		target := filepath.Join(branch, dir, "notes..draft.md")
		testutil.FailErr(t, "mkdir target", os.MkdirAll(filepath.Dir(target), 0o755))
		testutil.FailErr(t, "write target", os.WriteFile(target, []byte("draft\n"), 0o644))
	}
	tctx := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{
			{ID: "primary-id", Label: "app", Path: primary, IsPrimary: true},
			{ID: "secondary-id", Label: "docs", Path: secondary},
		},
			ActiveRootID:     "secondary-id",
			WorkerBranchRoot: branch,
			BranchWorkspace:  testutil.CompleteBranchWorkspace{}},
	}
	resolved, err := projectpaths.ResolveRead(context.Background(), nil, tctx, filepath.Join(branch, secondaryDir, "notes..draft.md"))
	testutil.FailErr(t, "resolve active branch path", err)
	if resolved.DisplayPath != "notes..draft.md" {
		t.Fatalf("active folder branch display = %q", resolved.DisplayPath)
	}
	resolved, err = projectpaths.ResolveRead(context.Background(), nil, tctx, filepath.Join(branch, primaryDir, "notes..draft.md"))
	testutil.FailErr(t, "resolve primary branch path", err)
	if resolved.DisplayPath != "@app/notes..draft.md" {
		t.Fatalf("primary branch display = %q", resolved.DisplayPath)
	}
}

func TestResolveWriteWorkerWithoutBranchRejected(t *testing.T) {
	base := t.TempDir()
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(base, "pkg"), 0o755))
	roots := []projectroot.RootRef{{ID: "p", Label: "a", Path: base, IsPrimary: true}}
	tctx := tools.ToolContext{
		Source: tools.InvocationSource{Roots: roots,
			ActiveRootID: "p"},
		Identity: tools.InvocationIdentity{Agent: "implementer",
			WorkerJobID: "job-1"},
	}

	_, err := projectpaths.ResolveWrite(context.Background(), nil, tctx, "pkg/x.go")
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.WorkerWriteWithoutBranch {
		t.Fatalf("write without branch: got err %v, want WORKER_WRITE_WITHOUT_BRANCH reject", err)
	}

	if _, err := projectpaths.ResolveRead(context.Background(), nil, tctx, "pkg/x.go"); err != nil {
		t.Fatalf("ResolveRead without branch: %v", err)
	}
}

func TestResolveWorkerBranchGrantedExternalAccess(t *testing.T) {
	base := t.TempDir()
	primary := filepath.Join(base, "primary")
	branch := filepath.Join(base, "branch")
	external := t.TempDir()
	extFile := filepath.Join(external, "shared.txt")
	testutil.FailErr(t, "mkdir primary", os.MkdirAll(primary, 0o755))
	testutil.FailErr(t, "mkdir branch", os.MkdirAll(branch, 0o755))
	testutil.FailErr(t, "write extFile", os.WriteFile(extFile, []byte("external content"), 0o644))

	tctx := tools.ToolContext{
		Source: tools.InvocationSource{
			Roots:            []projectroot.RootRef{{ID: "p", Path: primary, IsPrimary: true}},
			ActiveRootID:     "p",
			WorkerBranchRoot: branch,
			BranchWorkspace:  testutil.CompleteBranchWorkspace{},
		},
		Identity: tools.InvocationIdentity{
			Agent:       "implementer",
			WorkerJobID: "job-1",
			SessionID:   "worker-session",
		},
		Files: tools.InvocationFiles{
			PathGrants: treeWriteGrants(t, external),
		},
	}

	readRes, err := projectpaths.ResolveRead(context.Background(), nil, tctx, extFile)
	testutil.FailErr(t, "ResolveRead granted external file on worker branch", err)
	if readRes.Abs != canon(t, extFile) {
		t.Fatalf("readRes.Abs = %q want %q", readRes.Abs, canon(t, extFile))
	}

	if _, err := projectpaths.ResolveWrite(context.Background(), nil, tctx, extFile); err == nil {
		t.Fatal("worker write escaped its branch through an external grant")
	}
}

// A reviewer reads, lists and runs in its view of the subject, which lives
// among the engine's worker views, and every write is refused.
func TestReviewerReadsItsViewAndWritesNothing(t *testing.T) {
	base := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", base)
	primary := filepath.Join(base, "proj")
	view := filepath.Join(enginepaths.WorkerBranchesRootUnder(base), "reviewer.1")
	testutil.FailErr(t, "mkdir primary", os.MkdirAll(filepath.Join(primary, "pkg"), 0o755))
	testutil.FailErr(t, "mkdir view", os.MkdirAll(filepath.Join(view, "pkg"), 0o755))
	testutil.FailErr(t, "write view", os.WriteFile(filepath.Join(view, "pkg", "x.go"), []byte("reviewed"), 0o644))
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: "code-reviewer", WorkerJobID: "review-job"},
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "p", Path: primary, IsPrimary: true}},
			ActiveRootID: "p", WorkerBranchRoot: view, ReadOnly: true, BranchWorkspace: testutil.CompleteBranchWorkspace{}},
	}
	res, err := projectpaths.ResolveRead(context.Background(), nil, tctx, "pkg/x.go")
	testutil.FailErr(t, "ResolveRead", err)
	if res.Abs != filepath.Join(view, "pkg", "x.go") {
		t.Fatalf("read resolved to %q", res.Abs)
	}
	cwd, _, err := projectpaths.CommandCwd(context.Background(), tctx, "")
	testutil.FailErr(t, "CommandCwd", err)
	if cwd != view {
		t.Fatalf("command cwd = %q", cwd)
	}
	roots, err := projectpaths.UnionDiscoveryRoots(context.Background(), tctx, ".")
	testutil.FailErr(t, "UnionDiscoveryRoots", err)
	if len(roots) != 1 || roots[0].Path != view {
		t.Fatalf("discovery roots = %+v", roots)
	}
	var reject *toolrejection.ToolReject
	if _, err := projectpaths.ResolveWrite(context.Background(), nil, tctx, "pkg/x.go"); !errors.As(err, &reject) || reject.Code != policycode.ReadOnlyWriteDenied {
		t.Fatalf("reviewer write = %v", err)
	}
	// The fact is the invocation's, not the worker's: any read-only
	// invocation is refused the same way.
	project := t.TempDir()
	coordinator := tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "p", Path: project, IsPrimary: true}}, ActiveRootID: "p", ReadOnly: true}}
	if _, err := projectpaths.ResolveWrite(context.Background(), nil, coordinator, "pkg/x.go"); !errors.As(err, &reject) || reject.Code != policycode.ReadOnlyWriteDenied {
		t.Fatalf("read-only invocation write = %v", err)
	}
}
