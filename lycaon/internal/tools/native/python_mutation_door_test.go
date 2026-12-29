package native

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/credentialstore/credentialstoretest"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
	"github.com/lycaon/lycaon/pkg/api"
)

type recordingPythonLedger struct {
	*fakeSourceLedger
	mu      sync.Mutex
	records []sourceledger.RecordInput
	// afterRecord runs once a landed mutation is recorded, before the door's next step.
	afterRecord func(sourceledger.RecordInput)
}

func (r *recordingPythonLedger) Record(_ context.Context, in sourceledger.RecordInput) error {
	r.mu.Lock()
	r.records = append(r.records, in)
	after := r.afterRecord
	r.mu.Unlock()
	if after != nil {
		after(in)
	}
	return nil
}

// editSourceWhenRecorded writes external bytes to source once landed is recorded, between a
// modified move's destination write and its source removal.
func editSourceWhenRecorded(ledger *recordingPythonLedger, landed, source string, external []byte) {
	ledger.afterRecord = func(in sourceledger.RecordInput) {
		if filepath.Base(in.Path) == filepath.Base(landed) {
			_ = os.WriteFile(source, external, 0o644)
		}
	}
}

func (r *recordingPythonLedger) Records() []sourceledger.RecordInput {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]sourceledger.RecordInput, len(r.records))
	copy(out, r.records)
	return out
}

func TestPythonMutationDoorAttributesSingleAgentHistoryEntry(t *testing.T) {
	dir := t.TempDir()
	origBytes := []byte("version = 1\n")
	testutil.FailErr(t, "seed config.toml", os.WriteFile(filepath.Join(dir, "config.toml"), origBytes, 0o644))

	recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
	tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
	tctx.Source.SourceLedger = recLedger
	tctx.Identity.SessionID = "sess-py-attr"
	tctx.Identity.Agent = "coordinator"
	tctx.Identity.ToolCallID = "call-py-attr-1"

	roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
	door := NewPythonMutationDoor(tctx, roots)
	store := pythondocuments.NewHostDocumentStore(roots, nil, door)
	overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: "exec-attr-1",
		Store:       store,
		Roots:       []pythondocuments.RootSpec{{ID: "r1", Label: "workspace", Default: true}},
	})

	ctx := context.Background()
	f, errno := overlay.Open(ctx, pythonruntime.OpenRequest{
		Path:  "config.toml",
		Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open config.toml: %v", errno)
	}
	updated := []byte("version = 2\n")
	if _, werr := f.Write(updated); werr != pythonruntime.ErrnoSuccess {
		t.Fatalf("write config.toml: %v", werr)
	}
	_ = f.Close()

	report, err := overlay.Settle(ctx, true)
	testutil.FailErr(t, "settle attributed python write", err)
	if len(report.Published) != 1 {
		t.Fatalf("expected 1 published change, got %+v", report.Published)
	}

	gotDisk, err := os.ReadFile(filepath.Join(dir, "config.toml"))
	testutil.FailErr(t, "read disk config.toml", err)
	if string(gotDisk) != string(updated) {
		t.Fatalf("disk bytes = %q, want %q", gotDisk, updated)
	}

	records := recLedger.Records()
	if len(records) != 1 {
		t.Fatalf("expected exactly 1 workspace history entry, got %d (%+v)", len(records), records)
	}
	rec := records[0]
	if rec.SessionID != "sess-py-attr" || rec.ToolCallID != "call-py-attr-1" {
		t.Fatalf("unexpected attribution identity: %+v", rec)
	}
	if rec.Op != api.SourceChangeOpWrite || rec.Origin != api.SourceChangeOriginAgent {
		t.Fatalf("unexpected attribution op/origin: op=%q origin=%q", rec.Op, rec.Origin)
	}
}

