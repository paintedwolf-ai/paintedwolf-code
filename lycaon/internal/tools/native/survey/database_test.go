package survey

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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
		again, err := view.Files(t.Context())
		testutil.FailErr(t, "repeat inventory", err)
		if !slices.Equal(files, again) || len(docs.opened) != 2 {
			t.Fatal("repeat inventory did not preserve pinned revisions")
		}
		// While the draft revision is unchanged, Read delivers its exact text.
		for _, f := range again {
			got, err := view.Read(t.Context(), f)
			testutil.FailErr(t, "read unchanged draft", err)
			if string(got) != text || f != databaseFile(f.Path, text) {
				t.Fatalf("unchanged draft mismatch %s=%q", f.Path, got)
			}
		}
		// Once the draft advances, repeat inventory still preserves the pinned revisions,
		// and Read must reject the stale revision with no text.
		for name, doc := range docs.drafts {
			doc.Revision++
			doc.Text = "one"
			if i == 0 {
				doc.Text = "two"
			}
			docs.drafts[name] = doc
		}
		opensBefore := len(docs.opened)
		afterAdvance, err := view.Files(t.Context())
		testutil.FailErr(t, "repeat inventory after advance", err)
		if !slices.Equal(files, afterAdvance) || len(docs.opened) != opensBefore {
			t.Fatalf("repeat inventory after advance did not preserve pinned revisions: opens %d -> %d", opensBefore, len(docs.opened))
		}
		for _, f := range again {
			if got, err := view.Read(t.Context(), f); !errors.Is(err, graph.ErrRevoked) || got != nil {
				t.Fatalf("advanced draft %s = (%q, %v), want (nil, graph.ErrRevoked)", f.Path, got, err)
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
			ctx := tools.WithCommandReadObserver(sandbox.WithSessionID(t.Context(), tc.Identity.SessionID), func(_ context.Context, id, name string) error {
				if id != "r1" {
					t.Fatal("misattributed read", id)
				}
				reads[name]++
				return nil
			})
			m, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 64 << 20, State: 64 << 20})
			testutil.FailErr(t, "budget", err)
			owner := native.ExecutionRevisions{Boundary: boundary, Memory: m}
			capture, closeReads := owner.InventorySources(tc, "r1")
			defer closeReads()
			view := &DatabaseView{Root: tc.Source.Roots[0], Tools: tc, Scope: scope, Boundary: boundary, Memory: m, Capture: capture}
			defer view.Close()
			for range 2 {
				files, err := view.Files(ctx)
				testutil.FailErr(t, "inventory", err)
				if profiles != 1 {
					t.Fatalf("%d files used %d effective profile resolutions", n, profiles)
				}
				// Unwatched first scan captures once and verifies once; the second call reuses the cached view.
				if len(files) != n || docs.visits != 2 || len(reads) != n || visits["src"] != 2 || visits["src/pkg"] != 2 || visits["blocked/private.py"] != 0 {
					t.Fatalf("unexpected visits=%v reads=%v editor=%d", visits, reads, docs.visits)
				}
				for _, file := range files {
					if visits[file.Path] != 2 || reads[file.Path] != 2 || file != databaseFile(file.Path, "answer = 42\n") {
						t.Fatalf("wrong capture %+v", file)
					}
				}
			}
			denied := func(ctx context.Context, path string) {
				text, release, err := capture(ctx, path)
				if err == nil || text != "" || release != nil {
					t.Fatalf("capture retained denied path %s", path)
				}
			}
			denied(ctx, filepath.Join(peer, "peer.py"))
			path := filepath.Join(root, "src", "pkg", "0.py")
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			denied(cancelled, path)
			denied(tools.WithCommandReadObserver(ctx, func(context.Context, string, string) error { return graph.ErrRevoked }), path)
			view.Close()
			closeReads()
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
				draft := tools.EditorDocumentText{RootID: "r1", ID: "editor", Path: "open.py", Dirty: true, Absent: true, Text: "def live(): pass\n", Revision: 1}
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
					view.Capture = func(ctx context.Context, path string) (string, func(), error) {
						text, free, err := capture(ctx, path)
						if err == nil {
							change()
						}
						return text, free, err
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

func TestDatabaseReadGrownFileReturnsRevoked(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "grow.py")
	testutil.FailErr(t, "write initial file", os.WriteFile(path, []byte("x = 1\n"), 0o600))
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	boundary := testfixture.Boundary(t)
	scope, err := boundary.CompileReadScope(t.Context(), root, tc.ProfileID())
	testutil.FailErr(t, "scope", err)
	m, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 64 << 20, State: 64 << 20})
	testutil.FailErr(t, "budget", err)

	grew := false
	view := &DatabaseView{
		Root:     tc.Source.Roots[0],
		Tools:    tc,
		Scope:    scope,
		Boundary: boundary,
		Memory:   m,
		Capture: func(_ context.Context, _ string) (string, func(), error) {
			if grew {
				return strings.Repeat("x", graph.MaxFileBytes+1), func() {}, nil
			}
			return "x = 1\n", func() {}, nil
		},
	}
	defer view.Close()

	files, err := view.Files(t.Context())
	testutil.FailErr(t, "initial files", err)
	if len(files) != 1 {
		t.Fatalf("files = %v, want 1", files)
	}
	grew = true
	got, err := view.Read(t.Context(), files[0])
	if !errors.Is(err, graph.ErrRevoked) || errors.Is(err, graph.ErrLimit) || got != nil {
		t.Fatalf("Read after file grew past limit = (%q, %v), want (nil, graph.ErrRevoked)", got, err)
	}
}

