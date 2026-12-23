package survey

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type databaseRoots struct{ workspace.Inventory }

func (r databaseRoots) WithInventory(_ context.Context, fn func(workspace.Inventory) error) error {
	return fn(r.Inventory)
}

func TestDatabaseDraftHistoryPinsBothSides(t *testing.T) {
	root := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		testutil.FailErr(t, "fixture", os.WriteFile(filepath.Join(root, name), []byte(text), 0600))
	}
	testutil.FailErr(t, "prepare filtered parent", os.MkdirAll(filepath.Join(root, "src", "private"), 0700))
	write("src/private/hidden.py", "def hidden(): return 7\n")
	write("tracked.py", "def base(): return 1\n")
	write("ignored.py", "def private(): return 0\n")
	gittest.InitCommit(t, root, "base")
	write(".gitignore", "ignored.py\n")
	write("tracked.py", "def staged(): return 2\n")
	gittest.Run(t, root, "add", "tracked.py")
	write("src/private/hidden.py", "def changed(): return 8\n")
	write("tracked.py", "def disk(): return 3\n")
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	tc.Source.EditorDocuments = &databaseDrafts{drafts: map[string]tools.EditorDocumentText{"tracked.py": {ID: "edit", Path: "tracked.py", RootID: "r1", Revision: 4, Text: "def draft(): return 4\n", Dirty: true}}}
	v, src, _ := scopedSource(t, root, tc)
	filter := v.Scope.Filter
	v.Scope.Filter = func(path string, dir bool) bool {
		return !(dir && path == "src/private") && (filter == nil || filter(path, dir))
	}
	snapshot, err := src.Load(t.Context(), []string{"changes"})
	testutil.FailErr(t, "comparison", err)
	var changes []string
	for _, row := range snapshot.Tables["changes"] {
		changes = append(changes, row[1].(string)+":"+row[2].(string))
	}
	slices.Sort(changes)
	if !slices.Equal(changes, []string{"added:tracked.draft", "removed:tracked.base"}) {
		t.Fatalf("wrong base or live revisions: %v %v", changes, snapshot.Tables["diagnostics"])
	}
	var base graph.View
	for range 2 {
		base, err = v.Base(t.Context())
		testutil.FailErr(t, "pinned base", err)
		if _, ok := base.(graph.History); ok {
			t.Fatal("historical view acquired nested history authority")
		}
		if _, ok := base.(graph.GoModuleView); ok {
			t.Fatal("historical view exposed the live module manifest")
		}
		files, err := base.Files(t.Context())
		testutil.FailErr(t, "history inventory", err)
		if len(files) != 1 || files[0] != databaseFile(t.Context(), "tracked.py", "def base(): return 1\n") {
			t.Fatalf("historical inventory: %v", files)
		}
		hv, ok := base.(graph.HeaderView)
		if !ok {
			t.Fatal("historical view missing HeaderView")
		}
		hdr, err := hv.Header(t.Context(), files[0])
		testutil.FailErr(t, "history header", err)
		if string(hdr) != "def base(): return 1\n" {
			t.Fatalf("historical header: %q", hdr)
		}
	}
	gittest.CommitAll(t, root, "advance")
	if _, err := base.Files(t.Context()); !errors.Is(err, graph.ErrRevoked) {
		t.Fatalf("historical inventory escaped a changed HEAD: %v", err)
	}
	if _, err := src.Load(t.Context(), []string{"changes"}); !errors.Is(err, graph.ErrRevoked) {
		t.Fatalf("published stale history: %v", err)
	}
	if _, err := src.Load(t.Context(), []string{"definitions"}); err != nil {
		t.Fatalf("history invalidated frozen live view: %v", err)
	}
}

// The first history read of a view leaves the working account as it found it,
// so the queries after it keep as many files as they would have alone.
func TestHistoryLeavesWorkingMemory(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "fixture", os.WriteFile(filepath.Join(root, "tracked.py"), []byte("def base(): return 1\n"), 0600))
	gittest.InitCommit(t, root, "base")
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	v, _, _ := scopedSource(t, root, tc)
	before := v.Memory.InUse().Working
	base, err := v.Base(t.Context())
	testutil.FailErr(t, "base", err)
	files, err := base.Files(t.Context())
	testutil.FailErr(t, "history inventory", err)
	if len(files) != 1 {
		t.Fatalf("history lists %v", files)
	}
	if after := v.Memory.InUse().Working; after != before {
		t.Fatalf("working account holds %d bytes after a history read, %d before it", after, before)
	}
}

func scopedSource(t *testing.T, root string, tc tools.ToolContext) (*DatabaseView, *graph.Source, *workspace.Root) {
	t.Helper()
	return scopedSourceWithin(t, root, tc, toolcontract.ProgramMemoryLimits{Working: 64 << 20, State: 64 << 20})
}

func scopedSourceWithin(t *testing.T, root string, tc tools.ToolContext, limits toolcontract.ProgramMemoryLimits) (*DatabaseView, *graph.Source, *workspace.Root) {
	t.Helper()
	inventory := databaseRoots{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: tc.Identity.SessionID, Actor: "reader"}, Roots: []workspace.Root{{ID: "r1", Label: "root", Visible: true, ReadOnly: true, Authority: "visible"}}}}
	dir := workspace.NewDirectory(filepath.Join(t.TempDir(), "session"), func() error { t.Error("read-only comparison created state"); return graph.ErrRevoked })
	t.Cleanup(func() { testutil.FailErr(t, "close directory", dir.Close()) })
	frame, err := dir.Capture(t.Context(), inventory, inventory.Scope)
	testutil.FailErr(t, "frame", err)
	tc.Host.Databases = frame
	boundary := testfixture.Boundary(t)
	scope, err := boundary.CompileReadScope(t.Context(), root, tc.ProfileID())
	testutil.FailErr(t, "scope", err)
	m, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "budget", err)
	revisions := native.ExecutionRevisions{Boundary: boundary, Memory: m}
	reads := revisions.InventorySources(tc, tc.Source.Roots[0].ID, graph.MaxFileBytes, graph.MaxHeaderBytes)
	t.Cleanup(reads.Close)
	v := &DatabaseView{Root: tc.Source.Roots[0], Tools: tc, Scope: scope, IdentityValue: graph.Identity{RootID: frame.Entries()[0].Key, SnapshotID: "head", Label: "root", Visibility: scope.Key}, Boundary: boundary, Memory: m, Capture: reads.Capture, Head: reads.Head}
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
	return v, src, &inventory.Roots[0]
}
