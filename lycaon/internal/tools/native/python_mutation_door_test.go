package native

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/credentialstore/credentialstoretest"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythondocuments/documentstest"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
	"github.com/lycaon/lycaon/pkg/api"
)

type recordingPythonLedger struct {
	*nativefixture.SourceLedger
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

	recLedger := &recordingPythonLedger{SourceLedger: &nativefixture.SourceLedger{}}
	tctx := nativefixture.LedgerContext(dir, recLedger.SourceLedger)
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

	report, err := documentstest.Publish(ctx, overlay)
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

func TestPythonMutationDoorModifiedBytesRenameConcurrentSourceEdit(t *testing.T) {
	t.Run("concurrent source edit before rename fails with RevisionConflict without touching destination", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "seed src.txt", os.WriteFile(filepath.Join(dir, "src.txt"), []byte("original\n"), 0o644))

		recLedger := &recordingPythonLedger{SourceLedger: &nativefixture.SourceLedger{}}
		tctx := nativefixture.LedgerContext(dir, recLedger.SourceLedger)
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

		report, err := documentstest.Publish(ctx, overlay)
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

		recLedger := &recordingPythonLedger{SourceLedger: &nativefixture.SourceLedger{}}
		tctx := nativefixture.LedgerContext(dir, recLedger.SourceLedger)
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

		report, err := documentstest.Publish(ctx, overlay)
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
	recLedger := &recordingPythonLedger{SourceLedger: &nativefixture.SourceLedger{}}
	out := &tools.ToolInvocationOut{}
	tctx := nativefixture.LedgerContext(dir, recLedger.SourceLedger)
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

		report, err := documentstest.Publish(ctx, overlay)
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

		report := overlay.Discard()
		if len(report.Discarded) != 1 || len(out.FileEdits) != 0 || out.FilesChanged() {
			t.Fatalf("discarded=%+v fileEdits=%+v, want 1 discarded and 0 edits", report.Discarded, out.FileEdits)
		}
	})

	t.Run("disk conflict records no edits", func(t *testing.T) {
		dir, _, out, _, overlay := newPythonEditCaptureHarness(t)
		testutil.FailErr(t, "seed a.txt", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("orig\n"), 0o644))
		writeOverlayFile(t, ctx, overlay, "a.txt", []byte("guest\n"))
		testutil.FailErr(t, "external edit", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("external\n"), 0o644))

		if _, err := documentstest.Publish(ctx, overlay); err == nil {
			t.Fatal("expected conflict error")
		}
		if len(out.FileEdits) != 0 || out.FilesChanged() {
			t.Fatalf("recorded edits %+v, changed %t on conflict", out.FileEdits, out.FilesChanged())
		}
	})
}

// A change without a text edit to show is still a change the call made.
func TestPythonMutationDoorStatesEveryChange(t *testing.T) {
	ctx := t.Context()
	seed := func(t *testing.T, dir, name string, data []byte) {
		testutil.FailErr(t, "seed "+name, os.WriteFile(filepath.Join(dir, name), data, 0o644))
	}
	succeed := func(t *testing.T, step string, errno pythonruntime.Errno) {
		t.Helper()
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("%s: %v", step, errno)
		}
	}
	for name, tc := range map[string]struct {
		before func(t *testing.T, dir string)
		change func(t *testing.T, overlay *pythondocuments.OverlayAdapter)
	}{
		"new binary file": {change: func(t *testing.T, overlay *pythondocuments.OverlayAdapter) {
			writeOverlayFile(t, ctx, overlay, "data.bin", []byte{0, 1, 2})
		}},
		"binary file removed": {
			before: func(t *testing.T, dir string) { seed(t, dir, "data.bin", []byte{0, 1, 2}) },
			change: func(t *testing.T, overlay *pythondocuments.OverlayAdapter) {
				succeed(t, "unlink", overlay.Unlink(ctx, "data.bin"))
			},
		},
		"new folder": {change: func(t *testing.T, overlay *pythondocuments.OverlayAdapter) {
			succeed(t, "mkdir", overlay.Mkdir(ctx, "fresh", 0o755))
		}},
		"move": {
			before: func(t *testing.T, dir string) { seed(t, dir, "notes.txt", []byte("alpha\n")) },
			change: func(t *testing.T, overlay *pythondocuments.OverlayAdapter) {
				succeed(t, "rename", overlay.Rename(ctx, "notes.txt", "moved.txt"))
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir, _, out, _, overlay := newPythonEditCaptureHarness(t)
			if tc.before != nil {
				tc.before(t, dir)
			}
			tc.change(t, overlay)
			if out.FilesChanged() {
				t.Fatal("a change counts before it reached the disk")
			}
			_, err := documentstest.Publish(ctx, overlay)
			testutil.FailErr(t, "settle", err)
			if len(out.FileEdits) != 0 || !out.FilesChanged() {
				t.Fatalf("recorded edits %+v, changed %t; want a change without an edit", out.FileEdits, out.FilesChanged())
			}
		})
	}
}

