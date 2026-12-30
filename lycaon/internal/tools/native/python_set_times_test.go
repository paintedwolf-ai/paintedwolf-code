package native

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythondocuments/documentstest"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
)

func TestPythonMutationDoorSetTimesPreconditionsAndTwoActors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "data.txt")
	if err := os.WriteFile(filePath, []byte("hello"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	baseTime := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(filePath, baseTime, baseTime); err != nil {
		testutil.FailErr(t, "os.Chtimes failed", err)
	}

	tc := tools.ToolContext{
		Source: tools.InvocationSource{
			ActiveRootID: "r1",
			Roots: []projectroot.RootRef{
				{ID: "r1", Label: "repo", Variable: "repo", Path: rootDir, IsPrimary: true},
			},
		},
	}
	roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: rootDir}}
	door := NewPythonMutationDoor(tc, roots)
	store := pythondocuments.NewHostDocumentStore(roots, nil, door)

	// 1. Write + explicit set_times succeeds and links set_times witness to the
	// time operation ID rather than the earlier write operation ID.
	ev := pythondocuments.NewEvidenceLog()
	overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: "write-and-time",
		Store:       store,
		Roots:       []pythondocuments.RootSpec{{ID: "r1", Label: "repo", GuestPath: filepath.ToSlash(rootDir), Default: true}},
		Evidence:    ev,
	})
	f, errno := overlay.Open(pythonruntime.WithParentOperationID(ctx, "op-write-1"), pythonruntime.OpenRequest{
		Path:  "data.txt",
		Flags: pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open write: %v", errno)
	}
	if _, errno := f.Write([]byte("updated")); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("write: %v", errno)
	}
	_ = f.Close()

	wantTime := time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)
	if errno := overlay.Utimens(pythonruntime.WithParentOperationID(ctx, "op-time-2"), "data.txt", wantTime.UnixNano(), wantTime.UnixNano(), true); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("utimens: %v", errno)
	}
	report, err := documentstest.Publish(ctx, overlay)
	if err != nil {
		t.Fatalf("Settle write+time: %v", err)
	}
	if len(report.Published) != 2 || report.Published[0].Operation != "write" || report.Published[1].Operation != "set_times" || report.Published[1].BytesWritten != 0 {
		t.Fatalf("unexpected published changes: %+v", report.Published)
	}
	pubs := ev.Publications()
	if len(pubs) != 2 || pubs[0].ParentOperationID != "op-write-1" || pubs[1].ParentOperationID != "op-time-2" {
		t.Fatalf("expected distinct parent op IDs (op-write-1, op-time-2), got %+v", pubs)
	}
	info, err := os.Stat(filePath)
	if err != nil || !info.ModTime().UTC().Equal(wantTime) {
		t.Fatalf("disk mtime = %v (err=%v), want %v", info.ModTime().UTC(), err, wantTime)
	}

	// 2. Two-actor concurrent metadata conflict (external mtime change with
	// unchanged bytes) preserves the winner and returns a RevisionConflict.
	actorA := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: "actor-a",
		Store:       store,
		Roots:       []pythondocuments.RootSpec{{ID: "r1", Label: "repo", GuestPath: filepath.ToSlash(rootDir), Default: true}},
	})
	actorATime := time.Date(2025, 7, 1, 0, 0, 0, 0, time.UTC)
	if errno := actorA.Utimens(ctx, "data.txt", experimentalsys.UTIME_OMIT, actorATime.UnixNano(), true); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("actorA utimens: %v", errno)
	}
	// Actor B changes mtime on disk with identical bytes before Actor A settles.
	winnerTime := time.Date(2025, 8, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(filePath, winnerTime, winnerTime); err != nil {
		testutil.FailErr(t, "os.Chtimes failed", err)
	}
	conflictReport, err := documentstest.Publish(ctx, actorA)
	if err == nil || len(conflictReport.Conflicts) == 0 {
		t.Fatalf("expected revision conflict on external mtime change, got report=%+v err=%v", conflictReport, err)
	}
	// Winner's mtime is preserved on disk.
	infoAfter, err := os.Stat(filePath)
	if err != nil || !infoAfter.ModTime().UTC().Equal(winnerTime) {
		t.Fatalf("winner mtime was clobbered: got %v, want %v", infoAfter.ModTime().UTC(), winnerTime)
	}
}

