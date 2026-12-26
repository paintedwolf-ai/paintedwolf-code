package toolhost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
)

type moveHarness struct {
	dir    string
	docs   *pythonEditorDocsStub
	tc     tools.ToolContext
	bridge pythondocuments.EditorBridge
	store  *pythondocuments.HostDocumentStore
}

func newMoveHarness(t *testing.T) *moveHarness {
	t.Helper()
	dir := t.TempDir()
	docs := newPythonEditorDocsStub()
	docs.saved = true
	docs.applyHook = func(edit tools.EditorDocumentEdit) (tools.EditorDocumentApplied, error) {
		for _, doc := range docs.docs {
			if doc.ID != edit.DocumentID {
				continue
			}
			if edit.ExpectedRevision != 0 && edit.ExpectedRevision != doc.Revision {
				return tools.EditorDocumentApplied{}, &tools.EditorDocumentMoved{
					DocumentID: doc.ID, Expected: edit.ExpectedRevision, Current: doc.Revision,
				}
			}
			if edit.Pin != nil && edit.Pin.Revision != 0 && edit.Pin.Revision != doc.Revision {
				return tools.EditorDocumentApplied{}, tools.ErrEditorExecutionConflict
			}
			dstAbs := filepath.Join(dir, filepath.FromSlash(doc.Path))
			if err := os.WriteFile(dstAbs, []byte(edit.Content), 0o600); err != nil {
				return tools.EditorDocumentApplied{}, err
			}
			doc.Revision++
			doc.Text = edit.Content
			doc.Dirty = false
			doc.Absent = false
			doc.BaseSHA256 = pythondocuments.SHA256Hex([]byte(edit.Content))
			docs.applied++
			return tools.EditorDocumentApplied{Document: *doc, Saved: true}, nil
		}
		return tools.EditorDocumentApplied{}, tools.ErrEditorDocumentMoved
	}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "sess-1", ToolCallID: "call-move"},
		Source: tools.InvocationSource{
			SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			ActiveRootID:        "r1",
			Roots:               []projectroot.RootRef{{ID: "r1", Label: "workspace", Path: dir}},
			EditorDocuments:     docs,
		},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}
	roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
	bridge := NewEditorDocumentsBridge(tc)
	door := native.NewPythonMutationDoor(tc, roots)
	store := pythondocuments.NewHostDocumentStore(roots, bridge, door)
	return &moveHarness{dir: dir, docs: docs, tc: tc, bridge: bridge, store: store}
}

func (h *moveHarness) rebuildStore() {
	roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: h.dir}}
	h.bridge = NewEditorDocumentsBridge(h.tc)
	door := native.NewPythonMutationDoor(h.tc, roots)
	h.store = pythondocuments.NewHostDocumentStore(roots, h.bridge, door)
}

func (h *moveHarness) openDoc(rel, text string, absent bool) pythondocuments.DocumentRevision {
	doc := &tools.EditorDocumentText{
		ID:       "doc-" + rel,
		RootID:   "r1",
		Path:     rel,
		Revision: 1,
		Text:     text,
		Absent:   absent,
	}
	if !absent {
		doc.BaseSHA256 = pythondocuments.SHA256Hex([]byte(text))
	}
	h.docs.docs["r1/"+rel] = doc
	return pythondocuments.RevisionFromEditorDraft("r1", "", pythondocuments.EditorDraft{
		DocumentID: doc.ID,
		Revision:   "1",
		Bytes:      []byte(text),
		DiskSHA256: doc.BaseSHA256,
		Absent:     absent,
	})
}

type pathSnapshot struct {
	exists     bool
	isDir      bool
	isLink     bool
	bytes      string
	linkTarget string
	dirEntries []string
}

func snapshotPath(t *testing.T, abs string) pathSnapshot {
	t.Helper()
	info, err := os.Lstat(abs)
	if os.IsNotExist(err) {
		return pathSnapshot{exists: false}
	}
	testutil.FailErr(t, "lstat "+abs, err)
	snap := pathSnapshot{
		exists: true,
		isDir:  info.IsDir(),
		isLink: info.Mode()&os.ModeSymlink != 0,
	}
	switch {
	case snap.isLink:
		target, err := os.Readlink(abs)
		testutil.FailErr(t, "readlink "+abs, err)
		snap.linkTarget = target
	case snap.isDir:
		entries, err := os.ReadDir(abs)
		testutil.FailErr(t, "readdir "+abs, err)
		for _, e := range entries {
			snap.dirEntries = append(snap.dirEntries, e.Name())
		}
	default:
		data, err := os.ReadFile(abs)
		testutil.FailErr(t, "readfile "+abs, err)
		snap.bytes = string(data)
	}
	return snap
}

