package survey

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
)

type databaseDrafts struct {
	tools.EditorDocuments
	mu     sync.Mutex
	drafts map[string]tools.EditorDocumentText
	opened []string
	visits int
}

func (d *databaseDrafts) VisitUnsavedDocuments(_ context.Context, _ string, _ sourcebranch.ID, _ string, _ string, _ bool, visit func(tools.EditorDocumentState) error) error {
	d.mu.Lock()
	d.visits++
	snapshot := make([]tools.EditorDocumentState, 0, len(d.drafts))
	for _, doc := range d.drafts {
		snapshot = append(snapshot, tools.EditorDocumentState{ID: doc.ID, RootID: doc.RootID, Path: doc.Path, Revision: doc.Revision, DraftBytes: int64(len(doc.Text)), Absent: doc.Absent})
	}
	d.mu.Unlock()
	for _, state := range snapshot {
		if err := visit(state); err != nil {
			return err
		}
	}
	return nil
}

func (d *databaseDrafts) OpenDocument(_ context.Context, _ string, _ sourcebranch.ID, _ string, name string) (tools.EditorDocumentText, bool, error) {
	d.mu.Lock()
	d.opened = append(d.opened, name)
	doc, ok := d.drafts[name]
	d.mu.Unlock()
	return doc, ok, nil
}