type stubSetTimesEditor struct {
	tools.EditorDocuments
	doc   tools.EditorDocumentText
	found bool
}

func (s *stubSetTimesEditor) OpenDocument(_ context.Context, _ string, _ sourcebranch.ID, _, _ string) (tools.EditorDocumentText, bool, error) {
	if !s.found {
		return tools.EditorDocumentText{}, false, nil
	}
	return s.doc, true, nil
}

func (s *stubSetTimesEditor) VisitUnsavedDocuments(_ context.Context, _ string, _ sourcebranch.ID, _, _ string, _ bool, fn func(tools.EditorDocumentState) error) error {
	if s.found && (s.doc.Dirty || s.doc.Diverged) {
		return fn(tools.EditorDocumentState{
			ID:       s.doc.ID,
			RootID:   s.doc.RootID,
			Path:     s.doc.Path,
			Revision: s.doc.Revision,
		})
	}
	return nil
}

func TestPythonMutationDoorSetTimesReplacedBackingFileAndEditorIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	initialTime := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)

	t.Run("unchanged bytes on replaced backing file conflicts", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		filePath := filepath.Join(dir, "doc.txt")
		testutil.FailErr(t, "write doc.txt", os.WriteFile(filePath, []byte("same-bytes\n"), 0o644))
		testutil.FailErr(t, "chtimes initial", os.Chtimes(filePath, initialTime, initialTime))

		tc := tools.ToolContext{
			Source: tools.InvocationSource{
				ActiveRootID: "r1",
				Roots:        []projectroot.RootRef{{ID: "r1", Label: "app", Path: dir}},
			},
		}
		roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
		door := NewPythonMutationDoor(tc, roots)
		store := pythondocuments.NewHostDocumentStore(roots, nil, door)
		adapter := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
			ExecutionID: "exec-replaced-backing",
			Store:       store,
			Roots:       []pythondocuments.RootSpec{{ID: "r1", Label: "app", GuestPath: filepath.ToSlash(dir), Default: true}},
		})
		f, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: filepath.ToSlash(filePath), Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Open: %s", errno)
		}
		_ = f.Close()

		tmpPath := filepath.Join(dir, "doc.txt.new")
		testutil.FailErr(t, "write replacement", os.WriteFile(tmpPath, []byte("same-bytes\n"), 0o644))
		testutil.FailErr(t, "chtimes replacement", os.Chtimes(tmpPath, initialTime, initialTime))
		testutil.FailErr(t, "rename replacement", os.Rename(tmpPath, filePath))

		wantTime := time.Date(2025, 4, 5, 6, 7, 8, 0, time.UTC)
		if errno := adapter.Utimens(ctx, filepath.ToSlash(filePath), wantTime.UnixNano(), wantTime.UnixNano(), true); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Utimens: %s", errno)
		}
		if _, err := documentstest.Publish(ctx, adapter); !errors.Is(err, pythondocuments.ErrRevisionConflict) {
			t.Fatalf("expected ErrRevisionConflict on replaced backing inode, got %v", err)
		}
	})

	t.Run("clean editor document and replacement editor ID with same revision conflict", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		filePath := filepath.Join(dir, "doc.txt")
		testutil.FailErr(t, "write doc.txt", os.WriteFile(filePath, []byte("same-bytes\n"), 0o644))
		testutil.FailErr(t, "chtimes initial", os.Chtimes(filePath, initialTime, initialTime))

		editor := &stubSetTimesEditor{
			found: true,
			doc: tools.EditorDocumentText{
				ID:       "doc-v1",
				RootID:   "r1",
				Path:     "doc.txt",
				Revision: 3,
				Text:     "same-bytes\n",
				Dirty:    false,
			},
		}
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{ProjectID: "proj-1"},
			Source: tools.InvocationSource{
				SourceWorkspaceKind: wire.SourceWorkspaceKindProject,
				ActiveRootID:        "r1",
				Roots:               []projectroot.RootRef{{ID: "r1", Label: "app", Path: dir}},
				EditorDocuments:     editor,
			},
		}
		roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
		door := NewPythonMutationDoor(tc, roots)
		target := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "doc.txt"}
		info, err := os.Stat(filePath)
		testutil.FailErr(t, "stat doc.txt", err)
		baseRev := pythondocuments.DocumentRevision{
			RootID:          "r1",
			DocumentID:      "doc-v1",
			Version:         3,
			ModTimeUnixNano: info.ModTime().UnixNano(),
			HasModTime:      true,
		}
		wantTime := time.Date(2025, 6, 7, 8, 9, 10, 0, time.UTC)

		if _, err := door.SetTimesPath(ctx, pythondocuments.PublishSetTimesRequest{
			Target:       target,
			BaseRevision: baseRev,
			Modify:       &wantTime,
		}); err != nil {
			t.Fatalf("clean editor SetTimesPath failed: %v", err)
		}

		editor.doc.ID = "doc-v2"
		wantTime2 := wantTime.Add(time.Hour)
		if _, err := door.SetTimesPath(ctx, pythondocuments.PublishSetTimesRequest{
			Target:       target,
			BaseRevision: baseRev,
			Modify:       &wantTime2,
		}); !errors.Is(err, pythondocuments.ErrRevisionConflict) {
			t.Fatalf("expected ErrRevisionConflict on replacement editor ID with same revision, got %v", err)
		}

		editor.doc.ID = "doc-v1"
		editor.doc.Dirty = true
		wantTime3 := wantTime.Add(2 * time.Hour)
		if _, err := door.SetTimesPath(ctx, pythondocuments.PublishSetTimesRequest{
			Target:       target,
			BaseRevision: baseRev,
			Modify:       &wantTime3,
		}); !errors.Is(err, pythondocuments.ErrRevisionConflict) {
			t.Fatalf("expected ErrRevisionConflict on dirty editor document, got %v", err)
		}
	})
}