func snapshotsEqual(a, b pathSnapshot) bool {
	if a.exists != b.exists || a.isDir != b.isDir || a.isLink != b.isLink ||
		a.bytes != b.bytes || a.linkTarget != b.linkTarget || len(a.dirEntries) != len(b.dirEntries) {
		return false
	}
	for i := range a.dirEntries {
		if a.dirEntries[i] != b.dirEntries[i] {
			return false
		}
	}
	return true
}

func seedMoveKind(t *testing.T, dir, rel, kind, content string) pythondocuments.DocumentRevision {
	t.Helper()
	abs := filepath.Join(dir, filepath.FromSlash(rel))
	switch kind {
	case "file":
		testutil.FailErr(t, "write "+rel, os.WriteFile(abs, []byte(content), 0o600))
		sha := pythondocuments.SHA256Hex([]byte(content))
		return pythondocuments.DocumentRevision{RootID: "r1", DocumentRevision: "disk:" + sha, DiskSHA256: sha}
	case "link":
		target := filepath.Join(dir, "link-target.txt")
		testutil.FailErr(t, "write link target", os.WriteFile(target, []byte("from-link-target\n"), 0o600))
		testutil.FailErr(t, "symlink "+rel, os.Symlink("link-target.txt", abs))
		sha := pythondocuments.SHA256Hex([]byte("link-target.txt"))
		return pythondocuments.DocumentRevision{RootID: "r1", DocumentRevision: "link:" + sha, DiskSHA256: sha}
	case "folder":
		testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(abs, 0o700))
		testutil.FailErr(t, "write folder child", os.WriteFile(filepath.Join(abs, "child.txt"), []byte(content), 0o600))
		return pythondocuments.DocumentRevision{RootID: "r1", DocumentRevision: "dir:1"}
	case "empty_folder":
		testutil.FailErr(t, "mkdir empty "+rel, os.MkdirAll(abs, 0o700))
		return pythondocuments.DocumentRevision{RootID: "r1", DocumentRevision: "dir:empty"}
	case "full_folder":
		testutil.FailErr(t, "mkdir full "+rel, os.MkdirAll(abs, 0o700))
		testutil.FailErr(t, "write full child", os.WriteFile(filepath.Join(abs, "existing.txt"), []byte("keep\n"), 0o600))
		return pythondocuments.DocumentRevision{RootID: "r1", DocumentRevision: "dir:full"}
	default:
		t.Fatalf("unknown kind %q", kind)
		return pythondocuments.DocumentRevision{}
	}
}

func TestPublishMoveOpenMatchesClosedMatrix(t *testing.T) {
	srcKinds := []string{"file", "folder", "link"}
	dstKinds := []string{"file", "empty_folder", "full_folder"}

	for _, srcKind := range srcKinds {
		for _, dstKind := range dstKinds {
			name := srcKind + "_onto_" + dstKind
			t.Run(name, func(t *testing.T) {
				run := func(openTarget bool) (*moveHarness, error) {
					h := newMoveHarness(t)
					srcRev := seedMoveKind(t, h.dir, "src", srcKind, "source-content\n")
					dstRev := seedMoveKind(t, h.dir, "dst", dstKind, "old-dst-content\n")
					if openTarget {
						openRev := h.openDoc("dst", "old-dst-content\n", false)
						if dstKind == "file" {
							dstRev = openRev
						}
					}
					_, err := h.store.PublishMove(t.Context(), pythondocuments.PublishMoveRequest{
						Source:             pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "src"},
						SourceBaseRevision: srcRev,
						Target:             pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "dst"},
						TargetBaseRevision: dstRev,
					})
					return h, err
				}

				closedH, closedErr := run(false)
				openH, openErr := run(true)

				if (closedErr == nil) != (openErr == nil) {
					t.Fatalf("open vs closed error mismatch: closed=%v open=%v", closedErr, openErr)
				}
				if closedErr != nil {
					var closedErrno, openErrno pythonruntime.Errno
					if !errors.As(closedErr, &closedErrno) || !errors.As(openErr, &openErrno) || closedErrno != openErrno {
						t.Fatalf("errno mismatch: closed=%v open=%v", closedErr, openErr)
					}
				}

				closedDst := snapshotPath(t, filepath.Join(closedH.dir, "dst"))
				openDst := snapshotPath(t, filepath.Join(openH.dir, "dst"))
				if !snapshotsEqual(closedDst, openDst) {
					t.Fatalf("dst disk mismatch: closed=%+v open=%+v", closedDst, openDst)
				}

				closedSrc := snapshotPath(t, filepath.Join(closedH.dir, "src"))
				openSrc := snapshotPath(t, filepath.Join(openH.dir, "src"))
				if !snapshotsEqual(closedSrc, openSrc) {
					t.Fatalf("src disk mismatch: closed=%+v open=%+v", closedSrc, openSrc)
				}

				doc := openH.docs.docs["r1/dst"]
				if srcKind == "file" && dstKind == "file" {
					if openErr != nil {
						t.Fatalf("expected file->open file to succeed, got %v", openErr)
					}
					if doc.Text != "source-content\n" || openH.docs.applied != 1 {
						t.Fatalf("open draft not updated: text=%q applied=%d", doc.Text, openH.docs.applied)
					}
				} else {
					if openH.docs.applied != 0 {
						t.Fatalf("non-regular or non-file target unexpectedly used editor apply (%d)", openH.docs.applied)
					}
					if doc.Text != "old-dst-content\n" {
						t.Fatalf("open draft unexpectedly mutated: text=%q", doc.Text)
					}
				}
			})
		}
	}
}

