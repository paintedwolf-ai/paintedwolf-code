package pythondocuments

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

func TestCrossFolderCopyDeleteConflictAndPartialPublication(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("late source conflict preserves human source edit and records partial publication", func(t *testing.T) {
		store := NewMemoryDocumentStore()
		store.SetSaved("root-a", "", "src.txt", []byte("from-root-a"), 0o644)
		adapter := NewOverlayAdapter(OverlayConfig{
			ExecutionID: "exec-cross-folder-src-conflict",
			Store:       store,
			Roots: []RootSpec{
				{ID: "root-a", Label: "alpha", GuestPath: "/alpha", Default: true},
				{ID: "root-b", Label: "beta", GuestPath: "/beta"},
			},
		})

		f, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "/alpha/src.txt", Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Open read /alpha/src.txt: %s", errno)
		}
		data := readAllGuest(t, f)
		if cerr := f.Close(); cerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("Close read /alpha/src.txt: %s", cerr)
		}

		w, errno := adapter.Open(ctx, pythonruntime.OpenRequest{
			Path:  "/beta/dst.txt",
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Open write /beta/dst.txt: %s", errno)
		}
		if n, werr := w.Write(data); werr != pythonruntime.ErrnoSuccess || n != len(data) {
			t.Fatalf("Write /beta/dst.txt: n=%d err=%s", n, werr)
		}
		if cerr := w.Close(); cerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("Close /beta/dst.txt: %s", cerr)
		}

		if uerr := adapter.Unlink(ctx, "/alpha/src.txt"); uerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("Unlink /alpha/src.txt: %s", uerr)
		}

		store.SimulateHumanEdit("root-a", "", "src.txt", []byte("human-updated-a"))

		report, err := adapter.Settle(ctx, true)
		if !errors.Is(err, ErrRevisionConflict) {
			t.Fatalf("expected ErrRevisionConflict on /alpha/src.txt delete, got report=%+v err=%v", report, err)
		}
		if len(report.Conflicts) != 1 || report.Conflicts[0].Target.RootID != "root-a" || report.Conflicts[0].Target.RelPath != "src.txt" {
			t.Fatalf("unexpected conflicts: %+v", report.Conflicts)
		}
		if gotA, ok := store.EffectiveBytes("root-a", "", "src.txt"); !ok || string(gotA) != "human-updated-a" {
			t.Fatalf("root-a/src.txt = %q ok=%v, want human-updated-a", string(gotA), ok)
		}
		if gotB, ok := store.SavedBytes("root-b", "", "dst.txt"); !ok || string(gotB) != "from-root-a" {
			t.Fatalf("root-b/dst.txt = %q ok=%v, want from-root-a", string(gotB), ok)
		}
		if report.PartialFailure == nil || len(report.Published) != 1 || report.Published[0].Target.RootID != "root-b" {
			t.Fatalf("expected PartialFailure with 1 published root-b op, got %+v", report)
		}
	})

	t.Run("destination conflict on scratch to project move preserves source and records no false publication", func(t *testing.T) {
		store := NewMemoryDocumentStore()
		store.SetSaved("scratch", "", "staged.txt", []byte("from-scratch"), 0o644)
		store.SetSaved("proj", "", "target.txt", []byte("orig-proj"), 0o644)
		adapter := NewOverlayAdapter(OverlayConfig{
			ExecutionID: "exec-scratch-to-proj-dst-conflict",
			Store:       store,
			Roots: []RootSpec{
				{ID: "proj", Label: "proj", GuestPath: "/proj", Default: true},
				{ID: "scratch", Label: "scratch", GuestPath: "/scratch-host"},
			},
		})

		// Read both so both are pinned; copy scratch -> proj, then delete scratch.
		fs, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "/scratch-host/staged.txt", Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Open read scratch: %s", errno)
		}
		data := readAllGuest(t, fs)
		if cerr := fs.Close(); cerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("Close scratch: %s", cerr)
		}
		fp, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "/proj/target.txt", Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Open read proj: %s", errno)
		}
		_ = readAllGuest(t, fp)
		if cerr := fp.Close(); cerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("Close proj: %s", cerr)
		}

		wp, errno := adapter.Open(ctx, pythonruntime.OpenRequest{
			Path:  "/proj/target.txt",
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Open write proj: %s", errno)
		}
		if n, werr := wp.Write(data); werr != pythonruntime.ErrnoSuccess || n != len(data) {
			t.Fatalf("Write proj: n=%d err=%s", n, werr)
		}
		if cerr := wp.Close(); cerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("Close write proj: %s", cerr)
		}
		if uerr := adapter.Unlink(ctx, "/scratch-host/staged.txt"); uerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("Unlink scratch: %s", uerr)
		}

		// External human edit on destination proj/target.txt before settlement.
		store.SimulateHumanEdit("proj", "", "target.txt", []byte("human-proj"))

		report, err := adapter.Settle(ctx, true)
		if !errors.Is(err, ErrRevisionConflict) {
			t.Fatalf("expected ErrRevisionConflict on destination, got report=%+v err=%v", report, err)
		}
		if len(report.Conflicts) != 1 || report.Conflicts[0].Target.RootID != "proj" {
			t.Fatalf("expected destination conflict on proj, got %+v", report.Conflicts)
		}
		if gotProj, ok := store.EffectiveBytes("proj", "", "target.txt"); !ok || string(gotProj) != "human-proj" {
			t.Fatalf("proj/target.txt = %q ok=%v, want human-proj", string(gotProj), ok)
		}
		// Settlement stops on first conflict; source scratch/staged.txt must remain intact with no false publication.
		if gotScratch, ok := store.SavedBytes("scratch", "", "staged.txt"); !ok || string(gotScratch) != "from-scratch" {
			t.Fatalf("scratch/staged.txt = %q ok=%v, want from-scratch preserved", string(gotScratch), ok)
		}
		if len(report.Published) != 0 {
			t.Fatalf("expected 0 published changes when destination conflicted first, got %+v", report.Published)
		}
	})

	t.Run("cancellation discards scratch to project move with zero publications", func(t *testing.T) {
		store := NewMemoryDocumentStore()
		store.SetSaved("scratch", "", "staged.txt", []byte("from-scratch"), 0o644)
		adapter := NewOverlayAdapter(OverlayConfig{
			ExecutionID: "exec-scratch-to-proj-cancel",
			Store:       store,
			Roots: []RootSpec{
				{ID: "proj", Label: "proj", GuestPath: "/proj", Default: true},
				{ID: "scratch", Label: "scratch", GuestPath: "/scratch-host"},
			},
		})
		wp, errno := adapter.Open(ctx, pythonruntime.OpenRequest{
			Path:  "/proj/moved.txt",
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Open write proj: %s", errno)
		}
		if n, werr := wp.Write([]byte("from-scratch")); werr != pythonruntime.ErrnoSuccess || n != len("from-scratch") {
			t.Fatalf("Write proj: n=%d err=%s", n, werr)
		}
		if cerr := wp.Close(); cerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("Close proj: %s", cerr)
		}
		if uerr := adapter.Unlink(ctx, "/scratch-host/staged.txt"); uerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("Unlink scratch: %s", uerr)
		}

		report, err := adapter.Settle(ctx, false)
		if err != nil {
			t.Fatalf("Settle(false) returned err: %v", err)
		}
		if len(report.Published) != 0 {
			t.Fatalf("cancelled settlement must publish 0 changes, got %+v", report.Published)
		}
		if gotScratch, ok := store.SavedBytes("scratch", "", "staged.txt"); !ok || string(gotScratch) != "from-scratch" {
			t.Fatalf("cancelled move must preserve scratch/staged.txt, got %q ok=%v", string(gotScratch), ok)
		}
		if _, ok := store.SavedBytes("proj", "", "moved.txt"); ok {
			t.Fatal("cancelled move must not publish proj/moved.txt")
		}
	})
}