func TestPythonMutationDoorMovesAndSecretBounds(t *testing.T) {
	ctx := context.Background()

	t.Run("pure rename records no text edit", func(t *testing.T) {
		dir, _, out, _, overlay := newPythonEditCaptureHarness(t)
		testutil.FailErr(t, "seed src.txt", os.WriteFile(filepath.Join(dir, "src.txt"), []byte("same\n"), 0o644))
		if errno := overlay.Rename(ctx, "src.txt", "dst.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename: %v", errno)
		}

		report, err := documentstest.Publish(ctx, overlay)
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

		_, err := documentstest.Publish(ctx, overlay)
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

		if _, err := documentstest.Publish(ctx, overlay); err == nil {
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

		recLedger := &recordingPythonLedger{SourceLedger: &nativefixture.SourceLedger{}}
		out := &tools.ToolInvocationOut{}
		tctx := nativefixture.LedgerContext(dir, recLedger.SourceLedger)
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
		if out.OmittedEdits.Count != 2 {
			t.Fatalf("omitted = %d, want 2", out.OmittedEdits.Count)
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

		report, err := documentstest.Publish(ctx, overlay)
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

		report, err := documentstest.Publish(ctx, overlay)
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

		report, err := documentstest.Publish(ctx, overlay)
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

		report, err := documentstest.Publish(ctx, overlay)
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

type memoryOperations map[string]pythondocuments.OperationRecord

func (m memoryOperations) LoadOperation(_ context.Context, id string) (pythondocuments.OperationRecord, bool, error) {
	rec, ok := m[id]
	return rec, ok, nil
}

func (m memoryOperations) SaveOperation(_ context.Context, rec pythondocuments.OperationRecord) error {
	m[rec.OperationID] = rec
	return nil
}

// A change refused before it touches the disk is known not to have happened,
// so the same step can run later.
func TestPythonMutationRefusedBeforeItsEffectCanRunLater(t *testing.T) {
	target := func(rel string) pythonruntime.CanonicalTarget {
		return pythonruntime.CanonicalTarget{RootID: "r1", RelPath: rel}
	}
	disk := func(content string) pythondocuments.DocumentRevision {
		return pythondocuments.DocumentRevision{RootID: "r1", DiskSHA256: pythondocuments.SHA256Hex([]byte(content))}
	}
	absent := pythondocuments.DocumentRevision{RootID: "r1", Absent: true}
	for _, tc := range []struct {
		name          string
		apply         func(context.Context, *PythonMutationDoor) error
		gone, present string
	}{
		{"delete", func(ctx context.Context, d *PythonMutationDoor) error {
			_, err := d.RemovePath(ctx, pythondocuments.PublishDeleteRequest{OperationID: "op", Target: target("a.txt"), BaseRevision: disk("a")})
			return err
		}, "a.txt", ""},
		{"move", func(ctx context.Context, d *PythonMutationDoor) error {
			_, err := d.RenamePath(ctx, pythondocuments.PublishMoveRequest{OperationID: "op", Source: target("a.txt"), Target: target("b.txt"), SourceBaseRevision: disk("a"), TargetBaseRevision: absent})
			return err
		}, "a.txt", "b.txt"},
		{"new folder", func(ctx context.Context, d *PythonMutationDoor) error {
			_, err := d.MkdirPath(ctx, pythondocuments.PublishMkdirRequest{OperationID: "op", Target: target("folder")})
			return err
		}, "", "folder"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o600))
			refusal := errors.New("not now")
			policy := refusal
			ctx := tools.WithAgentPolicy(t.Context(), func(context.Context, []agentpolicy.Target) error { return policy })
			tctx := nativefixture.LedgerContext(dir, &nativefixture.SourceLedger{})
			door := NewPythonMutationDoor(tctx, []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}})
			operations := memoryOperations{}
			door.SetOperationLedger(operations)

			if err := tc.apply(ctx, door); !errors.Is(err, refusal) {
				t.Fatalf("first attempt = %v, want the refusal", err)
			}
			if got := operations["op"].Status; got != pythondocuments.OperationNotApplied {
				t.Fatalf("recorded status %q, want %q", got, pythondocuments.OperationNotApplied)
			}
			policy = nil
			testutil.FailErr(t, "second attempt", tc.apply(ctx, door))
			if got := operations["op"].Status; got != pythondocuments.OperationCommitted {
				t.Fatalf("recorded status %q, want %q", got, pythondocuments.OperationCommitted)
			}
			for name, want := range map[string]bool{tc.gone: false, tc.present: true} {
				if name == "" {
					continue
				}
				if _, err := os.Lstat(filepath.Join(dir, name)); (err == nil) != want {
					t.Fatalf("%s exists = %t, want %t", name, err == nil, want)
				}
			}
		})
	}
}