func TestPublishMoveRejectsChangedSourceBeforeSettle(t *testing.T) {
	for _, hasModified := range []bool{false, true} {
		name := "unmodified"
		if hasModified {
			name = "has_modified_bytes"
		}
		t.Run(name, func(t *testing.T) {
			h := newMoveHarness(t)
			srcRev := seedMoveKind(t, h.dir, "src.txt", "file", "v1\n")
			testutil.FailErr(t, "write dst.txt", os.WriteFile(filepath.Join(h.dir, "dst.txt"), []byte("dst-orig\n"), 0o600))
			dstRev := h.openDoc("dst.txt", "dst-orig\n", false)

			// Source changes on disk after capture and before settlement.
			testutil.FailErr(t, "mutate src.txt", os.WriteFile(filepath.Join(h.dir, "src.txt"), []byte("v2-external\n"), 0o600))

			req := pythondocuments.PublishMoveRequest{
				Source:             pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "src.txt"},
				SourceBaseRevision: srcRev,
				Target:             pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "dst.txt"},
				TargetBaseRevision: dstRev,
				HasModifiedBytes:   hasModified,
			}
			if hasModified {
				req.Bytes = []byte("overlay-modified\n")
			}

			_, err := h.store.PublishMove(t.Context(), req)
			var rce *pythondocuments.RevisionConflictError
			if !errors.As(err, &rce) {
				t.Fatalf("PublishMove err = %v, want *RevisionConflictError", err)
			}
			if h.docs.applied != 0 {
				t.Fatalf("open target was modified (%d applies) despite changed source", h.docs.applied)
			}
			if got := h.docs.docs["r1/dst.txt"].Text; got != "dst-orig\n" {
				t.Fatalf("draft text = %q, want %q", got, "dst-orig\n")
			}
			if got := snapshotPath(t, filepath.Join(h.dir, "dst.txt")).bytes; got != "dst-orig\n" {
				t.Fatalf("dst disk = %q, want %q", got, "dst-orig\n")
			}
			if got := snapshotPath(t, filepath.Join(h.dir, "src.txt")).bytes; got != "v2-external\n" {
				t.Fatalf("src disk = %q, want %q", got, "v2-external\n")
			}
		})
	}
}

func TestPublishMoveRejectsSourceChangedDuringReview(t *testing.T) {
	h := newMoveHarness(t)
	srcRev := seedMoveKind(t, h.dir, "src.txt", "file", "v1\n")
	testutil.FailErr(t, "write dst.txt", os.WriteFile(filepath.Join(h.dir, "dst.txt"), []byte("dst-orig\n"), 0o600))
	dstRev := h.openDoc("dst.txt", "dst-orig\n", false)

	reviewCalls := 0
	h.tc.Files.FileChangeAsks = func(context.Context, tools.FileChange) (bool, error) { return true, nil }
	h.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
		reviewCalls++
		if len(changes) != 2 {
			t.Fatalf("coupled review received %d changes, want 2", len(changes))
		}
		// Another writer changes src.txt while the person is answering the question.
		testutil.FailErr(t, "mutate src.txt during review", os.WriteFile(filepath.Join(h.dir, "src.txt"), []byte("v2-during-review\n"), 0o600))
		return nil
	}
	h.rebuildStore()

	_, err := h.store.PublishMove(t.Context(), pythondocuments.PublishMoveRequest{
		Source:             pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "src.txt"},
		SourceBaseRevision: srcRev,
		Target:             pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "dst.txt"},
		TargetBaseRevision: dstRev,
	})
	var rce *pythondocuments.RevisionConflictError
	if !errors.As(err, &rce) {
		t.Fatalf("PublishMove err = %v, want *RevisionConflictError", err)
	}
	if reviewCalls != 1 {
		t.Fatalf("reviewCalls = %d, want 1", reviewCalls)
	}
	if h.docs.applied != 0 {
		t.Fatalf("open target was modified (%d applies) after source changed during review", h.docs.applied)
	}
	if got := h.docs.docs["r1/dst.txt"].Text; got != "dst-orig\n" {
		t.Fatalf("draft text = %q, want %q", got, "dst-orig\n")
	}
	if got := snapshotPath(t, filepath.Join(h.dir, "dst.txt")).bytes; got != "dst-orig\n" {
		t.Fatalf("dst disk = %q, want %q", got, "dst-orig\n")
	}
	if got := snapshotPath(t, filepath.Join(h.dir, "src.txt")).bytes; got != "v2-during-review\n" {
		t.Fatalf("src disk = %q, want %q", got, "v2-during-review\n")
	}
}

