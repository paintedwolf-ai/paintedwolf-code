package native

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/tools"
	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
)

func TestPythonMutationDoorSetTimesPreconditionsAndTwoActors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "data.txt")
	if err := os.WriteFile(filePath, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	baseTime := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(filePath, baseTime, baseTime); err != nil {
		t.Fatal(err)
	}

	tc := tools.ToolContext{
		Source: tools.ToolSourceContext{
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
	report, err := overlay.Settle(ctx, true)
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
		t.Fatal(err)
	}
	conflictReport, err := actorA.Settle(ctx, true)
	if err == nil || len(conflictReport.Conflicts) == 0 {
		t.Fatalf("expected revision conflict on external mtime change, got report=%+v err=%v", conflictReport, err)
	}
	// Winner's mtime is preserved on disk.
	infoAfter, err := os.Stat(filePath)
	if err != nil || !infoAfter.ModTime().UTC().Equal(winnerTime) {
		t.Fatalf("winner mtime was clobbered: got %v, want %v", infoAfter.ModTime().UTC(), winnerTime)
	}
}
