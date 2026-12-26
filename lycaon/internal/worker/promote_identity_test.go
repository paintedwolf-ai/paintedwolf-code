package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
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
		ids, nested := got.overlap(promoteIdentity{RootID: tc.id, ScopeRel: tc.rel})
		if nested != tc.nested || (tc.exact || tc.nested) != slices.Equal(ids, []string{"pending"}) || (!tc.exact && !tc.nested && len(ids) != 0) {
			t.Fatalf("overlap %+v: ids %v, nested %v", tc, ids, nested)
		}
	}
}

type pendingInspection struct {
	MergeSessionLister
	sibling api.WorkerTask
}

func (p pendingInspection) ListPendingOverlayPromote(context.Context, string) ([]api.WorkerTask, error) {
	return []api.WorkerTask{p.sibling}, nil
}

func pendingInspector(t *testing.T, roots []projectroot.RootRef, branch string) func() promotionSiblings {
	t.Helper()
	data := t.TempDir()
	var meta workspace.JobMeta
	for _, root := range roots {
		meta.Roots = append(meta.Roots, workspace.JobMetaRoot{ID: root.ID, Path: root.Path, Label: root.Label, IsPrimary: root.IsPrimary})
	}
	meta.SnapshotComplete = true
	testutil.FailErr(t, "record topology", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branch), meta))
	store := workspacebaseline.New(nil, sourceblob.New(filepath.Join(data, "source-content")), filepath.Join(data, "manifests"))
	manifest, err := store.Capture(t.Context(), "pending", workspacebaseline.Branch(roots, branch))
	testutil.FailErr(t, "capture sibling", err)
	svc := &MergeService{Sessions: pendingInspection{sibling: api.WorkerTask{ID: "pending", WorkspaceRoot: branch, WorkspaceRootID: roots[1].ID, WorkspaceBaselinePath: manifest}}}
	return func() promotionSiblings {
		got, err := svc.promotionSiblings(t.Context(), "parent", "selected")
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
	task := &api.WorkerTask{WorkspacePath: primary, WorkspaceRoot: branchRoot, WorkspaceRootID: "secondary-id"}
	promote := PromoteRoots{Roots: roots, BranchRoot: branchRoot, ActiveRootID: "secondary-id"}

	primaryBytes, branchBytes, present, err := promote.ReadPairBytesAt(task, "secondary-id", "notes.md")
	testutil.FailErr(t, "ReadPairBytesAt docs", err)
	if !present || string(primaryBytes) != "docs primary\n" || string(branchBytes) != "docs branch\n" {
		t.Fatalf("docs pair = (%q, %q, %v)", primaryBytes, branchBytes, present)
	}
	primaryBytes, branchBytes, present, err = promote.ReadPairBytesAt(task, "primary-id", "notes.md")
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
	task := &api.WorkerTask{WorkspacePath: primary, WorkspaceRoot: branchRoot, WorkspaceRootID: "secondary-id"}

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

func TestDropRefusesAnUnreadableParent(t *testing.T) {
	for _, side := range []string{"worker", "project"} {
		t.Run(side, func(t *testing.T) {
			branch, project := t.TempDir(), t.TempDir()
			dir := branch
			if side == "project" {
				dir = project
			}
			testutil.FailErr(t, "create inaccessible parent", os.Symlink("loop", filepath.Join(dir, "loop")))
			work := promoteWork{task: &api.WorkerTask{WorkspaceRoot: branch, WorkspacePath: project}}
			const name = "loop/child"
			drop := []api.WorkerPromoteResolution{{Path: name, Action: api.WorkerPromoteResolutionActionDrop}}
			work.inspection.Paths = []string{name}
			got, _, _, err := (&MergeService{}).preparePromoteOverlayPlans(t.Context(), work, api.PromoteOverlayInput{Resolutions: drop})

			var pathErr *os.PathError
			if !errors.As(err, &pathErr) || pathErr.Path != filepath.Join(dir, name) || len(got.all) != 0 || len(got.dropped) != 0 {
				t.Fatalf("failed directory read produced %v, error %v", got, err)
			}
		})
	}
}