func TestPythonMutationDoorStreamedMoveLargeFileAndPostRenameReadFailure(t *testing.T) {
	t.Run("unchanged move of file larger than mutation allowance streams in blocks with zero BytesWritten", func(t *testing.T) {
		dir := t.TempDir()
		const size = readcaps.MaxMutationBytes + (4 << 20)
		srcPath := filepath.Join(dir, "huge.bin")
		f, err := os.Create(srcPath)
		testutil.FailErr(t, "create huge.bin", err)
		chunk := bytes.Repeat([]byte("M"), 1<<20)
		for written := 0; written < size; written += len(chunk) {
			_, err = f.Write(chunk)
			testutil.FailErr(t, "write huge.bin", err)
		}
		testutil.FailErr(t, "close huge.bin", f.Close())

		rf, err := os.Open(srcPath)
		testutil.FailErr(t, "open huge.bin", err)
		wantSHA, err := streamFileSHA256(t.Context(), rf)
		_ = rf.Close()
		testutil.FailErr(t, "stream digest", err)

		tctx := nativefixture.LedgerContext(dir, &nativefixture.SourceLedger{})
		door := NewPythonMutationDoor(tctx, []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}})
		operations := memoryOperations{}
		door.SetOperationLedger(operations)

		runtime.GC()
		var before runtime.MemStats
		runtime.ReadMemStats(&before)

		res, err := door.RenamePath(t.Context(), pythondocuments.PublishMoveRequest{
			OperationID:        "op-huge-move",
			Source:             pythonruntime.CanonicalTarget{RootID: "r1", RelPath: "huge.bin"},
			Target:             pythonruntime.CanonicalTarget{RootID: "r1", RelPath: "moved.bin"},
			SourceBaseRevision: pythondocuments.DocumentRevision{RootID: "r1", DiskSHA256: wantSHA},
			TargetBaseRevision: pythondocuments.DocumentRevision{RootID: "r1", Absent: true},
		})
		testutil.FailErr(t, "RenamePath huge.bin", err)

		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		if allocDelta := after.TotalAlloc - before.TotalAlloc; allocDelta >= size {
			t.Fatalf("RenamePath allocated %d bytes for a %d-byte file; expected block-bounded streaming", allocDelta, size)
		}
		if res.BytesWritten != 0 {
			t.Fatalf("unchanged move BytesWritten = %d, want 0", res.BytesWritten)
		}
		if res.CommittedRevision.DiskSHA256 != wantSHA {
			t.Fatalf("committed SHA256 = %q, want %q", res.CommittedRevision.DiskSHA256, wantSHA)
		}
		if got := operations["op-huge-move"].Status; got != pythondocuments.OperationCommitted {
			t.Fatalf("operation status = %q, want committed", got)
		}
	})

	t.Run("post-rename read failure still reports landed move to both caller and ledger", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 000 does not deny open as root")
		}
		dir := t.TempDir()
		srcPath := filepath.Join(dir, "secret.bin")
		dstPath := filepath.Join(dir, "moved.bin")
		body := []byte("payload-after-rename\n")
		testutil.FailErr(t, "seed secret.bin", os.WriteFile(srcPath, body, 0o600))
		wantSHA := pythondocuments.SHA256Hex(body)

		ledger := &nativefixture.SourceLedger{}
		tctx := nativefixture.LedgerContext(dir, ledger)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		tctx.Source.SourceLedger = &postCommitHookLedger{
			SourceLedger: ledger,
			afterCommit: func() {
				_ = os.Chmod(dstPath, 0o000)
				cancel()
			},
		}
		t.Cleanup(func() { _ = os.Chmod(dstPath, 0o600) })

		door := NewPythonMutationDoor(tctx, []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}})
		operations := memoryOperations{}
		door.SetOperationLedger(operations)

		res, err := door.RenamePath(ctx, pythondocuments.PublishMoveRequest{
			OperationID:        "op-post-read-fail",
			Source:             pythonruntime.CanonicalTarget{RootID: "r1", RelPath: "secret.bin"},
			Target:             pythonruntime.CanonicalTarget{RootID: "r1", RelPath: "moved.bin"},
			SourceBaseRevision: pythondocuments.DocumentRevision{RootID: "r1", DiskSHA256: wantSHA},
			TargetBaseRevision: pythondocuments.DocumentRevision{RootID: "r1", Absent: true},
		})
		testutil.FailErr(t, "RenamePath should report landed move even when post-rename read fails", err)
		if res.CommittedRevision.DiskSHA256 != wantSHA {
			t.Fatalf("committed SHA256 = %q, want %q", res.CommittedRevision.DiskSHA256, wantSHA)
		}
		if res.BytesWritten != 0 {
			t.Fatalf("BytesWritten = %d, want 0", res.BytesWritten)
		}
		if got := operations["op-post-read-fail"].Status; got != pythondocuments.OperationCommitted {
			t.Fatalf("operation ledger status = %q, want committed", got)
		}
	})
}

type postCommitHookLedger struct {
	*nativefixture.SourceLedger
	afterCommit func()
}

func (l *postCommitHookLedger) Record(ctx context.Context, input sourceledger.RecordInput) error {
	err := l.SourceLedger.Record(ctx, input)
	if l.afterCommit != nil {
		l.afterCommit()
	}
	return err
}

func TestPythonMutationDoorSymlinkRenameAndRemove(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on Windows")
	}
	dir := t.TempDir()
	targetA := filepath.Join(dir, "a.txt")
	targetB := filepath.Join(dir, "b.txt")
	testutil.FailErr(t, "write a.txt", os.WriteFile(targetA, []byte("alpha"), 0o644))
	testutil.FailErr(t, "write b.txt", os.WriteFile(targetB, []byte("beta"), 0o644))
	linkPath := filepath.Join(dir, "link")
	testutil.FailErr(t, "create symlink", os.Symlink("a.txt", linkPath))

	tctx := nativefixture.LedgerContext(dir, &nativefixture.SourceLedger{})
	roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
	door := NewPythonMutationDoor(tctx, roots)

	sum := sha256.Sum256([]byte("a.txt"))
	baseRev := pythondocuments.DocumentRevision{
		DiskSHA256: hex.EncodeToString(sum[:]),
	}

	// Retarget the symlink externally before Python tries to remove it: must conflict.
	testutil.FailErr(t, "remove link", os.Remove(linkPath))
	testutil.FailErr(t, "retarget link", os.Symlink("b.txt", linkPath))

	_, err := door.RemovePath(t.Context(), pythondocuments.PublishDeleteRequest{
		Target:       pythonruntime.CanonicalTarget{RootID: "r1", RelPath: "link"},
		BaseRevision: baseRev,
	})
	var conflictErr *pythondocuments.RevisionConflictError
	if !errors.As(err, &conflictErr) {
		t.Fatalf("RemovePath after external symlink retarget: err = %v, want RevisionConflictError", err)
	}

	// Retargeting back to matching base revision allows RenamePath to succeed.
	testutil.FailErr(t, "remove retargeted link", os.Remove(linkPath))
	testutil.FailErr(t, "restore link", os.Symlink("a.txt", linkPath))

	_, err = door.RenamePath(t.Context(), pythondocuments.PublishMoveRequest{
		Source:             pythonruntime.CanonicalTarget{RootID: "r1", RelPath: "link"},
		SourceBaseRevision: baseRev,
		Target:             pythonruntime.CanonicalTarget{RootID: "r1", RelPath: "link-moved"},
		TargetBaseRevision: pythondocuments.DocumentRevision{Absent: true},
	})
	testutil.FailErr(t, "RenamePath symlink", err)

	movedTarget, err := os.Readlink(filepath.Join(dir, "link-moved"))
	testutil.FailErr(t, "readlink moved", err)
	if movedTarget != "a.txt" {
		t.Fatalf("moved symlink target = %q, want a.txt", movedTarget)
	}

	// RemovePath with matching symlink base revision succeeds via RemoveLink.
	_, err = door.RemovePath(t.Context(), pythondocuments.PublishDeleteRequest{
		Target:       pythonruntime.CanonicalTarget{RootID: "r1", RelPath: "link-moved"},
		BaseRevision: baseRev,
	})
	testutil.FailErr(t, "RemovePath symlink", err)
	if _, err := os.Lstat(filepath.Join(dir, "link-moved")); !os.IsNotExist(err) {
		t.Fatalf("link-moved still exists after RemovePath: %v", err)
	}
}