func TestPythonDirectoryTimesAcrossChildPublications(t *testing.T) {
	for _, external := range []bool{false, true} {
		ctx := t.Context()
		root := t.TempDir()
		dir := filepath.Join(root, "dst")
		testutil.FailErr(t, "create existing directory", os.Mkdir(dir, 0o700))
		base, want := time.Unix(10, 0), time.Unix(20, 0)
		testutil.FailErr(t, "set directory base", os.Chtimes(dir, base, base))
		roots := []pythondocuments.HostRootConfig{{ID: "r", Dir: root}}
		tc := tools.ToolContext{Source: tools.InvocationSource{
			ActiveRootID: "r",
			Roots:        []projectroot.RootRef{{ID: "r", Label: "repo", Variable: "repo", Path: root, IsPrimary: true}},
		}}
		overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
			Store: pythondocuments.NewHostDocumentStore(roots, nil, NewPythonMutationDoor(tc, roots)),
			Roots: []pythondocuments.RootSpec{{ID: "r", Label: "repo", GuestPath: filepath.ToSlash(root), Default: true}},
		})
		for _, name := range []string{"dst/a", "dst/b"} {
			if errno := overlay.Mkdir(ctx, name, 0o700); errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("mkdir %s: %v", name, errno)
			}
		}
		if errno := overlay.Utimens(ctx, "dst", want.UnixNano(), want.UnixNano(), true); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("utimens: %v", errno)
		}
		if external {
			other := time.Unix(30, 0)
			testutil.FailErr(t, "external metadata change", os.Chtimes(dir, other, other))
		}
		report, err := documentstest.Publish(ctx, overlay)
		info, statErr := os.Stat(dir)
		testutil.FailErr(t, "stat directory", statErr)
		if external {
			if err == nil || len(report.Conflicts) != 1 || info.ModTime().Equal(want) {
				t.Fatalf("external change lost: %+v, %v", report, err)
			}
		} else if err != nil || len(report.Published) != 3 || !info.ModTime().Equal(want) {
			t.Fatalf("child publication conflict: %+v, %v", report, err)
		}
	}
}
