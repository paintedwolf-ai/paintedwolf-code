package pythondocuments

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCrossFolderCopyDeleteConflictAndPartialPublication(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	store := NewMemoryDocumentStore()
	store.SetSaved("root-a", "", "src.txt", []byte("from-root-a"), 0o644)
	adapter := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "exec-cross-folder",
		Store:       store,
		Roots: []RootSpec{
			{ID: "root-a", Label: "alpha", GuestPath: "/alpha", Default: true},
			{ID: "root-b", Label: "beta", GuestPath: "/beta"},
		},
	})

	// Read /alpha/src.txt (pins root-a/src.txt), copy to /beta/dst.txt, delete /alpha/src.txt.
	f, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "/alpha/src.txt", Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Open read /alpha/src.txt: %s", errno)
	}
	data := readAllGuest(t, f)
	_ = f.Close()

	w, errno := adapter.Open(ctx, pythonruntime.OpenRequest{
		Path:  "/beta/dst.txt",
		Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Open write /beta/dst.txt: %s", errno)
	}
	_, _ = w.Write(data)
	_ = w.Close()

	if uerr := adapter.Unlink(ctx, "/alpha/src.txt"); uerr != pythonruntime.ErrnoSuccess {
		t.Fatalf("Unlink /alpha/src.txt: %s", uerr)
	}

	// Simulate an external human edit on /alpha/src.txt before settlement.
	store.SimulateHumanEdit("root-a", "", "src.txt", []byte("human-updated-a"))

	report, err := adapter.Settle(ctx, true)
	if !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("expected ErrRevisionConflict on /alpha/src.txt delete, got report=%+v err=%v", report, err)
	}
	if len(report.Conflicts) != 1 || report.Conflicts[0].Target.RootID != "root-a" || report.Conflicts[0].Target.RelPath != "src.txt" {
		t.Fatalf("unexpected conflicts: %+v", report.Conflicts)
	}
	// Human edit in root-a must be preserved (delete did not clobber it).
	if gotA, ok := store.SavedBytes("root-a", "", "src.txt"); !ok || string(gotA) != "human-updated-a" {
		t.Fatalf("root-a/src.txt = %q ok=%v, want human-updated-a", string(gotA), ok)
	}
	// Clean destination write in root-b published independently (partial publication recorded).
	if gotB, ok := store.SavedBytes("root-b", "", "dst.txt"); !ok || string(gotB) != "from-root-a" {
		t.Fatalf("root-b/dst.txt = %q ok=%v, want from-root-a", string(gotB), ok)
	}
	if report.PartialFailure == nil || len(report.Published) != 1 || report.Published[0].Target.RootID != "root-b" {
		t.Fatalf("expected PartialFailure with 1 published root-b op, got %+v", report)
	}
	testutil.FailErr(t, "sanity", nil)
}