func TestPythonMutationDoorKeepsReplacementKind(t *testing.T) {
	for _, folder := range []bool{false, true} {
		t.Run(fmt.Sprintf("folder=%t", folder), func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "selected")
			ledger := &recordingPythonLedger{SourceLedger: &nativefixture.SourceLedger{}}
			tc := nativefixture.LedgerContext(root, ledger.SourceLedger)
			tc.Source.SourceLedger = ledger
			door := NewPythonMutationDoor(tc, []pythondocuments.HostRootConfig{{ID: "r1", Dir: root}})
			req := pythondocuments.PublishDeleteRequest{Target: pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "selected"}, IsDir: folder}
			if folder {
				testutil.FailErr(t, "install competing file", os.WriteFile(path, []byte("new"), 0600))
			} else {
				req.BaseRevision.DiskSHA256 = pythondocuments.SHA256Hex([]byte("old"))
				testutil.FailErr(t, "install competing directory", os.Mkdir(path, 0700))
			}
			if _, err := door.RemovePath(t.Context(), req); err == nil {
				t.Error("accepted changed kind")
			}
			if _, err := os.Lstat(path); err != nil || len(ledger.Records()) != 0 {
				t.Fatalf("replacement changed or attributed: %v, %v", err, ledger.Records())
			}
		})
	}
}

func TestPythonMutationDoorRefusesReplacedDirectoryOnRename(t *testing.T) {
	ctx := context.Background()
	dir, _, _, _, overlay := newPythonEditCaptureHarness(t)
	oldDir := filepath.Join(dir, "old")
	testutil.FailErr(t, "mkdir old", os.MkdirAll(oldDir, 0o750))
	testutil.FailErr(t, "seed old/a.txt", os.WriteFile(filepath.Join(oldDir, "a.txt"), []byte("orig"), 0o644))

	if errno := overlay.Rename(ctx, "old", "new"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("overlay Rename old -> new: %v", errno)
	}

	// Replace the directory on disk with a brand-new directory (different inode/identity)
	// holding foreign content before settlement. Move the original aside so its
	// inode cannot be immediately recycled by tmpfs.
	testutil.FailErr(t, "move original old dir aside", os.Rename(oldDir, filepath.Join(dir, "old-aside")))
	testutil.FailErr(t, "recreate foreign old dir", os.MkdirAll(oldDir, 0o750))
	testutil.FailErr(t, "seed foreign content", os.WriteFile(filepath.Join(oldDir, "foreign.txt"), []byte("foreign"), 0o644))

	if _, err := documentstest.Publish(ctx, overlay); err == nil {
		t.Fatal("Settle succeeded despite replaced directory identity; want RevisionConflictError")
	}
	if _, err := os.Lstat(filepath.Join(dir, "new")); !os.IsNotExist(err) {
		t.Fatalf("foreign directory was moved to new: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(oldDir, "foreign.txt")); err != nil || string(body) != "foreign" {
		t.Fatalf("foreign directory content altered: %q (%v)", body, err)
	}
}

func TestPythonMutationDoorMoveOutFolderRenameAndLaterMutation(t *testing.T) {
	ctx := context.Background()
	for _, variant := range []string{"append", "re_move"} {
		t.Run(variant, func(t *testing.T) {
			dir, _, _, _, overlay := newPythonEditCaptureHarness(t)
			oldDir := filepath.Join(dir, "old")
			testutil.FailErr(t, "mkdir old", os.MkdirAll(oldDir, 0o750))
			testutil.FailErr(t, "seed old/a.txt", os.WriteFile(filepath.Join(oldDir, "a.txt"), []byte("alpha"), 0o644))
			testutil.FailErr(t, "seed old/b.txt", os.WriteFile(filepath.Join(oldDir, "b.txt"), []byte("beta"), 0o644))

			if errno := overlay.Rename(ctx, "old/a.txt", "x.txt"); errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("Rename old/a.txt -> x.txt: %v", errno)
			}
			if errno := overlay.Rename(ctx, "old", "new"); errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("Rename old -> new: %v", errno)
			}
			wantFile := filepath.Join(dir, "x.txt")
			wantBody := "alpha"
			if variant == "append" {
				writeOverlayFile(t, ctx, overlay, "x.txt", []byte("alpha-appended"))
				wantBody = "alpha-appended"
			} else {
				if errno := overlay.Rename(ctx, "x.txt", "y.txt"); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("Rename x.txt -> y.txt: %v", errno)
				}
				wantFile = filepath.Join(dir, "y.txt")
			}

			report, err := documentstest.Publish(ctx, overlay)
			testutil.FailErr(t, "Settle "+variant, err)
			if len(report.Published) == 0 {
				t.Fatalf("expected published mutations, got %+v", report)
			}
			gotMoved, err := os.ReadFile(wantFile)
			testutil.FailErr(t, "read moved file", err)
			if string(gotMoved) != wantBody {
				t.Fatalf("moved file = %q, want %q", gotMoved, wantBody)
			}
			gotB, err := os.ReadFile(filepath.Join(dir, "new", "b.txt"))
			testutil.FailErr(t, "read new/b.txt", err)
			if string(gotB) != "beta" {
				t.Fatalf("new/b.txt = %q, want beta", gotB)
			}
		})
	}
}

