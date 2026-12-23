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
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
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

// TestPythonMutationDoorEnforcesEffectRulesBeforeDiskWrite verifies across both
// direct ("python") and embedded ("command") routes that ApplyFile, RemovePath,
// RenamePath, and MkdirPath evaluate EvaluateEffectRules with exact target path
// identity (without trimming legal filename characters) BEFORE touching disk,
// leaving all files unchanged on denial, while allowing mutations when permitted.
func TestPythonMutationDoorEnforcesEffectRulesBeforeDiskWrite(t *testing.T) {
	denyWrite := policycodetest.Declare(t, "PROJECT_DENY_WRITE")
	mutation, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	ctx := context.Background()

	for _, initiatingTool := range []string{"python", "command"} {
		t.Run(initiatingTool, func(t *testing.T) {
			dir := t.TempDir()
			existing := filepath.Join(dir, "keep.txt")
			testutil.FailErr(t, "seed existing", os.WriteFile(existing, []byte("original\n"), 0o644))
			existingSHA := pythondocuments.SHA256Hex([]byte("original\n"))
			roots := []pythondocuments.HostRootConfig{{ID: "workspace", Dir: dir}}

			var seen []toolcontract.ReachedEffect
			deniedTC := tools.ToolContext{}
			deniedTC.Effects.EvaluateEffectRules = func(_ context.Context, effect toolcontract.ReachedEffect) error {
				seen = append(seen, effect)
				if effect.Effects.Allows(mutation) {
					return &toolrejection.ToolReject{Code: denyWrite, Data: map[string]any{"rule": "deny_write"}}
				}
				return nil
			}

			door := NewPythonMutationDoor(deniedTC, roots).WithOperation(initiatingTool)

			// 1. ApplyFile denied before touching disk (preserving leading space in filename).
			const spacedFile = " new.txt"
			if _, err := door.ApplyFile(ctx, pythondocuments.PublishWriteRequest{
				Target:       pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "workspace", RelPath: spacedFile},
				BaseRevision: pythondocuments.DocumentRevision{RootID: "workspace", Absent: true},
				Bytes:        []byte("denied\n"),
				Create:       true,
			}); toolrejection.AsToolReject(err) == nil || toolrejection.AsToolReject(err).Code != denyWrite {
				t.Fatalf("ApplyFile err = %v, want PROJECT_DENY_WRITE", err)
			}
			if _, err := os.Stat(filepath.Join(dir, spacedFile)); !os.IsNotExist(err) {
				t.Fatalf("%q must not exist after denied ApplyFile, stat=%v", spacedFile, err)
			}

			// 2. RemovePath denied before deleting existing file.
			if _, err := door.RemovePath(ctx, pythondocuments.PublishDeleteRequest{
				Target:       pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "workspace", RelPath: "keep.txt"},
				BaseRevision: pythondocuments.DocumentRevision{RootID: "workspace", DocumentRevision: "disk:" + existingSHA, DiskSHA256: existingSHA},
			}); toolrejection.AsToolReject(err) == nil || toolrejection.AsToolReject(err).Code != denyWrite {
				t.Fatalf("RemovePath err = %v, want PROJECT_DENY_WRITE", err)
			}
			got, err := os.ReadFile(existing)
			testutil.FailErr(t, "existing file must survive denied RemovePath", err)
			if string(got) != "original\n" {
				t.Fatalf("existing file changed = %q", string(got))
			}

			// 3. RenamePath denied before renaming existing file.
			if _, err := door.RenamePath(ctx, pythondocuments.PublishMoveRequest{
				Source:             pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "workspace", RelPath: "keep.txt"},
				Target:             pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "workspace", RelPath: "moved.txt"},
				SourceBaseRevision: pythondocuments.DocumentRevision{RootID: "workspace", DocumentRevision: "disk:" + existingSHA, DiskSHA256: existingSHA},
				TargetBaseRevision: pythondocuments.DocumentRevision{RootID: "workspace", Absent: true},
			}); toolrejection.AsToolReject(err) == nil || toolrejection.AsToolReject(err).Code != denyWrite {
				t.Fatalf("RenamePath err = %v, want PROJECT_DENY_WRITE", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "moved.txt")); !os.IsNotExist(err) {
				t.Fatalf("moved.txt must not exist after denied RenamePath, stat=%v", err)
			}

			// 4. MkdirPath denied before creating directory.
			if _, err := door.MkdirPath(ctx, pythondocuments.PublishMkdirRequest{
				Target: pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "workspace", RelPath: "sub"},
			}); toolrejection.AsToolReject(err) == nil || toolrejection.AsToolReject(err).Code != denyWrite {
				t.Fatalf("MkdirPath err = %v, want PROJECT_DENY_WRITE", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "sub")); !os.IsNotExist(err) {
				t.Fatalf("sub must not exist after denied MkdirPath, stat=%v", err)
			}

			wantTargets := []string{spacedFile, "keep.txt", "moved.txt", "sub"}
			if len(seen) != len(wantTargets) {
				t.Fatalf("expected %d typed rule evaluations, got %d", len(wantTargets), len(seen))
			}
			for i, ef := range seen {
				if ef.InitiatingTool != initiatingTool || ef.TargetPath != wantTargets[i] || !ef.Effects.Allows(mutation) {
					t.Fatalf("effect[%d] = %+v, want initiating=%q target=%q mutation", i, ef, initiatingTool, wantTargets[i])
				}
			}

			// 5. Negative control: without denial rule, ApplyFile commits cleanly.
			allowedDoor := NewPythonMutationDoor(tools.ToolContext{}, roots).WithOperation(initiatingTool)
			if _, err := allowedDoor.ApplyFile(ctx, pythondocuments.PublishWriteRequest{
				Target:       pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "workspace", RelPath: spacedFile},
				BaseRevision: pythondocuments.DocumentRevision{RootID: "workspace", Absent: true},
				Bytes:        []byte("allowed\n"),
				Create:       true,
			}); err != nil {
				t.Fatalf("control ApplyFile failed: %v", err)
			}
			gotNew, err := os.ReadFile(filepath.Join(dir, spacedFile))
			testutil.FailErr(t, "read control file", err)
			if string(gotNew) != "allowed\n" {
				t.Fatalf("control file = %q, want %q", string(gotNew), "allowed\n")
			}
		})
	}
}