func TestPythonMutationDoorFolderRenameSequences(t *testing.T) {
	newEnv := func(t *testing.T, dir string) *pythondocuments.OverlayAdapter {
		t.Helper()
		recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
		tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
		tctx.Source.SourceLedger = recLedger
		roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
		door := NewPythonMutationDoor(tctx, roots)
		store := pythondocuments.NewHostDocumentStore(roots, nil, door)
		return pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
			ExecutionID: "exec-dir-rename",
			Store:       store,
			Roots:       []pythondocuments.RootSpec{{ID: "r1", Label: "workspace", Default: true}},
		})
	}
	readOverlayFile := func(t *testing.T, overlay *pythondocuments.OverlayAdapter, p string) string {
		t.Helper()
		f, errno := overlay.Open(context.Background(), pythonruntime.OpenRequest{
			Path:  p,
			Flags: pythonruntime.OpenRead,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open %s in overlay: %v", p, errno)
		}
		defer func() { _ = f.Close() }()
		buf := make([]byte, 4096)
		n, rerr := f.Read(buf)
		if rerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("read %s in overlay: %v", p, rerr)
		}
		return string(buf[:n])
	}
	assertMissingInOverlay := func(t *testing.T, overlay *pythondocuments.OverlayAdapter, p string) {
		t.Helper()
		ctx := context.Background()
		if _, stErr := overlay.Stat(ctx, p); stErr != pythonruntime.ErrnoENOENT {
			t.Fatalf("Stat(%s) in overlay = %v, want ENOENT", p, stErr)
		}
		if _, opErr := overlay.Open(ctx, pythonruntime.OpenRequest{Path: p, Flags: pythonruntime.OpenRead}); opErr != pythonruntime.ErrnoENOENT {
			t.Fatalf("Open(%s) in overlay = %v, want ENOENT", p, opErr)
		}
	}

	t.Run("rename_file_then_folder", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir old", os.MkdirAll(filepath.Join(dir, "old"), 0o755))
		testutil.FailErr(t, "seed old/a.txt", os.WriteFile(filepath.Join(dir, "old", "a.txt"), []byte("alpha"), 0o600))
		testutil.FailErr(t, "seed old/stay.txt", os.WriteFile(filepath.Join(dir, "old", "stay.txt"), []byte("stay"), 0o600))

		overlay := newEnv(t, dir)
		ctx := context.Background()
		if errno := overlay.Rename(ctx, "old/a.txt", "old/b.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename old/a.txt -> old/b.txt: %v", errno)
		}
		if errno := overlay.Rename(ctx, "old", "new"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename old -> new: %v", errno)
		}

		// Overlay view check.
		if got := readOverlayFile(t, overlay, "new/b.txt"); got != "alpha" {
			t.Fatalf("overlay new/b.txt = %q, want %q", got, "alpha")
		}
		if got := readOverlayFile(t, overlay, "new/stay.txt"); got != "stay" {
			t.Fatalf("overlay new/stay.txt = %q, want %q", got, "stay")
		}
		assertMissingInOverlay(t, overlay, "old/a.txt")
		assertMissingInOverlay(t, overlay, "old/b.txt")
		assertMissingInOverlay(t, overlay, "old/stay.txt")
		assertMissingInOverlay(t, overlay, "new/a.txt")

		// Disk check after Settle.
		_, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle rename_file_then_folder", err)
		gotB, err := os.ReadFile(filepath.Join(dir, "new", "b.txt"))
		testutil.FailErr(t, "read disk new/b.txt", err)
		if string(gotB) != "alpha" {
			t.Fatalf("disk new/b.txt = %q, want %q", string(gotB), "alpha")
		}
		gotStay, err := os.ReadFile(filepath.Join(dir, "new", "stay.txt"))
		testutil.FailErr(t, "read disk new/stay.txt", err)
		if string(gotStay) != "stay" {
			t.Fatalf("disk new/stay.txt = %q, want %q", string(gotStay), "stay")
		}
		if _, err := os.Stat(filepath.Join(dir, "new", "a.txt")); !os.IsNotExist(err) {
			t.Fatalf("disk new/a.txt still exists: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "old")); !os.IsNotExist(err) {
			t.Fatalf("disk old still exists: %v", err)
		}
	})

	t.Run("rename_subfolder_then_parent", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir old/sub1", os.MkdirAll(filepath.Join(dir, "old", "sub1"), 0o755))
		testutil.FailErr(t, "seed old/sub1/f.txt", os.WriteFile(filepath.Join(dir, "old", "sub1", "f.txt"), []byte("nested"), 0o600))

		overlay := newEnv(t, dir)
		ctx := context.Background()
		if errno := overlay.Rename(ctx, "old/sub1", "old/sub2"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename old/sub1 -> old/sub2: %v", errno)
		}
		if errno := overlay.Rename(ctx, "old", "new"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename old -> new: %v", errno)
		}

		if got := readOverlayFile(t, overlay, "new/sub2/f.txt"); got != "nested" {
			t.Fatalf("overlay new/sub2/f.txt = %q, want %q", got, "nested")
		}
		assertMissingInOverlay(t, overlay, "old/sub1/f.txt")
		assertMissingInOverlay(t, overlay, "new/sub1/f.txt")

		_, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle rename_subfolder_then_parent", err)
		got, err := os.ReadFile(filepath.Join(dir, "new", "sub2", "f.txt"))
		testutil.FailErr(t, "read disk new/sub2/f.txt", err)
		if string(got) != "nested" {
			t.Fatalf("disk new/sub2/f.txt = %q, want %q", string(got), "nested")
		}
		if _, err := os.Stat(filepath.Join(dir, "new", "sub1")); !os.IsNotExist(err) {
			t.Fatalf("disk new/sub1 still exists: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "old")); !os.IsNotExist(err) {
			t.Fatalf("disk old still exists: %v", err)
		}
	})

	t.Run("delete_file_then_rename_folder", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir old", os.MkdirAll(filepath.Join(dir, "old"), 0o755))
		testutil.FailErr(t, "seed old/drop.txt", os.WriteFile(filepath.Join(dir, "old", "drop.txt"), []byte("bye"), 0o600))
		testutil.FailErr(t, "seed old/keep.txt", os.WriteFile(filepath.Join(dir, "old", "keep.txt"), []byte("keep"), 0o600))

		overlay := newEnv(t, dir)
		ctx := context.Background()
		if errno := overlay.Unlink(ctx, "old/drop.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("unlink old/drop.txt: %v", errno)
		}
		if errno := overlay.Rename(ctx, "old", "new"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename old -> new: %v", errno)
		}

		if got := readOverlayFile(t, overlay, "new/keep.txt"); got != "keep" {
			t.Fatalf("overlay new/keep.txt = %q, want %q", got, "keep")
		}
		assertMissingInOverlay(t, overlay, "new/drop.txt")
		assertMissingInOverlay(t, overlay, "old/keep.txt")

		_, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle delete_file_then_rename_folder", err)
		if _, err := os.Stat(filepath.Join(dir, "new", "drop.txt")); !os.IsNotExist(err) {
			t.Fatalf("disk new/drop.txt still exists: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(dir, "new", "keep.txt"))
		testutil.FailErr(t, "read disk new/keep.txt", err)
		if string(got) != "keep" {
			t.Fatalf("disk new/keep.txt = %q, want %q", string(got), "keep")
		}
	})

	t.Run("edit_file_then_rename_folder", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir old", os.MkdirAll(filepath.Join(dir, "old"), 0o755))
		testutil.FailErr(t, "seed old/edit.txt", os.WriteFile(filepath.Join(dir, "old", "edit.txt"), []byte("before"), 0o600))

		overlay := newEnv(t, dir)
		ctx := context.Background()
		f, errno := overlay.Open(ctx, pythonruntime.OpenRequest{
			Path:  "old/edit.txt",
			Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open old/edit.txt: %v", errno)
		}
		if _, werr := f.Write([]byte("after")); werr != pythonruntime.ErrnoSuccess {
			t.Fatalf("write old/edit.txt: %v", werr)
		}
		_ = f.Close()
		if errno := overlay.Rename(ctx, "old", "new"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename old -> new: %v", errno)
		}

		if got := readOverlayFile(t, overlay, "new/edit.txt"); got != "after" {
			t.Fatalf("overlay new/edit.txt = %q, want %q", got, "after")
		}
		assertMissingInOverlay(t, overlay, "old/edit.txt")

		_, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle edit_file_then_rename_folder", err)
		got, err := os.ReadFile(filepath.Join(dir, "new", "edit.txt"))
		testutil.FailErr(t, "read disk new/edit.txt", err)
		if string(got) != "after" {
			t.Fatalf("disk new/edit.txt = %q, want %q", string(got), "after")
		}
	})

	t.Run("rename_folder_twice", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir old", os.MkdirAll(filepath.Join(dir, "old"), 0o755))
		testutil.FailErr(t, "seed old/item.txt", os.WriteFile(filepath.Join(dir, "old", "item.txt"), []byte("twice"), 0o600))

		overlay := newEnv(t, dir)
		ctx := context.Background()
		if errno := overlay.Rename(ctx, "old", "mid"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename old -> mid: %v", errno)
		}
		if errno := overlay.Rename(ctx, "mid", "final"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename mid -> final: %v", errno)
		}

		if got := readOverlayFile(t, overlay, "final/item.txt"); got != "twice" {
			t.Fatalf("overlay final/item.txt = %q, want %q", got, "twice")
		}
		assertMissingInOverlay(t, overlay, "old/item.txt")
		assertMissingInOverlay(t, overlay, "mid/item.txt")

		_, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle rename_folder_twice", err)
		got, err := os.ReadFile(filepath.Join(dir, "final", "item.txt"))
		testutil.FailErr(t, "read disk final/item.txt", err)
		if string(got) != "twice" {
			t.Fatalf("disk final/item.txt = %q, want %q", string(got), "twice")
		}
		if _, err := os.Stat(filepath.Join(dir, "old")); !os.IsNotExist(err) {
			t.Fatalf("disk old still exists: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "mid")); !os.IsNotExist(err) {
			t.Fatalf("disk mid still exists: %v", err)
		}
	})
}