// A deletion left by moving a file out of a folder stays tied to that move when
// the folder is renamed afterwards.
func TestPythonMutationDoorFolderRenameKeepsMovedFileDeletionAndReplacement(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name                      string
		beforeRename, afterRename func(*testing.T, *pythondocuments.OverlayAdapter)
		want                      map[string]string
	}{
		{
			name: "moved file deleted afterwards",
			afterRename: func(t *testing.T, overlay *pythondocuments.OverlayAdapter) {
				if errno := overlay.Unlink(ctx, "x.txt"); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("Unlink x.txt: %v", errno)
				}
			},
			want: map[string]string{"new/stay.txt": "stay", "later.txt": "later"},
		},
		{
			name: "new file at the old path",
			beforeRename: func(t *testing.T, overlay *pythondocuments.OverlayAdapter) {
				writeOverlayFile(t, ctx, overlay, "old/a.txt", []byte("fresh"))
			},
			want: map[string]string{"new/stay.txt": "stay", "new/a.txt": "fresh", "x.txt": "alpha", "later.txt": "later"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, _, _, _, overlay := newPythonEditCaptureHarness(t)
			testutil.FailErr(t, "mkdir old", os.MkdirAll(filepath.Join(dir, "old"), 0o750))
			testutil.FailErr(t, "seed old/a.txt", os.WriteFile(filepath.Join(dir, "old", "a.txt"), []byte("alpha"), 0o644))
			testutil.FailErr(t, "seed old/stay.txt", os.WriteFile(filepath.Join(dir, "old", "stay.txt"), []byte("stay"), 0o644))
			if errno := overlay.Rename(ctx, "old/a.txt", "x.txt"); errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("Rename old/a.txt -> x.txt: %v", errno)
			}
			if tc.beforeRename != nil {
				tc.beforeRename(t, overlay)
			}
			if errno := overlay.Rename(ctx, "old", "new"); errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("Rename old -> new: %v", errno)
			}
			if tc.afterRename != nil {
				tc.afterRename(t, overlay)
			}
			writeOverlayFile(t, ctx, overlay, "later.txt", []byte("later"))
			_, err := documentstest.Publish(ctx, overlay)
			testutil.FailErr(t, "Settle", err)
			got := map[string]string{}
			testutil.FailErr(t, "walk", filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
				if err != nil || entry.IsDir() {
					return err
				}
				raw, err := os.ReadFile(path)
				rel, _ := filepath.Rel(dir, path)
				got[filepath.ToSlash(rel)] = string(raw)
				return err
			}))
			if !maps.Equal(got, tc.want) {
				t.Fatalf("files after settlement = %v, want %v", got, tc.want)
			}
		})
	}
}

func appendOverlayFile(t *testing.T, ctx context.Context, overlay *pythondocuments.OverlayAdapter, rel string, extra []byte) {
	t.Helper()
	f, errno := overlay.Open(ctx, pythonruntime.OpenRequest{
		Path:  rel,
		Flags: pythonruntime.OpenWrite | pythonruntime.OpenAppend,
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Open(%q, OpenAppend): %v", rel, errno)
	}
	if _, errno := f.Write(extra); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Write(%q): %v", rel, errno)
	}
	if errno := f.Close(); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Close(%q): %v", rel, errno)
	}
}

