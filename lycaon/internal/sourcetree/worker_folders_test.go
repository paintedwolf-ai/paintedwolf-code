package sourcetree

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerworkspace"
)

// A worker's folder is the first thing in its row, beside however many project
// roots the worker has a copy of, and every row is found where it is drawn.
func TestWorkerFoldersComeBeforeItsProjectCopy(t *testing.T) {
	for name, copies := range map[string]int{"no project copy": 0, "one root": 1, "two roots": 2} {
		t.Run(name, func(t *testing.T) {
			view, project := viewFixture(t)
			testutil.FailErr(t, "close the project", view.Toggle(t.Context(), nil, Address{Root: project.ID, Path: "."}, false))
			key := uuid.NewString()
			ws := WorkerWorkspace{WorkspaceKey: key, Label: "writer", State: workerworkspace.StateNone}
			resolver := &stubWorkerResolver{}
			view.SetWorkerWorkspaceResolver(resolver)
			folder := Root{Root: sourcecatalog.Root{ID: uuid.NewString(), Path: t.TempDir(), OnDemand: true}, Label: "@scratch", Worker: key}
			testutil.FailErr(t, "write folder file", os.WriteFile(filepath.Join(folder.Path, "notes.md"), []byte("notes"), 0o600))
			row := Address{WorkspaceKey: key, Root: key, Path: "."}
			want := []Address{row, {Root: folder.ID, Path: "."}, {Root: folder.ID, Path: "notes.md"}}
			if copies > 0 {
				ws.State, ws.Incarnation = workerworkspace.StateReady, "inc"
				branch := t.TempDir()
				var refs []projectroot.RootRef
				for i := range copies {
					ref := projectroot.RootRef{ID: uuid.NewString(), Label: string(rune('a' + i)), Path: filepath.Join(branch, string(rune('a'+i))), IsPrimary: i == 0}
					testutil.FailErr(t, "make project root", os.Mkdir(ref.Path, 0o700))
					testutil.FailErr(t, "write project file", os.WriteFile(filepath.Join(ref.Path, "main.go"), []byte("package main"), 0o600))
					refs = append(refs, ref)
					ws.Roots = append(ws.Roots, workerworkspace.Root{CapturedRootID: ref.ID, Label: ref.Label, IsPrimary: ref.IsPrimary})
					if copies > 1 {
						want = append(want, Address{WorkspaceKey: key, Root: ref.ID, Path: "."})
					}
					want = append(want, Address{WorkspaceKey: key, Root: ref.ID, Path: "main.go"})
				}
				resolver.byKey = map[string]struct {
					branchRoot  string
					incarnation string
					roots       []projectroot.RootRef
					marks       *workerworkspace.ChangeMarks
					computeErr  error
				}{key: {branchRoot: branch, incarnation: "inc", roots: refs}}
			}
			_, err := view.ReplaceWorkerWorkspaces(t.Context(), "chat", []WorkerWorkspace{ws})
			testutil.FailErr(t, "show worker", err)
			_, err = view.ReplaceOnDemandRoots(t.Context(), []Root{folder})
			testutil.FailErr(t, "show worker folder", err)
			shown := func(want []Address) Frame {
				t.Helper()
				var frame Frame
				testutil.WaitFor(t, "worker rows", func() bool {
					frame, err = frameForTest(t, view, t.Context(), FrameRequest{Limit: 50})
					return err == nil && frame.Extent.Complete && len(frame.Rows) == 1+len(want)
				})
				for i, address := range want {
					if frame.Rows[i+1].Address != address {
						t.Fatalf("row %d = %+v, want %+v", i+1, frame.Rows[i+1], address)
					}
				}
				return frame
			}
			closed := shown([]Address{row})
			if len(closed.Sections) != 2 || closed.Sections[1] != (Section{Kind: SectionWorkers, Start: 1}) {
				t.Fatalf("sections = %+v, want the folder only under its worker", closed.Sections)
			}

			testutil.FailErr(t, "reveal folder file", view.Reveal(t.Context(), Address{Root: folder.ID, Path: "notes.md"}))
			if copies > 1 {
				for _, root := range ws.Roots {
					testutil.FailErr(t, "open project root", view.Reveal(t.Context(), Address{WorkspaceKey: key, Root: root.CapturedRootID, Path: "main.go"}))
				}
			}
			open := shown(want)
			if !open.Rows[1].Expanded || open.Rows[2].Name != "@scratch" {
				t.Fatalf("worker rows = %+v", open.Rows)
			}
			for i, address := range want {
				location, _, err := locateForTest(t, view, t.Context(), address)
				testutil.FailErr(t, "locate row", err)
				if !location.Visible || location.Index != int64(i+1) {
					t.Fatalf("location of %+v = %+v, want %d", address, location, i+1)
				}
				page, err := frameForTest(t, view, t.Context(), FrameRequest{Offset: int64(i + 1), Limit: 1})
				testutil.FailErr(t, "read one row", err)
				if len(page.Rows) != 1 || page.Rows[0].Address != address || len(page.Ancestors) != page.Rows[0].Depth {
					t.Fatalf("page at %d = %+v", i+1, page)
				}
				for depth, ancestor := range page.Ancestors {
					if ancestor.Depth != depth || open.Rows[ancestor.Index].Address != ancestor.Address {
						t.Fatalf("ancestors of %+v = %+v", address, page.Ancestors)
					}
				}
			}

			testutil.FailErr(t, "close worker", view.Toggle(t.Context(), nil, row, false))
			shown([]Address{row})
		})
	}
}