func TestPythonMutationDoorModifiedBytesRenameConcurrentSourceEdit(t *testing.T) {
	t.Run("concurrent source edit before rename fails with RevisionConflict without touching destination", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "seed src.txt", os.WriteFile(filepath.Join(dir, "src.txt"), []byte("original\n"), 0o644))

		recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
		tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
		tctx.Source.SourceLedger = recLedger

		roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
		door := NewPythonMutationDoor(tctx, roots)
		store := pythondocuments.NewHostDocumentStore(roots, nil, door)
		overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
			ExecutionID: "exec-rename-pre-conflict",
			Store:       store,
			Roots:       []pythondocuments.RootSpec{{ID: "r1", Label: "workspace", Default: true}},
		})

		ctx := context.Background()
		f, errno := overlay.Open(ctx, pythonruntime.OpenRequest{
			Path:  "src.txt",
			Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open src.txt: %v", errno)
		}
		_, _ = f.Write([]byte("modified-in-guest\n"))
		_ = f.Close()
		if rerr := overlay.Rename(ctx, "src.txt", "dst.txt"); rerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("overlay rename: %v", rerr)
		}

		// Simulate concurrent external edit to src.txt before settlement.
		externalBytes := []byte("concurrent-external-edit\n")
		testutil.FailErr(t, "concurrent edit src.txt", os.WriteFile(filepath.Join(dir, "src.txt"), externalBytes, 0o644))

		report, err := overlay.Settle(ctx, true)
		if err == nil {
			t.Fatal("expected settlement conflict error on concurrent source edit")
		}
		if len(report.Published) != 0 {
			t.Fatalf("expected 0 published changes when source is stale, got %+v", report.Published)
		}
		if len(report.Conflicts) != 1 || report.Conflicts[0].Target.RelPath != "src.txt" {
			t.Fatalf("expected 1 conflict on src.txt, got %+v", report.Conflicts)
		}

		// The failed move leaves the destination absent and preserves the source edit.
		if _, statErr := os.Stat(filepath.Join(dir, "dst.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("dst.txt must not exist on disk after pre-write source conflict, statErr=%v", statErr)
		}
		gotSrc, err := os.ReadFile(filepath.Join(dir, "src.txt"))
		testutil.FailErr(t, "read src.txt", err)
		if string(gotSrc) != string(externalBytes) {
			t.Fatalf("src.txt = %q, want %q", gotSrc, externalBytes)
		}
	})

	t.Run("concurrent source edit between destination write and source removal reports committed destination alongside partial failure", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "seed src.txt", os.WriteFile(filepath.Join(dir, "src.txt"), []byte("original\n"), 0o644))

		recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
		tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
		tctx.Source.SourceLedger = recLedger

		roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
		door := NewPythonMutationDoor(tctx, roots)
		externalBytes := []byte("mid-rename-external-edit\n")
		editSourceWhenRecorded(recLedger, "dst.txt", filepath.Join(dir, "src.txt"), externalBytes)

		store := pythondocuments.NewHostDocumentStore(roots, nil, door)
		overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
			ExecutionID: "exec-rename-mid-conflict",
			Store:       store,
			Roots:       []pythondocuments.RootSpec{{ID: "r1", Label: "workspace", Default: true}},
		})

		ctx := context.Background()
		f, errno := overlay.Open(ctx, pythonruntime.OpenRequest{
			Path:  "src.txt",
			Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open src.txt: %v", errno)
		}
		guestBytes := []byte("modified-in-guest\n")
		_, _ = f.Write(guestBytes)
		_ = f.Close()
		if rerr := overlay.Rename(ctx, "src.txt", "dst.txt"); rerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("overlay rename: %v", rerr)
		}

		report, err := overlay.Settle(ctx, true)
		if err == nil {
			t.Fatal("expected partial failure error when source changes mid-rename")
		}
		if report.PartialFailure == nil {
			t.Fatal("expected report.PartialFailure != nil")
		}
		if len(report.Conflicts) != 1 || report.Conflicts[0].Target.RelPath != "src.txt" {
			t.Fatalf("expected 1 conflict on src.txt, got %+v", report.Conflicts)
		}
		if len(report.Published) != 1 || report.Published[0].Target.RelPath != "dst.txt" {
			t.Fatalf("expected committed destination dst.txt to be preserved in report.Published, got %+v", report.Published)
		}

		// Actual files on disk must agree with reported committed effects:
		// dst.txt has guestBytes (reported in Published), src.txt still exists with externalBytes (reported in Conflicts).
		gotDst, err := os.ReadFile(filepath.Join(dir, "dst.txt"))
		testutil.FailErr(t, "read dst.txt", err)
		if string(gotDst) != string(guestBytes) {
			t.Fatalf("dst.txt = %q, want %q", gotDst, guestBytes)
		}
		gotSrc, err := os.ReadFile(filepath.Join(dir, "src.txt"))
		testutil.FailErr(t, "read src.txt", err)
		if string(gotSrc) != string(externalBytes) {
			t.Fatalf("src.txt = %q, want %q", gotSrc, externalBytes)
		}
	})
}