func TestDatabaseReadPreservesFixedLimitAndCallerCancel(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "fixed.py")
	testutil.FailErr(t, "write initial file", os.WriteFile(path, []byte("x = 1\n"), 0o600))
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	boundary := testfixture.Boundary(t)
	scope, err := boundary.CompileReadScope(t.Context(), root, tc.ProfileID())
	testutil.FailErr(t, "scope", err)
	m, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 64 << 20, State: 64 << 20})
	testutil.FailErr(t, "budget", err)

	t.Run("fixed_limit_not_turned_into_revoked", func(t *testing.T) {
		failWithLimit := false
		view := &DatabaseView{
			Root:     tc.Source.Roots[0],
			Tools:    tc,
			Scope:    scope,
			Boundary: boundary,
			Memory:   m,
			Capture: func(_ context.Context, _ string) (string, func(), error) {
				if failWithLimit {
					return "", nil, graph.ErrLimit
				}
				return "x = 1\n", func() {}, nil
			},
		}
		defer view.Close()

		files, err := view.Files(t.Context())
		testutil.FailErr(t, "initial files", err)
		failWithLimit = true
		got, err := view.Read(t.Context(), files[0])
		if !errors.Is(err, graph.ErrLimit) || errors.Is(err, graph.ErrRevoked) || got != nil {
			t.Fatalf("Read on fixed limit = (%q, %v), want (nil, graph.ErrLimit)", got, err)
		}
	})

	t.Run("caller_cancel_precedes_grown_file_revoked", func(t *testing.T) {
		readCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		cancelOnCapture := false
		view := &DatabaseView{
			Root:     tc.Source.Roots[0],
			Tools:    tc,
			Scope:    scope,
			Boundary: boundary,
			Memory:   m,
			Capture: func(_ context.Context, _ string) (string, func(), error) {
				if cancelOnCapture {
					cancel()
					return strings.Repeat("x", graph.MaxFileBytes+1), func() {}, nil
				}
				return "x = 1\n", func() {}, nil
			},
		}
		defer view.Close()

		files, err := view.Files(t.Context())
		testutil.FailErr(t, "initial files", err)
		cancelOnCapture = true
		got, err := view.Read(readCtx, files[0])
		if !errors.Is(err, context.Canceled) || errors.Is(err, graph.ErrRevoked) || got != nil {
			t.Fatalf("Read after caller cancel = (%q, %v), want (nil, context.Canceled)", got, err)
		}
	})

	t.Run("verifyPinned_returns_revoked_when_pinned_file_grew", func(t *testing.T) {
		grew := false
		view := &DatabaseView{
			Root:     tc.Source.Roots[0],
			Tools:    tc,
			Scope:    scope,
			Boundary: boundary,
			Memory:   m,
			Capture: func(_ context.Context, _ string) (string, func(), error) {
				if grew {
					return strings.Repeat("x", graph.MaxFileBytes+1), func() {}, nil
				}
				return "x = 1\n", func() {}, nil
			},
		}
		defer view.Close()

		files, err := view.Files(t.Context())
		testutil.FailErr(t, "initial files", err)
		if len(files) != 1 {
			t.Fatalf("files = %v, want 1", files)
		}
		pinned := view.files[files[0].Path]
		grew = true
		err = view.verifyPinned(t.Context(), files[0].Path, pinned)
		if !errors.Is(err, graph.ErrRevoked) || errors.Is(err, graph.ErrLimit) {
			t.Fatalf("verifyPinned after file grew = %v, want graph.ErrRevoked", err)
		}
	})
}

func TestSummaryUTF8PrefixDoesNotExceedLimit(t *testing.T) {
	// 4-byte rune '🐺' with limit=2 must not return 4 (exceeding limit by 2 bytes).
	if got := summaryUTF8Prefix([]byte("🐺abc"), 2); got > 2 {
		t.Fatalf("summaryUTF8Prefix(\"🐺abc\", 2) = %d, exceeds limit 2", got)
	}
}
