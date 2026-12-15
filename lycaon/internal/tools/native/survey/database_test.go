package survey

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

type databaseDrafts struct {
	tools.EditorDocuments
	drafts map[string]tools.EditorDocumentText
	opened []string
}

func (d *databaseDrafts) VisitUnsavedDocuments(_ context.Context, _ string, _ sourcebranch.ID, _ string, _ string, _ bool, visit func(tools.EditorDocumentState) error) error {
	for _, doc := range d.drafts {
		if err := visit(tools.EditorDocumentState{ID: doc.ID, RootID: doc.RootID, Path: doc.Path, Revision: doc.Revision, DraftBytes: int64(len(doc.Text)), Absent: doc.Absent}); err != nil {
			return err
		}
	}
	return nil
}

func (d *databaseDrafts) OpenDocument(_ context.Context, _ string, _ sourcebranch.ID, _ string, name string) (tools.EditorDocumentText, bool, error) {
	d.opened = append(d.opened, name)
	doc, ok := d.drafts[name]
	return doc, ok, nil
}

func TestDatabaseDraftInventory(t *testing.T) {
	root := t.TempDir()
	for name, text := range map[string]string{"saved.py": "published", ".gitignore": "ignored*.py\n", "ignored.py": "excluded"} {
		testutil.FailErr(t, "fixture", os.WriteFile(filepath.Join(root, name), []byte(text), 0600))
	}
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	docs := &databaseDrafts{drafts: map[string]tools.EditorDocumentText{}}
	tc.Source.EditorDocuments = docs
	for _, name := range []string{"draft.py", "saved.py", "ignored_draft.py", ".hidden.py"} {
		docs.drafts[name] = tools.EditorDocumentText{ID: name, Path: name, RootID: "r1", Revision: 1, Text: "one", Absent: name != "saved.py", Dirty: true}
	}
	boundary := testfixture.Boundary(t)
	scope, err := boundary.CompileReadScope(t.Context(), root, tc.ProfileID())
	testutil.FailErr(t, "scope", err)
	m, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 64 << 20, State: 64 << 20})
	testutil.FailErr(t, "budget", err)
	probe := &DatabaseView{Root: tc.Source.Roots[0], Tools: tc, Scope: scope, Boundary: boundary, Memory: m, Capture: func(context.Context, string) (string, func(), error) {
		t.Fatal("draft was read from disk")
		return "", nil, nil
	}}
	for range 2 {
		selected, err := probe.FilesAt(t.Context(), "draft.py")
		testutil.FailErr(t, "path selection", err)
		if len(selected) != 1 || selected[0].Path != "draft.py" || len(docs.opened) != 1 || docs.opened[0] != "draft.py" {
			t.Fatalf("unrequested capture: %v %v", selected, docs.opened)
		}
	}
	probe.Close()
	docs.opened = nil
	for i, text := range []string{"one", "two", "one"} {
		view := &DatabaseView{Root: tc.Source.Roots[0], Tools: tc, Scope: scope, Boundary: boundary, Memory: m, Capture: func(context.Context, string) (string, func(), error) {
			t.Fatal("draft was read from disk")
			return "", nil, nil
		}}
		files, err := view.Files(t.Context())
		testutil.FailErr(t, "inventory", err)
		if len(files) != 2 || len(docs.opened) != 2 || !slices.Contains(docs.opened, "saved.py") || !slices.Contains(docs.opened, "draft.py") {
			t.Fatalf("unexpected inventory %v opens %v", files, docs.opened)
		}
		for name, doc := range docs.drafts {
			doc.Revision++
			doc.Text = "one"
			if i == 0 {
				doc.Text = "two"
			}
			docs.drafts[name] = doc
		}
		again, err := view.Files(t.Context())
		testutil.FailErr(t, "repeat inventory", err)
		if !slices.Equal(files, again) || len(docs.opened) != 2 {
			t.Fatal("repeat inventory did not preserve pinned revisions")
		}
		for _, f := range again {
			got, err := view.Read(t.Context(), f)
			testutil.FailErr(t, "read", err)
			if string(got) != text || f != databaseFile(f.Path, text) {
				t.Fatalf("mixed draft revisions %s=%q", f.Path, got)
			}
		}
		// Same pathname, language and size cannot authorize a different revision.
		f := again[0]
		stale := databaseFile(f.Path, "old")
		if !errors.Is(view.ValidateCapture(t.Context(), stale), graph.ErrRevoked) {
			t.Fatal("capture accepted another digest")
		}
		cancelled, cancel := context.WithCancel(t.Context())
		cancel()
		if b, err := view.Read(cancelled, f); !errors.Is(err, context.Canceled) || b != nil {
			t.Fatalf("capture exposed bytes after cancellation: %v", err)
		}
		docs.opened = nil
		view.Close()
		if b, err := view.Read(t.Context(), f); !errors.Is(err, graph.ErrRevoked) || b != nil {
			t.Fatalf("view exposed a closed revision: %v", err)
		}
		if usage := m.InUse(); usage != (toolcontract.ProgramMemoryUsage{}) {
			t.Fatalf("leaked view: %+v", usage)
		}
	}
}