func newPythonEditCaptureHarness(t *testing.T) (string, tools.ToolContext, *tools.ToolInvocationOut, *recordingPythonLedger, *pythondocuments.OverlayAdapter) {
	t.Helper()
	dir := t.TempDir()
	recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
	out := &tools.ToolInvocationOut{}
	tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
	tctx.Source.SourceLedger = recLedger
	tctx.Effects.Out = out
	roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
	door := NewPythonMutationDoor(tctx, roots)
	store := pythondocuments.NewHostDocumentStore(roots, nil, door)
	overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: "exec-file-edits",
		Store:       store,
		Roots:       []pythondocuments.RootSpec{{ID: "r1", Label: "workspace", Default: true}},
	})
	return dir, tctx, out, recLedger, overlay
}

func writeOverlayFile(t *testing.T, ctx context.Context, overlay *pythondocuments.OverlayAdapter, relPath string, data []byte) {
	t.Helper()
	f, errno := overlay.Open(ctx, pythonruntime.OpenRequest{
		Path:  relPath,
		Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open %s: %v", relPath, errno)
	}
	if _, werr := f.Write(data); werr != pythonruntime.ErrnoSuccess {
		t.Fatalf("write %s: %v", relPath, werr)
	}
	_ = f.Close()
}

func TestPythonMutationDoorFileEditCapture(t *testing.T) {
	ctx := context.Background()

	t.Run("text edit, create, delete, and binary PDF", func(t *testing.T) {
		dir, _, out, _, overlay := newPythonEditCaptureHarness(t)
		testutil.FailErr(t, "seed edit.txt", os.WriteFile(filepath.Join(dir, "edit.txt"), []byte("before\n"), 0o644))
		testutil.FailErr(t, "seed remove.txt", os.WriteFile(filepath.Join(dir, "remove.txt"), []byte("gone\n"), 0o644))
		testutil.FailErr(t, "seed bin.dat", os.WriteFile(filepath.Join(dir, "bin.dat"), []byte{0x00, 0x01, 0x02}, 0o644))

		writeOverlayFile(t, ctx, overlay, "edit.txt", []byte("after\n"))
		writeOverlayFile(t, ctx, overlay, "created.txt", []byte("hello\n"))
		writeOverlayFile(t, ctx, overlay, "report.pdf", []byte("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n\x00binary\n%%EOF\n"))
		if errno := overlay.Unlink(ctx, "remove.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("unlink remove.txt: %v", errno)
		}
		if errno := overlay.Unlink(ctx, "bin.dat"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("unlink bin.dat: %v", errno)
		}
		if errno := overlay.Mkdir(ctx, "subdir", 0o755); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("mkdir subdir: %v", errno)
		}

		// Overlay writes alone must not record edits before settlement lands.
		if len(out.FileEdits) != 0 {
			t.Fatalf("recorded edits before settlement: %+v", out.FileEdits)
		}

		report, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle", err)
		if len(report.Published) != 6 {
			t.Fatalf("published = %d, want 6 (%+v)", len(report.Published), report.Published)
		}

		byPath := make(map[string]api.FileEditSnapshot, len(out.FileEdits))
		for _, edit := range out.FileEdits {
			byPath[edit.Path] = edit
		}
		if len(out.FileEdits) != 3 {
			t.Fatalf("file edits = %+v, want 3 text edits (no PDF, binary delete, or dir)", out.FileEdits)
		}
		if edit := byPath["edit.txt"]; edit.RootID != "r1" || edit.Before == nil || *edit.Before != "before\n" || edit.After != "after\n" || edit.Deleted {
			t.Fatalf("edit.txt snapshot = %+v", edit)
		}
		if edit := byPath["created.txt"]; edit.RootID != "r1" || edit.Before != nil || edit.After != "hello\n" || edit.Deleted {
			t.Fatalf("created.txt snapshot = %+v", edit)
		}
		if edit := byPath["remove.txt"]; edit.RootID != "r1" || edit.Before == nil || *edit.Before != "gone\n" || edit.After != "" || !edit.Deleted {
			t.Fatalf("remove.txt snapshot = %+v", edit)
		}
	})

	t.Run("discarded overlay records no edits", func(t *testing.T) {
		dir, _, out, _, overlay := newPythonEditCaptureHarness(t)
		testutil.FailErr(t, "seed a.txt", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("orig\n"), 0o644))
		writeOverlayFile(t, ctx, overlay, "a.txt", []byte("discarded\n"))

		report, err := overlay.Settle(ctx, false)
		testutil.FailErr(t, "discard settle", err)
		if len(report.Discarded) != 1 || len(out.FileEdits) != 0 {
			t.Fatalf("discarded=%+v fileEdits=%+v, want 1 discarded and 0 edits", report.Discarded, out.FileEdits)
		}
	})

	t.Run("disk conflict records no edits", func(t *testing.T) {
		dir, _, out, _, overlay := newPythonEditCaptureHarness(t)
		testutil.FailErr(t, "seed a.txt", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("orig\n"), 0o644))
		writeOverlayFile(t, ctx, overlay, "a.txt", []byte("guest\n"))
		testutil.FailErr(t, "external edit", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("external\n"), 0o644))

		if _, err := overlay.Settle(ctx, true); err == nil {
			t.Fatal("expected conflict error")
		}
		if len(out.FileEdits) != 0 {
			t.Fatalf("recorded edits on conflict: %+v", out.FileEdits)
		}
	})
}

