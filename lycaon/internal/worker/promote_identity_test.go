package worker

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSiblingInspectionAcrossQualifiedRoots(t *testing.T) {
	base := t.TempDir()
	primary := filepath.Join(base, "a")
	secondary := filepath.Join(base, "b")
	branchRoot := filepath.Join(base, "branch")
	primaryDir, err := projectroot.BranchDirForID("primary-id")
	testutil.FailErr(t, "primary branch dir", err)
	secondaryDir, err := projectroot.BranchDirForID("secondary-id")
	testutil.FailErr(t, "secondary branch dir", err)
	for _, dir := range []string{
		primary, secondary,
		filepath.Join(branchRoot, primaryDir),
		filepath.Join(branchRoot, secondaryDir, "guides"),
	} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(dir, 0o755))
	}
	roots := []projectroot.RootRef{
		{ID: "primary-id", Label: "app", Path: primary, IsPrimary: true},
		{ID: "secondary-id", Label: "docs", Path: secondary},
	}
	write := func(file string) { testutil.FailErr(t, "write file", os.WriteFile(file, []byte("x"), 0o644)) }
	deleted := filepath.Join(branchRoot, secondaryDir, "removed.md")
	write(deleted)
	inspect := pendingInspector(t, roots, branchRoot)
	write(filepath.Join(branchRoot, primaryDir, "notes.md"))
	write(filepath.Join(branchRoot, secondaryDir, "readme.md"))
	write(filepath.Join(branchRoot, secondaryDir, "guides", "plan.md"))
	testutil.FailErr(t, "remove sibling file", os.Remove(deleted))
	got := inspect()
	for _, tc := range []struct {
		id, rel       string
		exact, nested bool
	}{
		{"primary-id", "notes.md", true, false}, {"secondary-id", "notes.md", false, false},
		{"secondary-id", "readme.md", true, false}, {"secondary-id", "removed.md", true, false},
		{"secondary-id", "guides/plan.md", true, false}, {"secondary-id", "guides", false, true},
		{"secondary-id", "readme.md/child", false, true}, {"primary-id", "guides", false, false},
		{"secondary-id", "guides-two", false, false},
	} {
		ids := got.overlap(promoteIdentity{RootID: tc.id, ScopeRel: tc.rel})
		if (tc.exact || tc.nested) != slices.Equal(ids, []string{"pending"}) || (!tc.exact && !tc.nested && len(ids) != 0) {
			t.Fatalf("overlap %+v: ids %v", tc, ids)
		}
	}
}

type pendingInspection struct {
	MergeSessionLister
	sibling api.WorkerTask
}

func (p pendingInspection) OpenResults(_ context.Context, _, _, skip string) ([]overlayplan.LatestResult, error) {
	return []overlayplan.LatestResult{{Handle: p.sibling.ID, Jobs: []api.WorkerTask{p.sibling}}}, nil
}

func pendingInspector(t *testing.T, roots []projectroot.RootRef, branch string) func() promotionSiblings {
	t.Helper()
	data := t.TempDir()
	testbaseline.RecordRoots(t, branch, roots)
	store := workspacebaseline.New(nil, sourceblob.New(filepath.Join(data, "source-content")), filepath.Join(data, "manifests"))
	manifest, err := store.Capture(t.Context(), "pending", workspacebaseline.Branch(roots, branch))
	testutil.FailErr(t, "capture sibling", err)
	svc := &MergeService{Sessions: pendingInspection{sibling: api.WorkerTask{ID: "pending", WorkerFolders: testbaseline.Folders(t, branch), WorkspaceRootID: roots[1].ID, WorkspaceBaselinePath: manifest}}}
	return func() promotionSiblings {
		got, err := svc.promotionSiblings(t.Context(), "project", "parent", "selected", nil)
		testutil.FailErr(t, "inspect pending sibling", err)
		return got
	}
}

