package pythondocuments

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
)

func TestOverlayChainedRenameObjectIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sub := t.TempDir()
	if err := os.WriteFile(filepath.Join(sub, "a.txt"), []byte("chain-a"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if err := os.WriteFile(filepath.Join(sub, "del_a.txt"), []byte("del-a"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	door := &testMutationDoor{rootDir: sub}
	store := NewHostDocumentStore([]HostRootConfig{{ID: "r1", Dir: sub}}, nil, door)
	overlay := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "chained-rename-identity",
		Store:       store,
		Roots:       []RootSpec{{ID: "r1", Label: "r1", GuestPath: filepath.ToSlash(sub), Default: true}},
	})
	adapter := overlay.ForRoot("r1", "")

	fa, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "a.txt", Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open a.txt: %v", errno)
	}
	if rerr := adapter.Rename(ctx, "a.txt", "b.txt"); rerr != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename a->b: %v", rerr)
	}
	if rerr := adapter.Rename(ctx, "b.txt", "c.txt"); rerr != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename b->c: %v", rerr)
	}
	newA, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "a.txt", Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("recreate a.txt: %v", errno)
	}
	_, _ = newA.Write([]byte("fresh-a"))
	_ = newA.Close()

	wantMt := time.Date(2025, 11, 5, 15, 0, 0, 0, time.UTC)
	if errno := fa.(interface {
		Utimens(int64, int64) pythonruntime.Errno
	}).Utimens(experimentalsys.UTIME_OMIT, wantMt.UnixNano()); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("fa Utimens after A->B->C: %v", errno)
	}
	_ = fa.Close()

	fd, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "del_a.txt", Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open del_a.txt: %v", errno)
	}
	if rerr := adapter.Rename(ctx, "del_a.txt", "del_b.txt"); rerr != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename del_a->del_b: %v", rerr)
	}
	if uerr := adapter.Unlink(ctx, "del_b.txt"); uerr != pythonruntime.ErrnoSuccess {
		t.Fatalf("unlink del_b.txt: %v", uerr)
	}
	if errno := fd.(interface {
		Utimens(int64, int64) pythonruntime.Errno
	}).Utimens(experimentalsys.UTIME_OMIT, wantMt.UnixNano()); errno != pythonruntime.ErrnoENOENT {
		t.Fatalf("fd Utimens after rename+unlink = %v, want ENOENT", errno)
	}
	_ = fd.Close()

	if _, err := publishChanges(ctx, overlay); err != nil {
		t.Fatalf("Settle: %v", err)
	}
	cInfo, err := os.Stat(filepath.Join(sub, "c.txt"))
	if err != nil {
		t.Fatalf("stat c.txt: %v", err)
	}
	if !cInfo.ModTime().UTC().Equal(wantMt) {
		t.Fatalf("settled c.txt mtime = %v, want %v", cInfo.ModTime().UTC(), wantMt)
	}
	for _, absent := range []string{"b.txt", "del_a.txt", "del_b.txt"} {
		if _, err := os.Stat(filepath.Join(sub, absent)); !os.IsNotExist(err) {
			t.Fatalf("expected %s to remain absent, err=%v", absent, err)
		}
	}
	if got, err := os.ReadFile(filepath.Join(sub, "c.txt")); err != nil || string(got) != "chain-a" {
		t.Fatalf("c.txt = %q (err=%v), want chain-a", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Join(sub, "a.txt")); err != nil || string(got) != "fresh-a" {
		t.Fatalf("recreated a.txt = %q (err=%v), want fresh-a", string(got), err)
	}
}

func TestOverlaySameKeyRename(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sub := t.TempDir()
	if err := os.WriteFile(filepath.Join(sub, "same.txt"), []byte("same-data"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	door := &testMutationDoor{rootDir: sub}
	store := NewHostDocumentStore([]HostRootConfig{{ID: "r1", Dir: sub}}, nil, door)
	overlay := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "same-key-rename",
		Store:       store,
		Roots:       []RootSpec{{ID: "r1", Label: "r1", GuestPath: filepath.ToSlash(sub), Default: true}},
	})
	adapter := overlay.ForRoot("r1", "")

	if rerr := adapter.Rename(ctx, "missing.txt", "missing.txt"); rerr != pythonruntime.ErrnoENOENT {
		t.Fatalf("same-key rename on missing source = %v, want ENOENT", rerr)
	}
	fSame, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "same.txt", Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open same.txt: %v", errno)
	}
	if rerr := adapter.Rename(ctx, "same.txt", "same.txt"); rerr != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename(same.txt, same.txt): %v", rerr)
	}
	wantSameMt := time.Date(2025, 11, 6, 10, 0, 0, 0, time.UTC)
	if errno := fSame.(interface {
		Utimens(int64, int64) pythonruntime.Errno
	}).Utimens(experimentalsys.UTIME_OMIT, wantSameMt.UnixNano()); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("fSame Utimens after rename(A,A): %v", errno)
	}
	_ = fSame.Close()

	if _, err := publishChanges(ctx, overlay); err != nil {
		t.Fatalf("Settle: %v", err)
	}
	info, err := os.Stat(filepath.Join(sub, "same.txt"))
	if err != nil {
		t.Fatalf("stat same.txt: %v", err)
	}
	if !info.ModTime().UTC().Equal(wantSameMt) {
		t.Fatalf("settled same.txt mtime = %v, want %v", info.ModTime().UTC(), wantSameMt)
	}
}