func TestPythonMutationDoorMoveCyclesAndPlaceVacatingOrder(t *testing.T) {
	ctx := context.Background()

	t.Run("swap_two_files", func(t *testing.T) {
		dir, _, _, _, overlay := newPythonEditCaptureHarness(t)
		testutil.FailErr(t, "seed a", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("content-A"), 0o644))
		testutil.FailErr(t, "seed b", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("content-B"), 0o644))

		if errno := overlay.Rename(ctx, "a.txt", "tmp.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename a -> tmp: %v", errno)
		}
		if errno := overlay.Rename(ctx, "b.txt", "a.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename b -> a: %v", errno)
		}
		if errno := overlay.Rename(ctx, "tmp.txt", "b.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename tmp -> b: %v", errno)
		}

		_, err := documentstest.Publish(ctx, overlay)
		testutil.FailErr(t, "Settle swap two files", err)

		gotA, err := os.ReadFile(filepath.Join(dir, "a.txt"))
		testutil.FailErr(t, "read a.txt", err)
		gotB, err := os.ReadFile(filepath.Join(dir, "b.txt"))
		testutil.FailErr(t, "read b.txt", err)
		if string(gotA) != "content-B" || string(gotB) != "content-A" {
			t.Fatalf("after swap: a.txt=%q b.txt=%q, want content-B / content-A", gotA, gotB)
		}
		entries, err := os.ReadDir(dir)
		testutil.FailErr(t, "readdir", err)
		if len(entries) != 2 {
			t.Fatalf("unexpected leftover entries after swap: %d", len(entries))
		}
	})

	t.Run("swap_two_files_with_the_longest_names", func(t *testing.T) {
		dir, _, _, _, overlay := newPythonEditCaptureHarness(t)
		a, b := "a"+strings.Repeat("é", 127), "b"+strings.Repeat("é", 127)
		testutil.FailErr(t, "seed a", os.WriteFile(filepath.Join(dir, a), []byte("content-A"), 0o644))
		testutil.FailErr(t, "seed b", os.WriteFile(filepath.Join(dir, b), []byte("content-B"), 0o644))
		for _, move := range [][2]string{{a, "tmp.txt"}, {b, a}, {"tmp.txt", b}} {
			if errno := overlay.Rename(ctx, move[0], move[1]); errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("Rename: %v", errno)
			}
		}
		_, err := documentstest.Publish(ctx, overlay)
		testutil.FailErr(t, "settle the swap", err)
		for name, want := range map[string]string{a: "content-B", b: "content-A"} {
			got, err := os.ReadFile(filepath.Join(dir, name))
			testutil.FailErr(t, "read a swapped file", err)
			if string(got) != want {
				t.Errorf("a swapped file holds %q, want %q", got, want)
			}
		}
	})

	t.Run("swap_two_folders", func(t *testing.T) {
		dir, _, _, _, overlay := newPythonEditCaptureHarness(t)
		testutil.FailErr(t, "mkdir dirA", os.MkdirAll(filepath.Join(dir, "dirA"), 0o750))
		testutil.FailErr(t, "mkdir dirB", os.MkdirAll(filepath.Join(dir, "dirB"), 0o750))
		testutil.FailErr(t, "seed dirA/one.txt", os.WriteFile(filepath.Join(dir, "dirA", "one.txt"), []byte("from-A"), 0o644))
		testutil.FailErr(t, "seed dirB/two.txt", os.WriteFile(filepath.Join(dir, "dirB", "two.txt"), []byte("from-B"), 0o644))

		if errno := overlay.Rename(ctx, "dirA", "tmpDir"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename dirA -> tmpDir: %v", errno)
		}
		if errno := overlay.Rename(ctx, "dirB", "dirA"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename dirB -> dirA: %v", errno)
		}
		if errno := overlay.Rename(ctx, "tmpDir", "dirB"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename tmpDir -> dirB: %v", errno)
		}

		_, err := documentstest.Publish(ctx, overlay)
		testutil.FailErr(t, "Settle swap two folders", err)

		gotA, err := os.ReadFile(filepath.Join(dir, "dirA", "two.txt"))
		testutil.FailErr(t, "read dirA/two.txt", err)
		gotB, err := os.ReadFile(filepath.Join(dir, "dirB", "one.txt"))
		testutil.FailErr(t, "read dirB/one.txt", err)
		if string(gotA) != "from-B" || string(gotB) != "from-A" {
			t.Fatalf("after folder swap: dirA/two.txt=%q dirB/one.txt=%q", gotA, gotB)
		}
	})

	t.Run("ring_of_three", func(t *testing.T) {
		dir, _, _, _, overlay := newPythonEditCaptureHarness(t)
		testutil.FailErr(t, "seed a", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("val-A"), 0o644))
		testutil.FailErr(t, "seed b", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("val-B"), 0o644))
		testutil.FailErr(t, "seed c", os.WriteFile(filepath.Join(dir, "c.txt"), []byte("val-C"), 0o644))

		if errno := overlay.Rename(ctx, "a.txt", "tmp.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename a -> tmp: %v", errno)
		}
		if errno := overlay.Rename(ctx, "b.txt", "a.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename b -> a: %v", errno)
		}
		if errno := overlay.Rename(ctx, "c.txt", "b.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename c -> b: %v", errno)
		}
		if errno := overlay.Rename(ctx, "tmp.txt", "c.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename tmp -> c: %v", errno)
		}

		_, err := documentstest.Publish(ctx, overlay)
		testutil.FailErr(t, "Settle ring of three", err)

		gotA, err := os.ReadFile(filepath.Join(dir, "a.txt"))
		testutil.FailErr(t, "read a.txt", err)
		gotB, err := os.ReadFile(filepath.Join(dir, "b.txt"))
		testutil.FailErr(t, "read b.txt", err)
		gotC, err := os.ReadFile(filepath.Join(dir, "c.txt"))
		testutil.FailErr(t, "read c.txt", err)
		if string(gotA) != "val-B" || string(gotB) != "val-C" || string(gotC) != "val-A" {
			t.Fatalf("after ring: a=%q b=%q c=%q, want val-B / val-C / val-A", gotA, gotB, gotC)
		}
	})

	t.Run("touched_later_move_chain", func(t *testing.T) {
		dir, _, _, _, overlay := newPythonEditCaptureHarness(t)
		testutil.FailErr(t, "seed a", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("orig-A"), 0o644))
		testutil.FailErr(t, "seed b", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("orig-B"), 0o644))

		if errno := overlay.Rename(ctx, "a.txt", "x.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename a -> x: %v", errno)
		}
		if errno := overlay.Rename(ctx, "b.txt", "a.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename b -> a: %v", errno)
		}
		appendOverlayFile(t, ctx, overlay, "x.txt", []byte("+appended"))

		_, err := documentstest.Publish(ctx, overlay)
		testutil.FailErr(t, "Settle touched-later chain", err)

		gotX, err := os.ReadFile(filepath.Join(dir, "x.txt"))
		testutil.FailErr(t, "read x.txt", err)
		gotA, err := os.ReadFile(filepath.Join(dir, "a.txt"))
		testutil.FailErr(t, "read a.txt", err)
		if string(gotX) != "orig-A+appended" || string(gotA) != "orig-B" {
			t.Fatalf("after touched-later chain: x=%q a=%q, want orig-A+appended / orig-B", gotX, gotA)
		}
		if _, err := os.Lstat(filepath.Join(dir, "b.txt")); !os.IsNotExist(err) {
			t.Fatalf("b.txt still exists: %v", err)
		}
	})

	t.Run("new_file_at_vacated_source_then_append_moved", func(t *testing.T) {
		dir, _, _, _, overlay := newPythonEditCaptureHarness(t)
		testutil.FailErr(t, "seed a", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("orig-A"), 0o644))

		if errno := overlay.Rename(ctx, "a.txt", "x.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename a -> x: %v", errno)
		}
		writeOverlayFile(t, ctx, overlay, "a.txt", []byte("brand-new-A"))
		appendOverlayFile(t, ctx, overlay, "x.txt", []byte("+tail"))

		_, err := documentstest.Publish(ctx, overlay)
		testutil.FailErr(t, "Settle new-file at vacated source", err)

		gotX, err := os.ReadFile(filepath.Join(dir, "x.txt"))
		testutil.FailErr(t, "read x.txt", err)
		gotA, err := os.ReadFile(filepath.Join(dir, "a.txt"))
		testutil.FailErr(t, "read a.txt", err)
		if string(gotX) != "orig-A+tail" || string(gotA) != "brand-new-A" {
			t.Fatalf("after new-file: x=%q a=%q, want orig-A+tail / brand-new-A", gotX, gotA)
		}
	})

	t.Run("stop_after_staging_step_names_hidden_file", testStoppedSwapNamesHiddenFile)
}