func (d *databaseDrafts) DraftFile(_ context.Context, _, documentID string, _ int64) (tools.EditorDraftFile, error) {
	for _, doc := range d.drafts {
		if doc.ID == documentID {
			return tools.EditorDraftFile{Document: doc, Content: doc.Text, Bytes: []byte(doc.Text)}, nil
		}
	}
	return tools.EditorDraftFile{}, tools.ErrEditorDocumentMoved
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
		docs.drafts[name] = tools.EditorDocumentText{ID: name, Path: name, RootID: "r1", Revision: 1, Text: "one", Absent: name != "saved.py"}
	}
	boundary := testfixture.Boundary(t)
	scope, err := boundary.CompileReadScope(t.Context(), root, tc.ProfileID())
	testutil.FailErr(t, "scope", err)
	m, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 64 << 20, State: 64 << 20})
	testutil.FailErr(t, "budget", err)
	probe := &DatabaseView{Root: tc.Source.Roots[0], Tools: tc, Scope: scope, Boundary: boundary, Memory: m, Capture: func(context.Context, string) (sourceview.InventoryCapture, error) {
		t.Fatal("draft was read from disk")
		return sourceview.InventoryCapture{}, nil
	}}
	for range 2 {
		selected, err := probe.FilesAt(t.Context(), graph.ReadsPath, "draft.py")
		testutil.FailErr(t, "path selection", err)
		if len(selected) != 1 || selected[0].Path != "draft.py" || len(docs.opened) != 1 || docs.opened[0] != "draft.py" {
			t.Fatalf("unrequested capture: %v %v", selected, docs.opened)
		}
	}
	probe.Close()
	docs.opened = nil
	for i, text := range []string{"one", "two", "one"} {
		view := &DatabaseView{Root: tc.Source.Roots[0], Tools: tc, Scope: scope, Boundary: boundary, Memory: m, Capture: func(context.Context, string) (sourceview.InventoryCapture, error) {
			t.Fatal("draft was read from disk")
			return sourceview.InventoryCapture{}, nil
		}}
		files, err := view.Files(t.Context(), graph.ReadsPath)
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
		again, err := view.Files(t.Context(), graph.ReadsPath)
		testutil.FailErr(t, "repeat inventory", err)
		if !slices.Equal(files, again) || len(docs.opened) != 2 {
			t.Fatal("repeat inventory did not preserve pinned revisions")
		}
		for _, f := range again {
			got, err := view.Read(t.Context(), f)
			testutil.FailErr(t, "read", err)
			if string(got) != text || f != databaseFile(t.Context(), f.Path, text) {
				t.Fatalf("mixed draft revisions %s=%q", f.Path, got)
			}
		}
		// Same pathname, language and size cannot authorize a different revision.
		f := again[0]
		stale := databaseFile(t.Context(), f.Path, "old")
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

type inventoryDraftCount struct {
	databaseDrafts
	visits int
}

func (d *inventoryDraftCount) VisitUnsavedDocuments(ctx context.Context, project string, branch sourcebranch.ID, root, path string, descend bool, visit func(tools.EditorDocumentState) error) error {
	d.visits++
	return d.databaseDrafts.VisitUnsavedDocuments(ctx, project, branch, root, path, descend, visit)
}

// Exercise the actual disk, overlay, path and memory owners. Work scales
// with admitted entries, not path depth times file count. Repeating a
// query does not reread siblings or ask the editor for another generation.
func TestDatabaseInventoryWorkAndAuthority(t *testing.T) {
	for _, n := range []int{1, 32} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			root, peer := t.TempDir(), t.TempDir()
			tc := testfixture.Context(root)
			tc.Identity.ProjectID = "project"
			tc.Source.Roots = append(tc.Source.Roots, projectroot.RootRef{ID: "peer", Label: "peer", Path: peer})
			docs := new(inventoryDraftCount)
			tc.Source.EditorDocuments = docs
			write := func(dir, rel string) {
				path := filepath.Join(dir, filepath.FromSlash(rel))
				testutil.FailErr(t, "prepare", os.MkdirAll(filepath.Dir(path), 0700))
				testutil.FailErr(t, "source", os.WriteFile(path, []byte("answer = 42\n"), 0600))
			}
			for i := range n {
				write(root, "src/pkg/"+strconv.Itoa(i)+".py")
			}
			write(root, "blocked/private.py")
			write(peer, "peer.py")
			boundary := testfixture.Boundary(t)
			scope, err := boundary.CompileReadScope(t.Context(), root, tc.ProfileID())
			testutil.FailErr(t, "scope", err)
			filter := scope.Filter
			visits := map[string]int{}
			scope.Filter = func(rel string, dir bool) bool {
				visits[rel]++
				return rel != "blocked" && filter(rel, dir)
			}
			reads := map[string]int{}
			profiles := 0
			boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
				profiles++
				return []sandbox.ToolProfile{{ID: tc.ProfileID()}}
			})
			ctx := tools.WithCommandReadObserver(sandbox.WithSessionID(t.Context(), tc.Identity.SessionID), func(_ context.Context, abs string) error {
				rel, err := filepath.Rel(root, abs)
				testutil.FailErr(t, "relative observed read", err)
				reads[filepath.ToSlash(rel)]++
				return nil
			})
			m, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 64 << 20, State: 64 << 20})
			testutil.FailErr(t, "budget", err)
			owner := native.ExecutionRevisions{Boundary: boundary, Memory: m}
			source := owner.InventorySources(tc, "r1", graph.MaxFileBytes, graph.MaxHeaderBytes)
			defer source.Close()
			view := &DatabaseView{Root: tc.Source.Roots[0], Tools: tc, Scope: scope, Boundary: boundary, Memory: m, Capture: source.Capture}
			defer view.Close()
			for range 2 {
				files, err := view.Files(ctx, graph.ReadsPath)
				testutil.FailErr(t, "inventory", err)
				if profiles != 1 {
					t.Fatalf("%d files used %d effective profile resolutions", n, profiles)
				}
				// First scan captures once and confirms by observation (or a second
				// read if unsettled); the second call reuses the cached view.
				if len(files) != n || docs.visits != 2 || len(reads) != n || visits["src"] != 2 || visits["src/pkg"] != 2 || visits["blocked/private.py"] != 0 {
					t.Fatalf("unexpected visits=%v reads=%v editor=%d", visits, reads, docs.visits)
				}
				for _, file := range files {
					if visits[file.Path] < 1 || visits[file.Path] > 2 || reads[file.Path] < 1 || reads[file.Path] > 2 || file != databaseFile(t.Context(), file.Path, "answer = 42\n") {
						t.Fatalf("wrong capture %+v visits=%d reads=%d", file, visits[file.Path], reads[file.Path])
					}
				}
			}
			denied := func(ctx context.Context, path string) {
				captured, err := source.Capture(ctx, path)
				if err == nil || captured.Text != "" || captured.Close != nil {
					t.Fatalf("capture retained denied path %s", path)
				}
			}
			denied(ctx, filepath.Join(peer, "peer.py"))
			path := filepath.Join(root, "src", "pkg", "0.py")
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			denied(cancelled, path)
			denied(tools.WithCommandReadObserver(ctx, func(context.Context, string) error { return graph.ErrRevoked }), path)
			view.Close()
			source.Close()
			denied(ctx, path)
			if m.InUse() != (toolcontract.ProgramMemoryUsage{}) {
				t.Fatal("state retained", m.InUse())
			}
		})
	}
}