func TestOverlayCowSnapshotDetachmentOnPromotion(t *testing.T) {
	t.Parallel()
	sub := t.TempDir()
	if err := os.WriteFile(filepath.Join(sub, "meta.txt"), []byte("abcdef"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if err := os.WriteFile(filepath.Join(sub, "ren_src.txt"), []byte("123456"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	door := &testMutationDoor{rootDir: sub}
	store := NewHostDocumentStore([]HostRootConfig{{ID: "r1", Dir: sub}}, nil, door)
	overlay := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "exec-cow-snapshot",
		Store:       store,
		Roots:       []RootSpec{{ID: "r1", Label: "r1", GuestPath: filepath.ToSlash(sub), Default: true}},
	})
	adapter := overlay.ForRoot("r1", "")
	ctx := pythonruntime.WithParentOperationID(context.Background(), "op-cow")

	earlyMeta, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "meta.txt", Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open earlyMeta: %v", errno)
	}
	wantMetaMt := time.Date(2025, 11, 9, 10, 0, 0, 0, time.UTC)
	if errno := earlyMeta.(interface {
		Utimens(int64, int64) pythonruntime.Errno
	}).Utimens(experimentalsys.UTIME_OMIT, wantMetaMt.UnixNano()); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("earlyMeta Utimens: %v", errno)
	}
	wMeta, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "meta.txt", Flags: pythonruntime.OpenWrite})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open wMeta: %v", errno)
	}
	if _, werr := wMeta.Write([]byte("Z")); werr != pythonruntime.ErrnoSuccess {
		t.Fatalf("wMeta.Write: %v", werr)
	}
	wantMetaMt2 := time.Date(2025, 11, 9, 11, 0, 0, 0, time.UTC)
	if errno := wMeta.(interface {
		Utimens(int64, int64) pythonruntime.Errno
	}).Utimens(experimentalsys.UTIME_OMIT, wantMetaMt2.UnixNano()); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("wMeta Utimens: %v", errno)
	}
	_ = wMeta.Close()

	assertCowHandleSnapshot(t, "earlyMeta", earlyMeta, "abcdef", wantMetaMt2)
	_ = earlyMeta.Close()
	newMeta, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "meta.txt", Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open newMeta: %v", errno)
	}
	assertCowHandleSnapshot(t, "newMeta", newMeta, "Zbcdef", wantMetaMt2)
	_ = newMeta.Close()

	earlyRen, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "ren_src.txt", Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open earlyRen: %v", errno)
	}
	if rerr := adapter.Rename(ctx, "ren_src.txt", "ren_dst.txt"); rerr != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename ren_src -> ren_dst: %v", rerr)
	}
	wRen, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "ren_dst.txt", Flags: pythonruntime.OpenWrite})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open wRen: %v", errno)
	}
	if _, werr := wRen.Write([]byte("9")); werr != pythonruntime.ErrnoSuccess {
		t.Fatalf("wRen.Write: %v", werr)
	}
	wantRenMt := time.Date(2025, 11, 9, 12, 0, 0, 0, time.UTC)
	if errno := earlyRen.(interface {
		Utimens(int64, int64) pythonruntime.Errno
	}).Utimens(experimentalsys.UTIME_OMIT, wantRenMt.UnixNano()); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("earlyRen Utimens: %v", errno)
	}
	_ = wRen.Close()

	assertCowHandleSnapshot(t, "earlyRen", earlyRen, "123456", wantRenMt)
	_ = earlyRen.Close()
	newRen, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "ren_dst.txt", Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open newRen: %v", errno)
	}
	assertCowHandleSnapshot(t, "newRen", newRen, "923456", wantRenMt)
	_ = newRen.Close()
}

func assertCowHandleSnapshot(t *testing.T, label string, h pythonruntime.GuestFile, wantBody string, wantMt time.Time) {
	t.Helper()
	endPos, serr := h.SeekGuest(0, 2 /* io.SeekEnd */)
	if serr != pythonruntime.ErrnoSuccess || endPos != int64(len(wantBody)) {
		t.Fatalf("%s SeekEnd = (%d, %v), want (%d, SUCCESS)", label, endPos, serr, len(wantBody))
	}
	if _, serr := h.SeekGuest(0, 0 /* io.SeekStart */); serr != pythonruntime.ErrnoSuccess {
		t.Fatalf("%s SeekStart: %v", label, serr)
	}
	buf := make([]byte, len(wantBody)+8)
	n, rerr := h.Read(buf)
	if rerr != pythonruntime.ErrnoSuccess || string(buf[:n]) != wantBody {
		t.Fatalf("%s Read = (%q, %v), want (%q, SUCCESS)", label, string(buf[:n]), rerr, wantBody)
	}
	if st, serr := h.Stat(); serr != pythonruntime.ErrnoSuccess || !st.ModTime.UTC().Equal(wantMt) {
		t.Fatalf("%s Stat mtime = %v (err=%v), want %v", label, st.ModTime.UTC(), serr, wantMt)
	}
}