// testStoppedSwapNamesHiddenFile stops a swap between its two steps.
func testStoppedSwapNamesHiddenFile(t *testing.T) {
	ctx := context.Background()
	dir, _, _, _, overlay := newPythonEditCaptureHarness(t)
	testutil.FailErr(t, "seed a", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("content-A"), 0o644))
	testutil.FailErr(t, "seed b", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("content-B"), 0o644))

	if errno := overlay.Rename(ctx, "a.txt", "tmp.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Rename a -> tmp: %v", errno)
	}
	if errno := overlay.Rename(ctx, "b.txt", "a.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Rename b -> a: %v", errno)
	}
	if errno := overlay.Rename(ctx, "tmp.txt", "b.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Rename tmp -> b: %v", errno)
	}

	// Modify a.txt concurrently on disk while b.txt is staged first (b->a has lower seq than a->b).
	// Wait: whichever file is NOT staged first fails on the second step; check which one stays at .pw-swap-.
	testutil.FailErr(t, "concurrently modify a.txt", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("concurrent-A"), 0o644))

	report, err := documentstest.Publish(ctx, overlay)
	if err == nil {
		t.Fatal("Settle succeeded despite concurrent disk edit during swap")
	}
	var hiddenPath string
	entries, readErr := os.ReadDir(dir)
	testutil.FailErr(t, "readdir", readErr)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".pw-swap-") {
			hiddenPath = filepath.Join(dir, e.Name())
		}
	}
	if hiddenPath == "" {
		t.Fatalf("expected hidden staging file on disk after mid-swap stop, got entries: %v", entries)
	}
	if len(report.Published) != 1 || report.Published[0].Target.RelPath != filepath.Base(hiddenPath) {
		t.Fatalf("the report does not name the hidden file %s: %+v", hiddenPath, report.Published)
	}
	gotHidden, err := os.ReadFile(hiddenPath)
	testutil.FailErr(t, "read hidden staging file", err)
	if string(gotHidden) != "content-B" {
		t.Fatalf("hidden staging file content = %q, want content-B", gotHidden)
	}
}

func TestPythonMutationDoorMovedDirReplacesPreviouslyReadDirChildPins(t *testing.T) {
	ctx := context.Background()
	dir, _, _, _, overlay := newPythonEditCaptureHarness(t)
	testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(dir, "src"), 0o750))
	testutil.FailErr(t, "mkdir dst", os.MkdirAll(filepath.Join(dir, "dst"), 0o750))
	testutil.FailErr(t, "seed src/a.txt", os.WriteFile(filepath.Join(dir, "src", "a.txt"), []byte("from-src"), 0o644))
	testutil.FailErr(t, "seed dst/a.txt", os.WriteFile(filepath.Join(dir, "dst", "a.txt"), []byte("old-dst"), 0o644))

	// Read dst/a.txt first so dst/a.txt is pinned to old-dst.
	f, errno := overlay.Open(ctx, pythonruntime.OpenRequest{Path: "dst/a.txt"})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Open dst/a.txt: %v", errno)
	}
	buf := make([]byte, 32)
	_, _ = f.Read(buf)
	_ = f.Close()

	// Move dst aside, move src into dst, then write dst/a.txt.
	if errno := overlay.Rename(ctx, "dst", "dst-old"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Rename dst -> dst-old: %v", errno)
	}
	if errno := overlay.Rename(ctx, "src", "dst"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Rename src -> dst: %v", errno)
	}
	writeOverlayFile(t, ctx, overlay, "dst/a.txt", []byte("updated-src"))

	_, err := documentstest.Publish(ctx, overlay)
	testutil.FailErr(t, "Settle moved dir over previously read dir", err)

	got, err := os.ReadFile(filepath.Join(dir, "dst", "a.txt"))
	testutil.FailErr(t, "read dst/a.txt", err)
	if string(got) != "updated-src" {
		t.Fatalf("dst/a.txt = %q, want updated-src", got)
	}
	gotOld, err := os.ReadFile(filepath.Join(dir, "dst-old", "a.txt"))
	testutil.FailErr(t, "read dst-old/a.txt", err)
	if string(gotOld) != "old-dst" {
		t.Fatalf("dst-old/a.txt = %q, want old-dst", gotOld)
	}
}

func TestPythonMutationDoorChildAndDirectoryRenameOrders(t *testing.T) {
	ctx := context.Background()

	t.Run("child_rename_then_dir_rename", func(t *testing.T) {
		dir, _, _, _, overlay := newPythonEditCaptureHarness(t)
		testutil.FailErr(t, "mkdir dir", os.MkdirAll(filepath.Join(dir, "dir"), 0o750))
		testutil.FailErr(t, "seed dir/a", os.WriteFile(filepath.Join(dir, "dir", "a.txt"), []byte("payload-a"), 0o644))

		if errno := overlay.Rename(ctx, "dir/a.txt", "dir/b.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename dir/a.txt -> dir/b.txt: %v", errno)
		}
		if errno := overlay.Rename(ctx, "dir", "dir2"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename dir -> dir2: %v", errno)
		}

		_, err := documentstest.Publish(ctx, overlay)
		testutil.FailErr(t, "Settle child_rename_then_dir_rename", err)

		got, err := os.ReadFile(filepath.Join(dir, "dir2", "b.txt"))
		testutil.FailErr(t, "read dir2/b.txt", err)
		if string(got) != "payload-a" {
			t.Fatalf("dir2/b.txt = %q, want payload-a", got)
		}
		if _, err := os.Lstat(filepath.Join(dir, "dir2", "a.txt")); !os.IsNotExist(err) {
			t.Fatalf("dir2/a.txt still exists: %v", err)
		}
	})

	t.Run("dir_rename_then_child_rename_within", func(t *testing.T) {
		dir, _, _, _, overlay := newPythonEditCaptureHarness(t)
		testutil.FailErr(t, "mkdir dir", os.MkdirAll(filepath.Join(dir, "dir"), 0o750))
		testutil.FailErr(t, "seed dir/a", os.WriteFile(filepath.Join(dir, "dir", "a.txt"), []byte("payload-a"), 0o644))

		if errno := overlay.Rename(ctx, "dir", "dir2"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename dir -> dir2: %v", errno)
		}
		if errno := overlay.Rename(ctx, "dir2/a.txt", "dir2/b.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename dir2/a.txt -> dir2/b.txt: %v", errno)
		}

		_, err := documentstest.Publish(ctx, overlay)
		testutil.FailErr(t, "Settle dir_rename_then_child_rename_within", err)

		got, err := os.ReadFile(filepath.Join(dir, "dir2", "b.txt"))
		testutil.FailErr(t, "read dir2/b.txt", err)
		if string(got) != "payload-a" {
			t.Fatalf("dir2/b.txt = %q, want payload-a", got)
		}
		if _, err := os.Lstat(filepath.Join(dir, "dir2", "a.txt")); !os.IsNotExist(err) {
			t.Fatalf("dir2/a.txt still exists: %v", err)
		}
	})

	t.Run("dir_rename_then_child_move_out", func(t *testing.T) {
		dir, _, _, _, overlay := newPythonEditCaptureHarness(t)
		testutil.FailErr(t, "mkdir dir", os.MkdirAll(filepath.Join(dir, "dir"), 0o750))
		testutil.FailErr(t, "seed dir/a", os.WriteFile(filepath.Join(dir, "dir", "a.txt"), []byte("payload-a"), 0o644))
		testutil.FailErr(t, "seed dir/keep", os.WriteFile(filepath.Join(dir, "dir", "keep.txt"), []byte("payload-keep"), 0o644))

		if errno := overlay.Rename(ctx, "dir", "dir2"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename dir -> dir2: %v", errno)
		}
		if errno := overlay.Rename(ctx, "dir2/a.txt", "out.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename dir2/a.txt -> out.txt: %v", errno)
		}

		_, err := documentstest.Publish(ctx, overlay)
		testutil.FailErr(t, "Settle dir_rename_then_child_move_out", err)

		gotOut, err := os.ReadFile(filepath.Join(dir, "out.txt"))
		testutil.FailErr(t, "read out.txt", err)
		if string(gotOut) != "payload-a" {
			t.Fatalf("out.txt = %q, want payload-a", gotOut)
		}
		gotKeep, err := os.ReadFile(filepath.Join(dir, "dir2", "keep.txt"))
		testutil.FailErr(t, "read dir2/keep.txt", err)
		if string(gotKeep) != "payload-keep" {
			t.Fatalf("dir2/keep.txt = %q, want payload-keep", gotKeep)
		}
	})
}

