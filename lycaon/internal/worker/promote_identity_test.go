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
	svc := &MergeService{Sessions: pendingInspection{sibling: api.WorkerTask{ID: "pending", WorkerFolders: testbaseline.BranchWithBaseline(t, branch, manifest), WorkspaceRootID: roots[1].ID}}}
	return func() promotionSiblings {
		got, err := loadPromotionSiblings(svc, t.Context(), "project", "parent", "selected", nil)
		testutil.FailErr(t, "inspect pending sibling", err)
		return got
	}
}

func TestReadPairAtResolvesStructuredIdentity(t *testing.T) {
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

	primaryFile, branchFile, present, err := promote.ReadPairAt(t.Context(), "secondary-id", "notes.md")
	testutil.FailErr(t, "ReadPairAt docs", err)
	if !present || string(primaryFile.Body) != "docs primary\n" || string(branchFile.Body) != "docs branch\n" {
		t.Fatalf("docs pair = (%q, %q, %v)", primaryFile.Body, branchFile.Body, present)
	}
	primaryFile, branchFile, present, err = promote.ReadPairAt(t.Context(), "primary-id", "notes.md")
	testutil.FailErr(t, "ReadPairAt primary", err)
	if present || string(primaryFile.Body) != "primary\n" || !branchFile.Empty() {
		t.Fatalf("primary pair = (%q, %q, %v)", primaryFile.Body, branchFile.Body, present)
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

// A change whose folder is no longer one of the project's is not blamed on a version of the file.
func TestChangeWithoutAProjectFolderSaysSo(t *testing.T) {
	primary, branch := t.TempDir(), t.TempDir()
	task := &api.WorkerTask{WorkspacePath: primary, WorkerFolders: api.WorkerFolders{WorkspaceRoot: branch}}
	promote := &PromoteResult{task: task, PromoteRoots: PromoteRoots{BranchRoot: branch, Roots: []projectroot.RootRef{
		{ID: "main", Path: primary, IsPrimary: true}, {ID: "lib", Label: "library", Path: t.TempDir()},
	}}}
	got := assessPromotePath3Way(t.Context(), promote, "@gone/a.go", nil)
	if want := (conflictWhy{Cause: CauseFolderUnknown}); !got.isConflict || len(got.conflict.why) != 1 || got.conflict.why[0] != want {
		t.Fatalf("verdict %+v, want %+v", got.conflict, want)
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

func TestPromotePreservesEscapedPrimaryRootNames(t *testing.T) {
	primary, secondary, branch := t.TempDir(), t.TempDir(), t.TempDir()
	roots := []projectroot.RootRef{{ID: "p", Label: "app", Path: primary, IsPrimary: true}, {ID: "s", Label: "library", Path: secondary}}
	primaryBranch, err := projectroot.BranchDirForID("p")
	testutil.FailErr(t, "primary branch directory", err)
	secondaryBranch, err := projectroot.BranchDirForID("s")
	testutil.FailErr(t, "secondary branch directory", err)
	for path, content := range map[string]string{
		filepath.Join(primary, "@library/file.txt"):               "primary literal",
		filepath.Join(secondary, "file.txt"):                      "secondary",
		filepath.Join(branch, primaryBranch, "@library/file.txt"): "literal branch",
		filepath.Join(branch, secondaryBranch, "file.txt"):        "secondary branch",
	} {
		testutil.FailErr(t, "create fixture directory", os.MkdirAll(filepath.Dir(path), 0700))
		testutil.FailErr(t, "write fixture", os.WriteFile(path, []byte(content), 0600))
	}
	task := &api.WorkerTask{WorkspacePath: primary, WorkerFolders: testbaseline.Folders(t, branch), WorkspaceRootID: "p"}
	testbaseline.RecordRoots(t, task.WorkspaceRoot, roots)
	promote, err := OpenPromoteResult(t.Context(), task, roots)
	testutil.FailErr(t, "open worker result", err)
	for _, tc := range []struct{ path, primary, branch string }{{"./@library/file.txt", "primary literal", "literal branch"}, {"@library/file.txt", "secondary", "secondary branch"}} {
		current, modified, present, err := promote.ReadPair(t.Context(), tc.path)
		testutil.FailErr(t, "read rooted pair", err)
		if !present || string(current.Body) != tc.primary || string(modified.Body) != tc.branch {
			t.Fatalf("%s = %q/%q, present=%v", tc.path, current.Body, modified.Body, present)
		}
	}
	testutil.FailErr(t, "write escaped primary path", promote.writePrimaryBytes(task, "./@library/file.txt", []byte("promoted"), nil, nil))
	actual, err := os.ReadFile(filepath.Join(primary, "@library/file.txt"))
	testutil.FailErr(t, "read primary result", err)
	if string(actual) != "promoted" {
		t.Fatalf("primary = %q", actual)
	}
	testutil.FailErr(t, "delete escaped primary path", promote.dropPrimary(task, "./@library/file.txt", nil))
	testutil.FailErr(t, "roll back already absent primary", applyOriginalPromoteMutation(promote.PromoteRoots, task, promoteMutation{path: "./@library/file.txt"}, nil))
	if _, err := os.Stat(filepath.Join(primary, "@library/file.txt")); !os.IsNotExist(err) {
		t.Fatalf("primary literal still exists: %v", err)
	}
	actual, err = os.ReadFile(filepath.Join(secondary, "file.txt"))
	testutil.FailErr(t, "read secondary result", err)
	if string(actual) != "secondary" {
		t.Fatalf("secondary changed: %q", actual)
	}
}

func TestPromoteRejectsPathsOutsideRoot(t *testing.T) {
	task := &api.WorkerTask{WorkspacePath: t.TempDir(), WorkerFolders: testbaseline.Folders(t, t.TempDir())}
	testbaseline.RecordBranch(t, "primary", task.WorkspacePath, task.WorkspaceRoot)
	promote, err := OpenPromoteResult(t.Context(), task, nil)
	testutil.FailErr(t, "open worker result", err)
	for _, path := range []string{"../outside", filepath.Join(t.TempDir(), "outside"), "bad\x00name"} {
		if _, _, _, err := promote.ReadPair(t.Context(), path); err == nil {
			t.Fatalf("accepted %q", path)
		}
	}
}

func TestPromoteRejectsUnknownSingleRootIdentity(t *testing.T) {
	primary, branch := t.TempDir(), t.TempDir()
	task := &api.WorkerTask{WorkspacePath: primary, WorkerFolders: testbaseline.Folders(t, branch), WorkspaceRootID: "primary"}
	testbaseline.RecordBranch(t, "primary", primary, branch)
	promote, err := OpenPromoteResult(t.Context(), task, []projectroot.RootRef{{ID: "primary", Path: primary, IsPrimary: true}})
	testutil.FailErr(t, "open worker result", err)
	for _, id := range []string{"", "other"} {
		if _, _, _, err := promote.ReadPairAt(t.Context(), id, "file.txt"); err == nil {
			t.Fatalf("accepted unknown root %q", id)
		}
	}
}

// Promotion targets resolve baseline spellings to their structured root
// identity; the task's active root never re-keys them.
func TestPromoteTargetsResolveBaselineSpellings(t *testing.T) {
	base := t.TempDir()
	primary, secondary := filepath.Join(base, "app"), filepath.Join(base, "den")
	testutil.FailErr(t, "mkdir roots", os.MkdirAll(primary, 0o750))
	testutil.FailErr(t, "mkdir roots", os.MkdirAll(secondary, 0o750))
	testutil.FailErr(t, "seed primary", os.WriteFile(filepath.Join(primary, "notes.md"), []byte("primary\n"), 0o600))
	testutil.FailErr(t, "seed secondary", os.WriteFile(filepath.Join(secondary, "readme.md"), []byte("docs\n"), 0o600))

	roots := []projectroot.RootRef{
		{ID: "primary-id", Label: "app", Path: primary, IsPrimary: true},
		{ID: "secondary-id", Label: "den", Path: secondary},
	}
	task := &api.WorkerTask{ProjectID: "proj", WorkspaceRootID: "secondary-id"}

	targets, err := promotionTargets(task, roots, []string{"notes.md", "@den/readme.md", "@den/gone.md"})
	testutil.FailErr(t, "snapshot promote targets", err)
	if len(targets) != 3 {
		t.Fatalf("targets = %+v", targets)
	}

	primaryTarget := targets["notes.md"]
	if primaryTarget.rootID != "primary-id" || primaryTarget.relPath != "notes.md" || primaryTarget.abs != filepath.Join(primary, "notes.md") {
		t.Fatalf("bare spelling = %+v", primaryTarget)
	}
	secondaryTarget := targets["@den/readme.md"]
	if secondaryTarget.rootID != "secondary-id" || secondaryTarget.relPath != "readme.md" || secondaryTarget.abs != filepath.Join(secondary, "readme.md") {
		t.Fatalf("labeled spelling = %+v", secondaryTarget)
	}
	missing := targets["@den/gone.md"]
	if missing.rootID != "secondary-id" || missing.relPath != "gone.md" {
		t.Fatalf("missing target = %+v", missing)
	}
}

func TestPromotePairsDoNotReadThroughLinks(t *testing.T) {
	for _, side := range []string{"project", "worker"} {
		for _, link := range []string{"file", "folder"} {
			t.Run(side+"/"+link, func(t *testing.T) {
				task := &api.WorkerTask{WorkspacePath: t.TempDir(), WorkerFolders: testbaseline.Folders(t, t.TempDir()), WorkspaceRootID: "primary"}
				root := task.WorkspacePath
				if side == "worker" {
					root = task.WorkspaceRoot
				}
				testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(root, "private"), []byte("not selected"), 0600))
				path := "visible"
				dest := "private"
				if link == "folder" {
					path = "visible/private"
					dest = "."
				}
				testutil.FailErr(t, "link", os.Symlink(dest, filepath.Join(root, "visible")))
				testbaseline.RecordBranch(t, "primary", task.WorkspacePath, task.WorkspaceRoot)
				result, err := OpenPromoteResult(t.Context(), task, []projectroot.RootRef{{ID: "primary", Path: task.WorkspacePath, IsPrimary: true}})
				testutil.FailErr(t, "open worker result", err)
				before, after, _, err := result.ReadPairAt(t.Context(), "primary", path)
				if err == nil || before.SHA256 != "" || after.SHA256 != "" {
					t.Fatalf("read linked pair %q %q, error %v", before.Body, after.Body, err)
				}
			})
		}
	}
}
