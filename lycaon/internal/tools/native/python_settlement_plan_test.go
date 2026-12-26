package native

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

func newRealPythonDoorFixture(t *testing.T, editor pythondocuments.EditorBridge) (string, *pythondocuments.OverlayAdapter, *recordingPythonLedger) {
	t.Helper()
	dir := t.TempDir()
	recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
	tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
	tctx.Source.SourceLedger = recLedger
	tctx.Identity.SessionID = "sess-py-settle"
	tctx.Identity.Agent = "coordinator"
	tctx.Identity.ToolCallID = "call-py-settle-1"

	roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
	door := NewPythonMutationDoor(tctx, roots)
	store := pythondocuments.NewHostDocumentStore(roots, editor, door)
	overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: "exec-settle-1",
		Store:       store,
		Roots:       []pythondocuments.RootSpec{{ID: "r1", Label: "workspace", Default: true}},
	})
	return dir, overlay, recLedger
}

func TestPythonSettlementSwapFilesPreservesBothContents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir, overlay, _ := newRealPythonDoorFixture(t, nil)
	testutil.FailErr(t, "seed a.txt", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("content-A"), 0o644))
	testutil.FailErr(t, "seed b.txt", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("content-B"), 0o644))

	if errno := overlay.Rename(ctx, "a.txt", "tmp.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename a -> tmp: %s", errno)
	}
	if errno := overlay.Rename(ctx, "b.txt", "a.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename b -> a: %s", errno)
	}
	if errno := overlay.Rename(ctx, "tmp.txt", "b.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename tmp -> b: %s", errno)
	}

	report, err := overlay.Settle(ctx, true)
	testutil.FailErr(t, "Settle swap", err)
	if !report.CleanCompletion {
		t.Fatalf("expected clean completion, got %+v", report)
	}

	gotA, err := os.ReadFile(filepath.Join(dir, "a.txt"))
	testutil.FailErr(t, "read a.txt", err)
	gotB, err := os.ReadFile(filepath.Join(dir, "b.txt"))
	testutil.FailErr(t, "read b.txt", err)
	if string(gotA) != "content-B" {
		t.Fatalf("a.txt = %q, want %q", gotA, "content-B")
	}
	if string(gotB) != "content-A" {
		t.Fatalf("b.txt = %q, want %q", gotB, "content-A")
	}
	if _, err := os.Stat(filepath.Join(dir, "tmp.txt")); !os.IsNotExist(err) {
		t.Fatalf("tmp.txt should not exist, stat err = %v", err)
	}
}

func TestPythonSettlementRefilledSourceNamePreservesBothFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir, overlay, _ := newRealPythonDoorFixture(t, nil)
	testutil.FailErr(t, "seed a.txt", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("content-A"), 0o644))

	if errno := overlay.Rename(ctx, "a.txt", "b.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename a -> b: %s", errno)
	}
	fa, errno := overlay.Open(ctx, pythonruntime.OpenRequest{
		Path:  "a.txt",
		Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open new a.txt: %s", errno)
	}
	if _, errno := fa.Write([]byte("new-A")); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("write new a.txt: %s", errno)
	}
	if errno := fa.Close(); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("close new a.txt: %s", errno)
	}

	fb, errno := overlay.Open(ctx, pythonruntime.OpenRequest{
		Path:  "b.txt",
		Flags: pythonruntime.OpenWrite | pythonruntime.OpenAppend,
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open b.txt append: %s", errno)
	}
	if _, errno := fb.Write([]byte("-more")); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("append b.txt: %s", errno)
	}
	if errno := fb.Close(); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("close b.txt: %s", errno)
	}

	report, err := overlay.Settle(ctx, true)
	testutil.FailErr(t, "Settle refilled source", err)
	if !report.CleanCompletion {
		t.Fatalf("expected clean completion, got %+v", report)
	}

	gotA, err := os.ReadFile(filepath.Join(dir, "a.txt"))
	testutil.FailErr(t, "read a.txt", err)
	gotB, err := os.ReadFile(filepath.Join(dir, "b.txt"))
	testutil.FailErr(t, "read b.txt", err)
	if string(gotA) != "new-A" {
		t.Fatalf("a.txt = %q, want %q", gotA, "new-A")
	}
	if string(gotB) != "content-A-more" {
		t.Fatalf("b.txt = %q, want %q", gotB, "content-A-more")
	}
}