func TestPublishMoveCoupledReviewDeclinedAndApproved(t *testing.T) {
	t.Run("declined_leaves_draft_disk_and_source_unchanged", func(t *testing.T) {
		h := newMoveHarness(t)
		srcRev := seedMoveKind(t, h.dir, "src.txt", "file", "from-src\n")
		testutil.FailErr(t, "write dst.txt", os.WriteFile(filepath.Join(h.dir, "dst.txt"), []byte("dst-orig\n"), 0o600))
		dstRev := h.openDoc("dst.txt", "dst-orig\n", false)

		wantDecline := errors.New("person declined move")
		reviewCalls := 0
		var reviewed []tools.FileChange
		h.tc.Files.FileChangeAsks = func(context.Context, tools.FileChange) (bool, error) { return true, nil }
		h.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
			reviewCalls++
			reviewed = append(reviewed, changes...)
			return wantDecline
		}
		h.rebuildStore()

		_, err := h.store.PublishMove(t.Context(), pythondocuments.PublishMoveRequest{
			Source:             pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "src.txt"},
			SourceBaseRevision: srcRev,
			Target:             pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "dst.txt"},
			TargetBaseRevision: dstRev,
		})
		if !errors.Is(err, wantDecline) {
			t.Fatalf("PublishMove err = %v, want %v", err, wantDecline)
		}
		if reviewCalls != 1 {
			t.Fatalf("reviewCalls = %d, want 1", reviewCalls)
		}
		if len(reviewed) != 2 {
			t.Fatalf("reviewed %d changes, want 2 (dst + src)", len(reviewed))
		}
		if h.docs.applied != 0 {
			t.Fatalf("open target was modified (%d applies) despite declined review", h.docs.applied)
		}
		if got := h.docs.docs["r1/dst.txt"].Text; got != "dst-orig\n" {
			t.Fatalf("draft text = %q, want %q", got, "dst-orig\n")
		}
		if got := snapshotPath(t, filepath.Join(h.dir, "dst.txt")).bytes; got != "dst-orig\n" {
			t.Fatalf("dst disk = %q, want %q", got, "dst-orig\n")
		}
		if got := snapshotPath(t, filepath.Join(h.dir, "src.txt")).bytes; got != "from-src\n" {
			t.Fatalf("src disk = %q, want %q", got, "from-src\n")
		}
	})

	t.Run("approved_asks_once_for_both_halves", func(t *testing.T) {
		h := newMoveHarness(t)
		srcRev := seedMoveKind(t, h.dir, "src.txt", "file", "from-src\n")
		testutil.FailErr(t, "write dst.txt", os.WriteFile(filepath.Join(h.dir, "dst.txt"), []byte("dst-orig\n"), 0o600))
		dstRev := h.openDoc("dst.txt", "dst-orig\n", false)

		reviewCalls := 0
		h.tc.Files.FileChangeAsks = func(context.Context, tools.FileChange) (bool, error) { return true, nil }
		h.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
			reviewCalls++
			if len(changes) != 2 {
				t.Fatalf("coupled review received %d changes, want 2", len(changes))
			}
			return nil
		}
		h.rebuildStore()

		_, err := h.store.PublishMove(t.Context(), pythondocuments.PublishMoveRequest{
			Source:             pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "src.txt"},
			SourceBaseRevision: srcRev,
			Target:             pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "dst.txt"},
			TargetBaseRevision: dstRev,
		})
		testutil.FailErr(t, "PublishMove approved", err)
		if reviewCalls != 1 {
			t.Fatalf("reviewCalls = %d, want 1 (should not re-ask after coupled approval)", reviewCalls)
		}
		if got := h.docs.docs["r1/dst.txt"].Text; got != "from-src\n" {
			t.Fatalf("draft text = %q, want %q", got, "from-src\n")
		}
		if got := snapshotPath(t, filepath.Join(h.dir, "dst.txt")).bytes; got != "from-src\n" {
			t.Fatalf("dst disk = %q, want %q", got, "from-src\n")
		}
		if snapshotPath(t, filepath.Join(h.dir, "src.txt")).exists {
			t.Fatal("src.txt still exists after approved move")
		}
	})
}