func TestPythonMutationDoorMovesAndSecretBounds(t *testing.T) {
	ctx := context.Background()

	t.Run("pure rename records no text edit", func(t *testing.T) {
		dir, _, out, _, overlay := newPythonEditCaptureHarness(t)
		testutil.FailErr(t, "seed src.txt", os.WriteFile(filepath.Join(dir, "src.txt"), []byte("same\n"), 0o644))
		if errno := overlay.Rename(ctx, "src.txt", "dst.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename: %v", errno)
		}

		report, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle rename", err)
		if len(report.Published) != 1 || len(out.FileEdits) != 0 {
			t.Fatalf("published=%+v fileEdits=%+v, want 1 published and 0 edits", report.Published, out.FileEdits)
		}
	})

	t.Run("move with changed content records destination then source deletion", func(t *testing.T) {
		dir, _, out, _, overlay := newPythonEditCaptureHarness(t)
		testutil.FailErr(t, "seed src.txt", os.WriteFile(filepath.Join(dir, "src.txt"), []byte("old\n"), 0o644))
		writeOverlayFile(t, ctx, overlay, "src.txt", []byte("new\n"))
		if errno := overlay.Rename(ctx, "src.txt", "dst.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename: %v", errno)
		}

		_, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle modified move", err)
		if len(out.FileEdits) != 2 {
			t.Fatalf("file edits = %+v, want 2 (destination then source delete)", out.FileEdits)
		}
		if dst := out.FileEdits[0]; dst.RootID != "r1" || dst.Path != "dst.txt" || dst.Before != nil || dst.After != "new\n" || dst.Deleted {
			t.Fatalf("destination edit = %+v", dst)
		}
		if src := out.FileEdits[1]; src.RootID != "r1" || src.Path != "src.txt" || src.Before == nil || *src.Before != "old\n" || src.After != "" || !src.Deleted {
			t.Fatalf("source deletion edit = %+v", src)
		}
	})

	t.Run("partial move records only landed destination when source removal fails", func(t *testing.T) {
		dir, _, out, ledger, overlay := newPythonEditCaptureHarness(t)
		testutil.FailErr(t, "seed src.txt", os.WriteFile(filepath.Join(dir, "src.txt"), []byte("old\n"), 0o644))
		editSourceWhenRecorded(ledger, "dst.txt", filepath.Join(dir, "src.txt"), []byte("concurrent\n"))
		writeOverlayFile(t, ctx, overlay, "src.txt", []byte("new\n"))
		if errno := overlay.Rename(ctx, "src.txt", "dst.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename: %v", errno)
		}

		if _, err := overlay.Settle(ctx, true); err == nil {
			t.Fatal("expected partial move error")
		}
		if len(out.FileEdits) != 1 {
			t.Fatalf("file edits = %+v, want only landed destination", out.FileEdits)
		}
		if dst := out.FileEdits[0]; dst.RootID != "r1" || dst.Path != "dst.txt" || dst.Before != nil || dst.After != "new\n" || dst.Deleted {
			t.Fatalf("destination edit = %+v", dst)
		}
	})

	t.Run("secret references and edit bounds apply", func(t *testing.T) {
		dir := t.TempDir()
		database := testdbfixture.Open(t, "py-secrets.db")
		testdbseed.InsertSession(t, database, "sess-py-sec", testdbseed.DefaultProjectID)
		values := credentialstoretest.Open(t, credentialstore.Slot{
			Path:      filepath.Join(t.TempDir(), credentialstore.VaultBasename),
			Namespace: credentialstore.NamespaceManagedSecrets,
			Context:   "python file edit secret test",
		}, func(id string) bool { _, err := uuid.Parse(id); return err == nil })
		service := secretcap.NewWithStore(database, values, nil)
		meta, err := service.Generate(ctx, secretcap.GenerateRequest{
			ProjectID:   testdbseed.DefaultProjectID,
			SessionID:   "sess-py-sec",
			OperationID: "gen-py-sec",
			Name:        "py token",
			Purpose:     "file edit echo test",
			Scope:       secretcap.ScopeProject,
		})
		testutil.FailErr(t, "generate secret", err)
		resolution, err := service.Resolve(ctx, map[string]any{"code": meta.Reference}, secretcap.ResolveContext{
			ProjectID:     testdbseed.DefaultProjectID,
			ChatSessionID: "sess-py-sec",
			SessionID:     "sess-py-sec",
			ToolName:      "python",
			ToolCallID:    "call-py-sec",
		})
		testutil.FailErr(t, "resolve secret", err)
		resolvedVal, _ := resolution.Arguments["code"].(string)
		if resolvedVal == "" || resolvedVal == meta.Reference {
			t.Fatalf("expected resolved secret value, got %q", resolvedVal)
		}

		recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
		out := &tools.ToolInvocationOut{}
		tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
		tctx.Source.SourceLedger = recLedger
		tctx.Effects.Out = out
		tctx.Effects.Secrets = resolution
		roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
		door := NewPythonMutationDoor(tctx, roots)

		for i := range api.MaxFileEdits + 2 {
			name := fmt.Sprintf("f%03d.txt", i)
			body := []byte("token=" + resolvedVal + "\n")
			_, err := door.ApplyFile(ctx, pythondocuments.PublishWriteRequest{
				Target:       pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: name},
				BaseRevision: pythondocuments.DocumentRevision{RootID: "r1", Absent: true},
				Bytes:        body,
				Create:       true,
			})
			testutil.FailErr(t, "apply "+name, err)
		}
		if len(out.FileEdits) != api.MaxFileEdits {
			t.Fatalf("held edits = %d, want %d", len(out.FileEdits), api.MaxFileEdits)
		}
		if out.FileEditsOmitted != 2 {
			t.Fatalf("omitted = %d, want 2", out.FileEditsOmitted)
		}
		if want := "token=" + meta.Reference + "\n"; out.FileEdits[0].After != want {
			t.Fatalf("after = %q, want %q", out.FileEdits[0].After, want)
		}
	})
}