// A disk read can race a new draft, a revision update, a close or an
// authority change. Trigger each transition during capture, before any
// result can be accepted from the newly built or cached graph.
func TestDatabaseInventoryRevalidatesBeforeDelivery(t *testing.T) {
	for _, phase := range []string{"arrival", "revision", "retired", "reopened", "workspace", "authority", "reassigned", "frozen", "profile"} {
		for _, when := range []string{"capture", "replay"} {
			t.Run(phase+"/"+when, func(t *testing.T) {
				root := t.TempDir()
				testutil.FailErr(t, "disk", os.WriteFile(filepath.Join(root, "disk.py"), []byte("def published(): pass\n"), 0600))
				tc := testfixture.Context(root)
				tc.Identity.ProjectID = "p"
				docs := &databaseDrafts{drafts: map[string]tools.EditorDocumentText{}}
				draft := tools.EditorDocumentText{RootID: "r1", ID: "editor", Path: "open.py", Absent: true, Text: "def live(): pass\n", Revision: 1}
				if phase == "revision" || phase == "retired" || phase == "reopened" {
					docs.drafts[draft.Path] = draft
				}
				tc.Source.EditorDocuments = docs
				view, source, authority := scopedSource(t, root, tc)
				ctx := sandbox.WithSessionID(t.Context(), tc.Identity.SessionID)
				changed := false
				change := func() {
					changed = true
					switch phase {
					case "arrival":
						draft.Path = "disk.py"
						draft.Absent = false
					case "revision":
						draft.Revision++
					case "retired":
						delete(docs.drafts, draft.Path)
						return
					case "reopened":
						draft.ID = "replacement"
					case "workspace":
						draft.Path = "go.work"
					case "authority":
						authority.Visible = false
						return
					case "reassigned":
						authority.Authority = "other incarnation"
						return
					case "frozen":
						authority.Frozen = true
						return
					case "profile":
						view.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
							return []sandbox.ToolProfile{{ID: tc.ProfileID(), ReadGlobs: []string{"other/**"}}}
						})
						return
					}
					docs.drafts[draft.Path] = draft
				}
				if when == "capture" {
					capture := view.Capture
					view.Capture = func(ctx context.Context, path string) (sourceview.InventoryCapture, error) {
						captured, err := capture(ctx, path)
						if err == nil {
							change()
						}
						return captured, err
					}
				} else {
					initial, err := source.Load(ctx, []string{"definitions"})
					testutil.FailErr(t, "initial delivery", err)
					wantFunctions := []string{"disk.py:published"}
					if len(docs.drafts) != 0 {
						wantFunctions = append(wantFunctions, "open.py:live")
					}
					var functions []string
					for _, row := range initial.Tables["definitions"] {
						if row[3] == "function" {
							functions = append(functions, row[4].(string)+":"+row[1].(string))
						}
					}
					slices.Sort(functions)
					if !slices.Equal(functions, wantFunctions) {
						t.Fatalf("initial functions %v, want %v", functions, wantFunctions)
					}
					change()
				}
				result, err := source.Load(ctx, []string{"definitions"})
				if when == "capture" && (phase == "arrival" || phase == "workspace") {
					testutil.FailErr(t, "retry after "+phase, err)
					wantFn := "disk.py:live"
					if phase == "workspace" {
						wantFn = "disk.py:published"
					}
					var functions []string
					for _, row := range result.Tables["definitions"] {
						if row[3] == "function" {
							functions = append(functions, row[4].(string)+":"+row[1].(string))
						}
					}
					slices.Sort(functions)
					if !slices.Equal(functions, []string{wantFn}) {
						t.Fatalf("transition %s after retry functions = %v, want [%s]", phase, functions, wantFn)
					}
					return
				}
				want := graph.ErrRevoked
				switch phase {
				case "authority", "reassigned":
					want = workspace.ErrStale
				case "frozen":
					want = workspace.ErrBusy
				}
				if !changed || !errors.Is(err, want) || result.Tables != nil {
					t.Fatalf("transition %s exposed stale definitions: %+v %v", phase, result, err)
				}
			})
		}
	}
}

func TestSummaryUTF8PrefixDoesNotExceedLimit(t *testing.T) {
	// 4-byte rune '🐺' with limit=2 must not return 4 (exceeding limit by 2 bytes).
	if got := summaryUTF8Prefix([]byte("🐺abc"), 2); got > 2 {
		t.Fatalf("summaryUTF8Prefix(\"🐺abc\", 2) = %d, exceeds limit 2", got)
	}
}