func TestCrossRootSharedBudgetUnclosedWriterAndConcurrentScratchConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("shared staged-byte budget spans multiple roots", func(t *testing.T) {
		store := NewMemoryDocumentStore()
		adapter := NewOverlayAdapter(OverlayConfig{
			ExecutionID: "exec-shared-budget",
			Store:       store,
			Budgets:     Budgets{MaxStagedBytes: 16},
			Roots: []RootSpec{
				{ID: "root-a", Label: "alpha", GuestPath: "/alpha", Default: true},
				{ID: "root-b", Label: "beta", GuestPath: "/beta"},
			},
		})
		a := adapter.ForRoot("root-a", "")
		b := adapter.ForRoot("root-b", "")

		wa, errno := a.Open(ctx, pythonruntime.OpenRequest{
			Path:  "a.txt",
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open a.txt: %s", errno)
		}
		if _, errno := wa.Write([]byte("0123456789")); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("write a.txt (10B): %s", errno)
		}
		_ = wa.Close()

		wb, errno := b.Open(ctx, pythonruntime.OpenRequest{
			Path:  "b.txt",
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open b.txt: %s", errno)
		}
		if _, errno := wb.Write([]byte("0123456789")); errno == pythonruntime.ErrnoSuccess {
			t.Fatalf("expected shared budget exhaustion across root-a + root-b (>16B), got success")
		}
		_ = wb.Close()
	})

	t.Run("unclosed writer on second root blocks clean settlement", func(t *testing.T) {
		store := NewMemoryDocumentStore()
		adapter := NewOverlayAdapter(OverlayConfig{
			ExecutionID: "exec-unclosed-writer",
			Store:       store,
			Roots: []RootSpec{
				{ID: "root-a", Label: "alpha", GuestPath: "/alpha", Default: true},
				{ID: "root-b", Label: "beta", GuestPath: "/beta"},
			},
		})
		a := adapter.ForRoot("root-a", "")
		b := adapter.ForRoot("root-b", "")

		wa, errno := a.Open(ctx, pythonruntime.OpenRequest{
			Path:  "done.txt",
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open done.txt: %s", errno)
		}
		_, _ = wa.Write([]byte("ready"))
		_ = wa.Close()

		// Leave writer on root-b unclosed.
		wb, errno := b.Open(ctx, pythonruntime.OpenRequest{
			Path:  "open.txt",
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open open.txt: %s", errno)
		}
		_, _ = wb.Write([]byte("partial"))

		report, err := adapter.Settle(ctx, true)
		if err == nil {
			t.Fatalf("expected settlement refusal with unclosed writer on root-b, got report=%+v", report)
		}
		if len(report.Published) != 0 {
			t.Fatalf("unclosed writer must prevent publishing any root, got %+v", report.Published)
		}
		_ = wb.Close()
	})

	t.Run("concurrent invocations sharing tracked scratch preserve winner on conflict", func(t *testing.T) {
		store := NewMemoryDocumentStore()
		store.SetSaved("scratch", "", "shared.txt", []byte("v0"), 0o644)
		roots := []RootSpec{{ID: "scratch", Label: "scratch", GuestPath: "/scratch", Default: true}}

		inv1 := NewOverlayAdapter(OverlayConfig{ExecutionID: "inv-1", Store: store, Roots: roots})
		inv2 := NewOverlayAdapter(OverlayConfig{ExecutionID: "inv-2", Store: store, Roots: roots})

		// Both read and pin v0.
		for _, inv := range []*OverlayAdapter{inv1, inv2} {
			f, errno := inv.Open(ctx, pythonruntime.OpenRequest{Path: "/scratch/shared.txt", Flags: pythonruntime.OpenRead})
			if errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("open read: %s", errno)
			}
			_ = readAllGuest(t, f)
			_ = f.Close()
		}

		// Both stage conflicting writes.
		w1, _ := inv1.Open(ctx, pythonruntime.OpenRequest{Path: "/scratch/shared.txt", Flags: pythonruntime.OpenWrite | pythonruntime.OpenTruncate})
		_, _ = w1.Write([]byte("winner-1"))
		_ = w1.Close()

		w2, _ := inv2.Open(ctx, pythonruntime.OpenRequest{Path: "/scratch/shared.txt", Flags: pythonruntime.OpenWrite | pythonruntime.OpenTruncate})
		_, _ = w2.Write([]byte("loser-2"))
		_ = w2.Close()

		// inv1 settles first and wins; inv2 must fail with ErrRevisionConflict and preserve winner-1.
		if _, err := inv1.Settle(ctx, true); err != nil {
			t.Fatalf("inv1 Settle: %v", err)
		}
		if _, err := inv2.Settle(ctx, true); !errors.Is(err, ErrRevisionConflict) {
			t.Fatalf("inv2 Settle: got %v, want ErrRevisionConflict", err)
		}
		if got, ok := store.SavedBytes("scratch", "", "shared.txt"); !ok || string(got) != "winner-1" {
			t.Fatalf("scratch/shared.txt = %q (ok=%v), want winner-1", string(got), ok)
		}
	})
}