func TestPythonMutationDoorPreimageCreationSemantics(t *testing.T) {
	ctx := context.Background()

	projectPreviews := func(edits []api.FileEditSnapshot) []api.FileEditPreview {
		projected := messageview.TranscriptMessage(api.Message{
			ID:   "msg-py",
			Role: api.MessageRoleTool,
			ToolResult: &api.ToolResult{
				ToolCallID: "call-py",
				Tool:       "python",
				FileEdits:  edits,
			},
		})
		return projected.ToolResult.FileEditPreviews
	}

	t.Run("existing binary overwritten with text records no text edit but still lands", func(t *testing.T) {
		dir, _, out, _, overlay := newPythonEditCaptureHarness(t)
		testutil.FailErr(t, "seed blob.bin", os.WriteFile(filepath.Join(dir, "blob.bin"), []byte{0x00, 0x01, 0xff, 0x02}, 0o644))
		writeOverlayFile(t, ctx, overlay, "blob.bin", []byte("now plain text\n"))

		report, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle binary-to-text", err)
		if len(report.Published) != 1 || report.Published[0].CommittedRevision == "" {
			t.Fatalf("published = %+v, want 1 landed change", report.Published)
		}
		if len(out.FileEdits) != 0 {
			t.Fatalf("file edits = %+v, want none for binary-to-text overwrite", out.FileEdits)
		}
	})

	t.Run("existing oversized file overwritten with text records no text edit but still lands", func(t *testing.T) {
		dir, _, out, _, overlay := newPythonEditCaptureHarness(t)
		oversized := bytes.Repeat([]byte("a"), readcaps.MaxMutationBytes+1)
		testutil.FailErr(t, "seed huge.txt", os.WriteFile(filepath.Join(dir, "huge.txt"), oversized, 0o644))
		writeOverlayFile(t, ctx, overlay, "huge.txt", []byte("small replacement\n"))

		report, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle oversized-to-text", err)
		if len(report.Published) != 1 || report.Published[0].CommittedRevision == "" {
			t.Fatalf("published = %+v, want 1 landed change", report.Published)
		}
		if len(out.FileEdits) != 0 {
			t.Fatalf("file edits = %+v, want none when existing preimage is unavailable", out.FileEdits)
		}
	})

	t.Run("existing empty file overwritten with text preserves non-nil empty Before and Created=false", func(t *testing.T) {
		dir, _, out, _, overlay := newPythonEditCaptureHarness(t)
		testutil.FailErr(t, "seed empty.txt", os.WriteFile(filepath.Join(dir, "empty.txt"), []byte{}, 0o644))
		writeOverlayFile(t, ctx, overlay, "empty.txt", []byte("filled\n"))

		report, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle empty-to-text", err)
		if len(report.Published) != 1 {
			t.Fatalf("published = %+v, want 1", report.Published)
		}
		if len(out.FileEdits) != 1 {
			t.Fatalf("file edits = %+v, want 1", out.FileEdits)
		}
		edit := out.FileEdits[0]
		if edit.Before == nil || *edit.Before != "" || edit.After != "filled\n" || edit.Deleted {
			t.Fatalf("edit = %+v, want non-nil empty Before", edit)
		}
		previews := projectPreviews(out.FileEdits)
		if len(previews) != 1 || previews[0].Created || previews[0].Deleted {
			t.Fatalf("previews = %+v, want Created=false Deleted=false", previews)
		}
	})

	t.Run("real creation emits nil Before and Created=true", func(t *testing.T) {
		_, _, out, _, overlay := newPythonEditCaptureHarness(t)
		writeOverlayFile(t, ctx, overlay, "new.txt", []byte("brand new\n"))

		report, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle create", err)
		if len(report.Published) != 1 {
			t.Fatalf("published = %+v, want 1", report.Published)
		}
		if len(out.FileEdits) != 1 {
			t.Fatalf("file edits = %+v, want 1", out.FileEdits)
		}
		if edit := out.FileEdits[0]; edit.Before != nil || edit.After != "brand new\n" || edit.Deleted {
			t.Fatalf("edit = %+v, want nil Before", edit)
		}
		previews := projectPreviews(out.FileEdits)
		if len(previews) != 1 || !previews[0].Created || previews[0].Deleted {
			t.Fatalf("previews = %+v, want Created=true Deleted=false", previews)
		}
	})
}