func TestPythonMutationDoorCaseOnlyRenameOnCaseFoldingRoot(t *testing.T) {
	ctx := context.Background()
	for _, modified := range []bool{false, true} {
		name := "unmodified"
		if modified {
			name = "modified_bytes"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			testutil.FailErr(t, "seed foo.txt", os.WriteFile(filepath.Join(dir, "foo.txt"), []byte("orig"), 0o644))
			recLedger := &recordingPythonLedger{SourceLedger: &nativefixture.SourceLedger{}}
			tctx := nativefixture.LedgerContext(dir, recLedger.SourceLedger)
			tctx.Source.SourceLedger = recLedger
			tctx.Effects.Out = &tools.ToolInvocationOut{}
			roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
			door := NewPythonMutationDoor(tctx, roots)
			store := pythondocuments.NewHostDocumentStore(roots, nil, door)
			overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
				ExecutionID: "exec-case-rename-" + name,
				Store:       store,
				Roots: []pythondocuments.RootSpec{{
					ID:      "r1",
					Label:   "workspace",
					Default: true,
					Folding: layeredfs.NameFolding{Case: true, Unicode: true},
				}},
			})

			if errno := overlay.Rename(ctx, "foo.txt", "Foo.txt"); errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("Rename foo.txt -> Foo.txt: %v", errno)
			}
			want := "orig"
			if modified {
				writeOverlayFile(t, ctx, overlay, "Foo.txt", []byte("updated-case"))
				want = "updated-case"
			}

			report, err := documentstest.Publish(ctx, overlay)
			testutil.FailErr(t, "Settle case-only rename", err)
			if len(report.Published) != 1 || report.Published[0].Target.RelPath != "Foo.txt" {
				t.Fatalf("published = %+v, want 1 publication targeting Foo.txt", report.Published)
			}

			got, err := os.ReadFile(filepath.Join(dir, "Foo.txt"))
			testutil.FailErr(t, "read Foo.txt", err)
			if string(got) != want {
				t.Fatalf("Foo.txt = %q, want %q", got, want)
			}
		})
	}
}

func TestPythonMutationDoorRecoversTheSameRevision(t *testing.T) {
	dir := t.TempDir()
	ledger := &recordingPythonLedger{SourceLedger: &nativefixture.SourceLedger{}}
	tc := nativefixture.LedgerContext(dir, ledger.SourceLedger)
	tc.Source.SourceLedger = ledger
	roots := []pythondocuments.HostRootConfig{{ID: "project", Dir: dir}}
	req := pythondocuments.PublishWriteRequest{
		Target:       pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "project", DocumentID: "notes", RelPath: "notes.txt"},
		BaseRevision: pythondocuments.DocumentRevision{RootID: "project", DocumentID: "notes", Absent: true},
		Create:       true,
		Bytes:        []byte("notes"),
	}
	saved, err := NewPythonMutationDoor(tc, roots).ApplyFile(t.Context(), req)
	testutil.FailErr(t, "save notes", err)
	reopened := NewPythonMutationDoor(tc, roots)
	recovered, ok := reopened.WriteLanded(req)
	rev := recovered.CommittedRevision
	if !ok || rev != saved.CommittedRevision || rev.DocumentID != req.Target.DocumentID || rev.DiskSHA256 != pythondocuments.SHA256Hex(req.Bytes) {
		t.Fatalf("saved %+v, recovered %+v, found %t", saved, recovered, ok)
	}
	removed, err := reopened.RemovePath(t.Context(), pythondocuments.PublishDeleteRequest{Target: req.Target, BaseRevision: rev})
	testutil.FailErr(t, "remove notes", err)
	if _, ok := reopened.WriteLanded(req); ok || removed.CommittedRevision != req.BaseRevision || len(ledger.Records()) != 2 {
		t.Fatalf("removed %+v, still present %t, records %d", removed, ok, len(ledger.Records()))
	}
}