func TestReadPairBytesAtResolvesStructuredIdentity(t *testing.T) {
	base := t.TempDir()
	primary := filepath.Join(base, "a")
	secondary := filepath.Join(base, "b")
	branchRoot := filepath.Join(base, "branch")
	secondaryDir, err := projectroot.BranchDirForID("secondary-id")
	testutil.FailErr(t, "secondary branch dir", err)
	for _, dir := range []string{primary, secondary, filepath.Join(branchRoot, secondaryDir)} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(dir, 0o755))
	}
	testutil.FailErr(t, "write primary", os.WriteFile(filepath.Join(primary, "notes.md"), []byte("primary\n"), 0o644))
	testutil.FailErr(t, "write docs", os.WriteFile(filepath.Join(secondary, "notes.md"), []byte("docs primary\n"), 0o644))
	testutil.FailErr(t, "write overlay", os.WriteFile(filepath.Join(branchRoot, secondaryDir, "notes.md"), []byte("docs branch\n"), 0o644))

	roots := []projectroot.RootRef{
		{ID: "primary-id", Label: "app", Path: primary, IsPrimary: true},
		{ID: "secondary-id", Label: "docs", Path: secondary},
	}
	task := &api.WorkerTask{WorkspacePath: primary, WorkerFolders: testbaseline.Folders(t, branchRoot), WorkspaceRootID: "secondary-id"}
	testbaseline.RecordRoots(t, task.WorkspaceRoot, roots)
	promote, err := OpenPromoteResult(t.Context(), task, roots)
	testutil.FailErr(t, "open worker result", err)

	primaryBytes, branchBytes, present, err := promote.ReadPairBytesAt(t.Context(), "secondary-id", "notes.md")
	testutil.FailErr(t, "ReadPairBytesAt docs", err)
	if !present || string(primaryBytes) != "docs primary\n" || string(branchBytes) != "docs branch\n" {
		t.Fatalf("docs pair = (%q, %q, %v)", primaryBytes, branchBytes, present)
	}
	primaryBytes, branchBytes, present, err = promote.ReadPairBytesAt(t.Context(), "primary-id", "notes.md")
	testutil.FailErr(t, "ReadPairBytesAt primary", err)
	if present || string(primaryBytes) != "primary\n" || len(branchBytes) != 0 {
		t.Fatalf("primary pair = (%q, %q, %v)", primaryBytes, branchBytes, present)
	}
}

func TestLocateIdentityMapsBaselineSpellings(t *testing.T) {
	base := t.TempDir()
	primary := filepath.Join(base, "a")
	secondary := filepath.Join(base, "b")
	branchRoot := filepath.Join(base, "branch")
	primaryDir, err := projectroot.BranchDirForID("primary-id")
	testutil.FailErr(t, "primary branch dir", err)
	secondaryDir, err := projectroot.BranchDirForID("secondary-id")
	testutil.FailErr(t, "secondary branch dir", err)
	testutil.FailErr(t, "mkdir branch", os.MkdirAll(filepath.Join(branchRoot, secondaryDir), 0o755))

	roots := []projectroot.RootRef{
		{ID: "primary-id", Label: "app", Path: primary, IsPrimary: true},
		{ID: "secondary-id", Label: "docs", Path: secondary},
	}
	// Active root is secondary: a bare baseline spelling must still address
	// the primary root, not the active one.
	promote := PromoteRoots{Roots: roots, BranchRoot: branchRoot, ActiveRootID: "secondary-id"}
	task := &api.WorkerTask{WorkspacePath: primary, WorkerFolders: api.WorkerFolders{WorkspaceRoot: branchRoot}, WorkspaceRootID: "secondary-id"}

	id, err := promote.locateIdentity(task, "notes.md")
	testutil.FailErr(t, "locateIdentity", err)
	if id.RootID != "primary-id" || id.ScopeRel != "notes.md" {
		t.Fatalf("identity = (%q, %q)", id.RootID, id.ScopeRel)
	}
	if id.Primary != filepath.Join(primary, "notes.md") {
		t.Fatalf("primary abs = %q", id.Primary)
	}
	if id.Branch != filepath.Join(branchRoot, primaryDir, "notes.md") {
		t.Fatalf("branch abs = %q", id.Branch)
	}

	id, err = promote.locateIdentity(task, "@DOCS/notes.md")
	testutil.FailErr(t, "locateIdentity labeled", err)
	if id.RootID != "secondary-id" {
		t.Fatalf("labeled identity root = %q", id.RootID)
	}
	if id.Primary != filepath.Join(secondary, "notes.md") {
		t.Fatalf("labeled primary abs = %q", id.Primary)
	}
}

func TestConflictWritesFollowTheirResultAndRecordedRoot(t *testing.T) {
	main, library := t.TempDir(), t.TempDir()
	roots := []projectroot.RootRef{
		{ID: "main", Path: main, IsPrimary: true},
		{ID: "lib", Label: "library", Path: library},
	}
	state := promotionstate.New()
	registered := func(sid, dir, name string) bool { return len(state.Conflicts(sid, dir, name)) > 0 }
	svc := MergeService{Reconcile: state}
	preview := func(job string, files ...string) {
		task := &api.WorkerTask{ID: job, WorkspacePath: main, WorkerFolders: testbaseline.Folders(t, t.TempDir())}
		var assessment PromoteAssessment
		for _, file := range files {
			assessment.Conflicts = append(assessment.Conflicts, PromoteConflict{Path: file})
		}
		svc.registerReconcilePaths("session", task, roots, assessment)
	}
	preview("one", "@library/a.go", "./@library/name ")
	preview("two", "b.go")
	if !registered("session", library, "a.go") || registered("session", main, "a.go") ||
		!registered("session", main, "@library/name ") || registered("session", library, "name ") ||
		registered("session", main, "@library/name") || !registered("session", main, "b.go") {
		t.Fatal("conflicting paths lost their recorded root, spelling or result")
	}
	preview("one")
	if registered("session", library, "a.go") || !registered("session", main, "b.go") {
		t.Fatal("settling one result changed another result's conflict permissions")
	}
}
