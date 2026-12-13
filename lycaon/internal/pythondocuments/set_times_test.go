package pythondocuments

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/pythonruntime"
	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
)

func TestOverlaySetTimesAndMultiRootHostPaths(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmp := t.TempDir()
	apiDir := filepath.Join(tmp, "api")
	webDir := filepath.Join(tmp, "web")
	outDir := filepath.Join(tmp, "output")
	for _, d := range []string{apiDir, webDir, outDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Include a literal "@" file and a trailing-space file to verify byte-exact preservation.
	if err := os.WriteFile(filepath.Join(apiDir, "@literal.txt"), []byte("at-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "trail "), []byte("space-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webDir, "note.txt"), []byte("web-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "ro.txt"), []byte("readonly"), 0o644); err != nil {
		t.Fatal(err)
	}

	door := &testMutationDoor{rootDir: apiDir}
	store := NewHostDocumentStore([]HostRootConfig{
		{ID: "api", Dir: apiDir},
		{ID: "web", Dir: webDir},
		{ID: "output", Dir: outDir, ReadOnly: true},
	}, nil, door)

	overlay := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "multi-root-times",
		Store:       store,
		Roots: []RootSpec{
			{ID: "api", Label: "api", GuestPath: filepath.ToSlash(apiDir), Default: true},
			{ID: "web", Label: "web", GuestPath: filepath.ToSlash(webDir)},
			{ID: "output", Label: "output", GuestPath: filepath.ToSlash(outDir), ReadOnly: true},
		},
	})

	apiAdapter := overlay.ForRoot("api", "")
	webAdapter := overlay.ForRoot("web", "")
	outAdapter := overlay.ForRoot("output", "")

	// Literal "@" and trailing-space files are readable through ForRoot.
	f1, errno := apiAdapter.Open(ctx, pythonruntime.OpenRequest{Path: "@literal.txt", Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open @literal.txt: %v", errno)
	}
	buf := make([]byte, 32)
	n, _ := f1.Read(buf)
	_ = f1.Close()
	if string(buf[:n]) != "at-bytes" {
		t.Fatalf("@literal.txt = %q, want at-bytes", string(buf[:n]))
	}

	f2, errno := apiAdapter.Open(ctx, pythonruntime.OpenRequest{Path: "trail ", Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open 'trail ': %v", errno)
	}
	n, _ = f2.Read(buf)
	_ = f2.Close()
	if string(buf[:n]) != "space-bytes" {
		t.Fatalf("'trail ' = %q, want space-bytes", string(buf[:n]))
	}

	// Read-only output refuses timestamp mutation.
	targetTime := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	if errno := outAdapter.Utimens(ctx, "ro.txt", experimentalsys.UTIME_OMIT, targetTime.UnixNano(), true); errno != pythonruntime.ErrnoEROFS {
		t.Fatalf("utimens on read-only output: got %v, want EROFS", errno)
	}

	// Distinct files have distinct stable (Dev, Inode) pairs.
	st1, errno := apiAdapter.Stat(ctx, "@literal.txt")
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("stat @literal.txt: %v", errno)
	}
	st2, errno := apiAdapter.Stat(ctx, "trail ")
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("stat 'trail ': %v", errno)
	}
	if st1.Inode == 0 || st2.Inode == 0 || (st1.Dev == st2.Dev && st1.Inode == st2.Inode) {
		t.Fatalf("expected distinct non-zero dev/ino, got (%d,%d) and (%d,%d)", st1.Dev, st1.Inode, st2.Dev, st2.Inode)
	}

	// Time-only update stages and settles via set_times with zero written bytes.
	if errno := apiAdapter.Utimens(ctx, "@literal.txt", targetTime.UnixNano(), targetTime.UnixNano(), true); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("utimens @literal.txt: %v", errno)
	}
	stAfter, errno := apiAdapter.Stat(ctx, "@literal.txt")
	if errno != pythonruntime.ErrnoSuccess || !stAfter.ModTime.Equal(targetTime) {
		t.Fatalf("staged mtime = %v (errno=%v), want %v", stAfter.ModTime, errno, targetTime)
	}

	// Sibling root readable via its own ForRoot adapter.
	if stWeb, errno := webAdapter.Stat(ctx, "note.txt"); errno != pythonruntime.ErrnoSuccess || stWeb.Size != 9 {
		t.Fatalf("stat web/note.txt: st=%+v errno=%v", stWeb, errno)
	}

	report, err := overlay.Settle(ctx, true)
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if len(report.Published) != 1 || report.Published[0].Operation != "set_times" || report.Published[0].BytesWritten != 0 {
		t.Fatalf("unexpected settlement report: %+v", report.Published)
	}

	// Verify committed mtime on disk.
	info, err := os.Stat(filepath.Join(apiDir, "@literal.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().UTC().Equal(targetTime) {
		t.Fatalf("disk mtime = %v, want %v", info.ModTime().UTC(), targetTime)
	}
}

type failingSetTimesDoor struct {
	testMutationDoor
	setTimesErr error
}

func (d *failingSetTimesDoor) SetTimesPath(ctx context.Context, req PublishSetTimesRequest) (PublishResult, error) {
	if d.setTimesErr != nil {
		return PublishResult{}, d.setTimesErr
	}
	return d.testMutationDoor.SetTimesPath(ctx, req)
}

func TestOverlaySetTimesBothOmitIsNoOpAndPreservesAttribution(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "doc.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	door := &testMutationDoor{rootDir: dir}
	store := NewHostDocumentStore([]HostRootConfig{{ID: "r1", Dir: dir}}, nil, door)
	evidence := NewEvidenceLog()
	overlay := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "omit-noop",
		Store:       store,
		Evidence:    evidence,
		Roots:       []RootSpec{{ID: "r1", Label: "r1", GuestPath: filepath.ToSlash(dir), Default: true}},
	})
	adapter := overlay.ForRoot("r1", "")

	explicitCtx := pythonruntime.WithParentOperationID(ctx, "op-explicit-times")
	explicitTime := time.Date(2025, 7, 2, 10, 0, 0, 0, time.UTC)
	if errno := adapter.Utimens(explicitCtx, "doc.txt", explicitTime.UnixNano(), explicitTime.UnixNano(), true); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("explicit Utimens: %v", errno)
	}

	setTimesEvents := func() []OverlayEventRecord {
		var out []OverlayEventRecord
		for _, ev := range evidence.OverlayEvents() {
			if ev.Operation == "set_times" {
				out = append(out, ev)
			}
		}
		return out
	}
	if evs := setTimesEvents(); len(evs) != 1 || evs[0].ParentOperationID != "op-explicit-times" {
		t.Fatalf("set_times events after explicit update = %+v, want 1 event attributed to op-explicit-times", evs)
	}

	// Both-OMIT by path with a distinct caller must remain a no-op after validation.
	omitCtx := pythonruntime.WithParentOperationID(ctx, "op-both-omit-path")
	if errno := adapter.Utimens(omitCtx, "doc.txt", experimentalsys.UTIME_OMIT, experimentalsys.UTIME_OMIT, true); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("both-OMIT path Utimens: %v", errno)
	}
	// Both-OMIT by open descriptor must also remain a no-op.
	f, errno := adapter.Open(pythonruntime.WithParentOperationID(ctx, "op-both-omit-fd"), pythonruntime.OpenRequest{Path: "doc.txt", Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open doc.txt: %v", errno)
	}
	ut, ok := f.(interface{ Utimens(int64, int64) pythonruntime.Errno })
	if !ok {
		t.Fatalf("expected overlay file to implement Utimens")
	}
	if errno := ut.Utimens(experimentalsys.UTIME_OMIT, experimentalsys.UTIME_OMIT); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("both-OMIT fd Utimens: %v", errno)
	}
	_ = f.Close()

	if evs := setTimesEvents(); len(evs) != 1 || evs[0].ParentOperationID != "op-explicit-times" {
		t.Fatalf("both-OMIT emitted extra set_times event or altered attribution: %+v", evs)
	}
	report, err := overlay.Settle(ctx, true)
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if len(report.Published) != 1 || report.Published[0].Operation != "set_times" || report.Published[0].BytesWritten != 0 {
		t.Fatalf("unexpected settlement report after both-OMIT no-op: %+v", report.Published)
	}
}

func TestOverlaySetTimesFdNoFollowAndPostContentFailure(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "target.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target.txt", filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}

	t.Run("fd Utimens with OMIT atime plus no-follow symlink refusal", func(t *testing.T) {
		door := &testMutationDoor{rootDir: dir}
		store := NewHostDocumentStore([]HostRootConfig{{ID: "r1", Dir: dir}}, nil, door)
		overlay := NewOverlayAdapter(OverlayConfig{
			ExecutionID: "omit-fd-nofollow",
			Store:       store,
			Roots:       []RootSpec{{ID: "r1", Label: "r1", GuestPath: filepath.ToSlash(dir), Default: true}},
		})
		adapter := overlay.ForRoot("r1", "")

		// No-follow on a symlink must not silently retarget target.txt.
		if errno := adapter.Utimens(ctx, "link.txt", time.Now().UnixNano(), experimentalsys.UTIME_OMIT, false); errno == pythonruntime.ErrnoSuccess {
			t.Fatalf("expected non-success for no-follow Utimens on symlink")
		}

		// Descriptor Utimens with explicit mtime and UTIME_OMIT atime.
		wantMtime := time.Date(2025, 8, 3, 9, 30, 0, 0, time.UTC)
		f, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "target.txt", Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open target.txt: %v", errno)
		}
		ut, ok := f.(interface{ Utimens(int64, int64) pythonruntime.Errno })
		if !ok {
			t.Fatalf("expected overlay file to implement Utimens")
		}
		if errno := ut.Utimens(experimentalsys.UTIME_OMIT, wantMtime.UnixNano()); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("fd Utimens: %v", errno)
		}
		_ = f.Close()

		report, err := overlay.Settle(ctx, true)
		if err != nil {
			t.Fatalf("Settle: %v", err)
		}
		if len(report.Published) != 1 || report.Published[0].Operation != "set_times" || report.Published[0].BytesWritten != 0 {
			t.Fatalf("unexpected report: %+v", report.Published)
		}
		info, err := os.Stat(filepath.Join(dir, "target.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().UTC().Equal(wantMtime) {
			t.Fatalf("disk mtime = %v, want %v", info.ModTime().UTC(), wantMtime)
		}
	})

	t.Run("metadata failure after content publication reports partial publication", func(t *testing.T) {
		sub := t.TempDir()
		if err := os.WriteFile(filepath.Join(sub, "doc.txt"), []byte("before"), 0o644); err != nil {
			t.Fatal(err)
		}
		door := &failingSetTimesDoor{
			testMutationDoor: testMutationDoor{rootDir: sub},
			setTimesErr:      os.ErrPermission,
		}
		store := NewHostDocumentStore([]HostRootConfig{{ID: "r1", Dir: sub}}, nil, door)
		overlay := NewOverlayAdapter(OverlayConfig{
			ExecutionID: "post-content-meta-fail",
			Store:       store,
			Roots:       []RootSpec{{ID: "r1", Label: "r1", GuestPath: filepath.ToSlash(sub), Default: true}},
		})
		adapter := overlay.ForRoot("r1", "")

		w, errno := adapter.Open(ctx, pythonruntime.OpenRequest{
			Path:  "doc.txt",
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open write doc.txt: %v", errno)
		}
		if _, errno := w.Write([]byte("after-content")); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("write: %v", errno)
		}
		_ = w.Close()

		wantMtime := time.Date(2025, 9, 4, 8, 0, 0, 0, time.UTC)
		if errno := adapter.Utimens(ctx, "doc.txt", experimentalsys.UTIME_OMIT, wantMtime.UnixNano(), true); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Utimens: %v", errno)
		}

		report, err := overlay.Settle(ctx, true)
		if err == nil {
			t.Fatal("expected settlement error when SetTimesPath fails after content write")
		}
		// Content publication succeeded and must be reported in Published.
		if len(report.Published) == 0 || report.Published[0].Target.RelPath != "doc.txt" {
			t.Fatalf("expected partial publication entry for content write, got %+v", report.Published)
		}
		gotBytes, readErr := os.ReadFile(filepath.Join(sub, "doc.txt"))
		if readErr != nil || string(gotBytes) != "after-content" {
			t.Fatalf("disk content = %q (err=%v), want after-content", string(gotBytes), readErr)
		}
	})

	t.Run("two read fds accumulate partial updates and stale fds cannot resurrect or mutate replacements", func(t *testing.T) {
		sub := t.TempDir()
		p := filepath.Join(sub, "multi.txt")
		if err := os.WriteFile(p, []byte("initial"), 0o644); err != nil {
			t.Fatal(err)
		}
		initAt := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
		initMt := time.Date(2024, 2, 3, 4, 5, 6, 0, time.UTC)
		if err := os.Chtimes(p, initAt, initMt); err != nil {
			t.Fatal(err)
		}

		door := &testMutationDoor{rootDir: sub}
		store := NewHostDocumentStore([]HostRootConfig{{ID: "r1", Dir: sub}}, nil, door)
		evidence := NewEvidenceLog()
		overlay := NewOverlayAdapter(OverlayConfig{
			ExecutionID: "fd-interleave",
			Store:       store,
			Evidence:    evidence,
			Roots:       []RootSpec{{ID: "r1", Label: "r1", GuestPath: filepath.ToSlash(sub), Default: true}},
		})
		adapter := overlay.ForRoot("r1", "")

		// Open two read fds before either edit.
		f1, errno := adapter.Open(pythonruntime.WithParentOperationID(ctx, "op-fd1"), pythonruntime.OpenRequest{Path: "multi.txt", Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open f1: %v", errno)
		}
		f2, errno := adapter.Open(pythonruntime.WithParentOperationID(ctx, "op-fd2"), pythonruntime.OpenRequest{Path: "multi.txt", Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open f2: %v", errno)
		}
		wantAt := time.Date(2025, 10, 1, 11, 0, 0, 0, time.UTC)
		wantMt := time.Date(2025, 10, 2, 12, 0, 0, 0, time.UTC)
		if errno := f1.(interface{ Utimens(int64, int64) pythonruntime.Errno }).Utimens(wantAt.UnixNano(), experimentalsys.UTIME_OMIT); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("f1 Utimens(atime): %v", errno)
		}
		if errno := f2.(interface{ Utimens(int64, int64) pythonruntime.Errno }).Utimens(experimentalsys.UTIME_OMIT, wantMt.UnixNano()); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("f2 Utimens(mtime): %v", errno)
		}
		// fstat through both already-open handles must observe the same live staged times.
		for name, h := range map[string]pythonruntime.GuestFile{"f1": f1, "f2": f2} {
			st, serr := h.Stat()
			if serr != pythonruntime.ErrnoSuccess {
				t.Fatalf("%s Stat: %v", name, serr)
			}
			if !st.AccessTime.Equal(wantAt) || !st.ModTime.Equal(wantMt) {
				t.Fatalf("%s Stat = (at=%v, mt=%v), want (%v, %v)", name, st.AccessTime, st.ModTime, wantAt, wantMt)
			}
		}
		_ = f2.Close()

		// Rename while f1 remains open: metadata stays with the object and f1 still resolves it.
		if rerr := adapter.Rename(ctx, "multi.txt", "multi-renamed.txt"); rerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename multi.txt -> multi-renamed.txt: %v", rerr)
		}
		stRen, serr := adapter.Stat(ctx, "multi-renamed.txt")
		if serr != pythonruntime.ErrnoSuccess || !stRen.AccessTime.Equal(wantAt) || !stRen.ModTime.Equal(wantMt) {
			t.Fatalf("renamed Stat = (at=%v, mt=%v, err=%v), want (%v, %v)", stRen.AccessTime, stRen.ModTime, serr, wantAt, wantMt)
		}
		// Open read handle f1 survives rename and can still fstat and update mtime on the renamed object.
		wantMtAfterRename := time.Date(2025, 10, 3, 13, 0, 0, 0, time.UTC)
		if errno := f1.(interface{ Utimens(int64, int64) pythonruntime.Errno }).Utimens(experimentalsys.UTIME_OMIT, wantMtAfterRename.UnixNano()); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("f1 Utimens across rename: %v", errno)
		}
		stF1Ren, serr := f1.Stat()
		if serr != pythonruntime.ErrnoSuccess || !stF1Ren.AccessTime.Equal(wantAt) || !stF1Ren.ModTime.Equal(wantMtAfterRename) {
			t.Fatalf("f1 Stat across rename = (at=%v, mt=%v, err=%v), want (%v, %v)", stF1Ren.AccessTime, stF1Ren.ModTime, serr, wantAt, wantMtAfterRename)
		}
		_ = f1.Close()

		// Separate file: read-open -> separate content write -> descriptor timestamp preserves both content and time.
		cwPath := filepath.Join(sub, "content_then_fdtime.txt")
		if err := os.WriteFile(cwPath, []byte("before"), 0o644); err != nil {
			t.Fatal(err)
		}
		cwRead, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "content_then_fdtime.txt", Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open cwRead: %v", errno)
		}
		w, errno := adapter.Open(pythonruntime.WithParentOperationID(ctx, "op-write"), pythonruntime.OpenRequest{
			Path:  "content_then_fdtime.txt",
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open write: %v", errno)
		}
		_, _ = w.Write([]byte("updated-body"))
		_ = w.Close()
		wantCwMt := time.Date(2025, 10, 4, 14, 0, 0, 0, time.UTC)
		if errno := cwRead.(interface{ Utimens(int64, int64) pythonruntime.Errno }).Utimens(experimentalsys.UTIME_OMIT, wantCwMt.UnixNano()); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("cwRead Utimens after content write: %v", errno)
		}
		_ = cwRead.Close()

		// Unlink of a newly created open file must not allow reinsertion via fd Utimens.
		createdW, errno := adapter.Open(ctx, pythonruntime.OpenRequest{
			Path:  "newly_created.txt",
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("create newly_created.txt: %v", errno)
		}
		_, _ = createdW.Write([]byte("ephemeral"))
		if uerr := adapter.Unlink(ctx, "newly_created.txt"); uerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("unlink newly_created.txt: %v", uerr)
		}
		if errno := createdW.(interface{ Utimens(int64, int64) pythonruntime.Errno }).Utimens(wantAt.UnixNano(), wantMt.UnixNano()); errno != pythonruntime.ErrnoENOENT {
			t.Fatalf("unlinked newly created fd Utimens = %v, want ENOENT", errno)
		}
		_ = createdW.Close()

		// Re-open read fd, then unlink -> stale fd must fail with ENOENT and not resurrect.
		if err := os.WriteFile(filepath.Join(sub, "ephemeral.txt"), []byte("gone"), 0o644); err != nil {
			t.Fatal(err)
		}
		staleDel, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "ephemeral.txt", Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open ephemeral: %v", errno)
		}
		if uerr := adapter.Unlink(ctx, "ephemeral.txt"); uerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("unlink ephemeral: %v", uerr)
		}
		if errno := staleDel.(interface{ Utimens(int64, int64) pythonruntime.Errno }).Utimens(wantAt.UnixNano(), wantMt.UnixNano()); errno != pythonruntime.ErrnoENOENT {
			t.Fatalf("stale fd after unlink = %v, want ENOENT", errno)
		}
		_ = staleDel.Close()

		// Re-open read fd, then unlink + recreate -> stale fd must fail with ENOENT and not mutate replacement.
		if err := os.WriteFile(filepath.Join(sub, "replaced.txt"), []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		staleRep, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "replaced.txt", Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open replaced: %v", errno)
		}
		if uerr := adapter.Unlink(ctx, "replaced.txt"); uerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("unlink replaced: %v", uerr)
		}
		repW, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "replaced.txt", Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("recreate replaced: %v", errno)
		}
		_, _ = repW.Write([]byte("new-replacement"))
		_ = repW.Close()
		if errno := staleRep.(interface{ Utimens(int64, int64) pythonruntime.Errno }).Utimens(wantAt.UnixNano(), wantMt.UnixNano()); errno != pythonruntime.ErrnoENOENT {
			t.Fatalf("stale fd after replace = %v, want ENOENT", errno)
		}
		_ = staleRep.Close()

		if _, err := overlay.Settle(ctx, true); err != nil {
			t.Fatalf("Settle: %v", err)
		}
		// Check actual settled timestamps on disk BEFORE reading file contents.
		renPath := filepath.Join(sub, "multi-renamed.txt")
		renInfo, err := os.Stat(renPath)
		if err != nil {
			t.Fatalf("stat multi-renamed.txt: %v", err)
		}
		if !renInfo.ModTime().UTC().Equal(wantMtAfterRename) {
			t.Fatalf("settled multi-renamed.txt mtime = %v, want %v", renInfo.ModTime().UTC(), wantMtAfterRename)
		}
		cwInfo, err := os.Stat(cwPath)
		if err != nil {
			t.Fatalf("stat content_then_fdtime.txt: %v", err)
		}
		if !cwInfo.ModTime().UTC().Equal(wantCwMt) {
			t.Fatalf("settled content_then_fdtime.txt mtime = %v, want %v", cwInfo.ModTime().UTC(), wantCwMt)
		}
		if _, err := os.Stat(filepath.Join(sub, "newly_created.txt")); !os.IsNotExist(err) {
			t.Fatalf("unlinked newly_created.txt was reinserted on disk: err=%v", err)
		}
		// Now verify contents.
		gotRen, err := os.ReadFile(renPath)
		if err != nil || string(gotRen) != "initial" {
			t.Fatalf("multi-renamed.txt body = %q (err=%v), want initial", string(gotRen), err)
		}
		gotCw, err := os.ReadFile(cwPath)
		if err != nil || string(gotCw) != "updated-body" {
			t.Fatalf("content_then_fdtime.txt body = %q (err=%v), want updated-body", string(gotCw), err)
		}
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("original multi.txt should have been renamed away: err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(sub, "ephemeral.txt")); !os.IsNotExist(err) {
			t.Fatalf("ephemeral.txt was resurrected: err=%v", err)
		}
		repBody, err := os.ReadFile(filepath.Join(sub, "replaced.txt"))
		if err != nil || string(repBody) != "new-replacement" {
			t.Fatalf("replaced.txt = %q (err=%v), want new-replacement", string(repBody), err)
		}
	})

	t.Run("chained rename A->B->C and rename-then-unlink preserve shared object identity", func(t *testing.T) {
		sub := t.TempDir()
		if err := os.WriteFile(filepath.Join(sub, "a.txt"), []byte("chain-a"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, "del_a.txt"), []byte("del-a"), 0o644); err != nil {
			t.Fatal(err)
		}
		door := &testMutationDoor{rootDir: sub}
		store := NewHostDocumentStore([]HostRootConfig{{ID: "r1", Dir: sub}}, nil, door)
		overlay := NewOverlayAdapter(OverlayConfig{
			ExecutionID: "chained-rename-identity",
			Store:       store,
			Roots:       []RootSpec{{ID: "r1", Label: "r1", GuestPath: filepath.ToSlash(sub), Default: true}},
		})
		adapter := overlay.ForRoot("r1", "")

		// Read-open A, rename A -> absent B, rename B -> absent C, recreate A, then fd Utimens on original handle.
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
		if errno := fa.(interface{ Utimens(int64, int64) pythonruntime.Errno }).Utimens(experimentalsys.UTIME_OMIT, wantMt.UnixNano()); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("fa Utimens after A->B->C: %v", errno)
		}
		_ = fa.Close()

		// Read-open del_a -> rename del_a -> del_b -> unlink del_b -> fd Utimens must fail ENOENT and not resurrect.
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
		if errno := fd.(interface{ Utimens(int64, int64) pythonruntime.Errno }).Utimens(experimentalsys.UTIME_OMIT, wantMt.UnixNano()); errno != pythonruntime.ErrnoENOENT {
			t.Fatalf("fd Utimens after rename+unlink = %v, want ENOENT", errno)
		}
		_ = fd.Close()

		if _, err := overlay.Settle(ctx, true); err != nil {
			t.Fatalf("Settle: %v", err)
		}
		// Check settled mtime on c.txt BEFORE reading contents.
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
	})

	t.Run("same-key rename, directory fd utimens with rmdir invalidation, and bounded readObjects lifetime", func(t *testing.T) {
		sub := t.TempDir()
		if err := os.WriteFile(filepath.Join(sub, "same.txt"), []byte("same-data"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(sub, "empty_dir"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(sub, "keep_dir"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, "seq.txt"), []byte("seq-data"), 0o644); err != nil {
			t.Fatal(err)
		}
		door := &testMutationDoor{rootDir: sub}
		store := NewHostDocumentStore([]HostRootConfig{{ID: "r1", Dir: sub}}, nil, door)
		overlay := NewOverlayAdapter(OverlayConfig{
			ExecutionID: "object-lifetime",
			Store:       store,
			Roots:       []RootSpec{{ID: "r1", Label: "r1", GuestPath: filepath.ToSlash(sub), Default: true}},
		})
		adapter := overlay.ForRoot("r1", "")

		// 1. Same-key rename(A, A) preserves live read binding; missing-source rename fails ENOENT.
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
		if errno := fSame.(interface{ Utimens(int64, int64) pythonruntime.Errno }).Utimens(experimentalsys.UTIME_OMIT, wantSameMt.UnixNano()); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("fSame Utimens after rename(A,A): %v", errno)
		}
		_ = fSame.Close()

		// 2. Directory read descriptor supports fd Utimens, and Rmdir invalidates open directory fd.
		dKeep, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "keep_dir", Flags: pythonruntime.OpenRead | pythonruntime.OpenDirectory})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open keep_dir: %v", errno)
		}
		wantDirMt := time.Date(2025, 11, 7, 11, 0, 0, 0, time.UTC)
		if errno := dKeep.(interface{ Utimens(int64, int64) pythonruntime.Errno }).Utimens(experimentalsys.UTIME_OMIT, wantDirMt.UnixNano()); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("dKeep Utimens: %v", errno)
		}
		_ = dKeep.Close()

		dEmpty, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "empty_dir", Flags: pythonruntime.OpenRead | pythonruntime.OpenDirectory})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open empty_dir: %v", errno)
		}
		if rerr := adapter.Rmdir(ctx, "empty_dir"); rerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("rmdir empty_dir: %v", rerr)
		}
		if errno := dEmpty.(interface{ Utimens(int64, int64) pythonruntime.Errno }).Utimens(experimentalsys.UTIME_OMIT, wantDirMt.UnixNano()); errno != pythonruntime.ErrnoENOENT {
			t.Fatalf("dEmpty Utimens after Rmdir = %v, want ENOENT", errno)
		}
		_ = dEmpty.Close()

		// 3. Sequential open/close releases readObjects; two handles with one close preserves live binding until promotion.
		s1, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "seq.txt", Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open s1: %v", errno)
		}
		_ = s1.Close()
		overlay.mu.Lock()
		if len(overlay.readObjects) != 0 {
			overlay.mu.Unlock()
			t.Fatalf("expected readObjects empty after closing all unstaged read handles, got %d", len(overlay.readObjects))
		}
		overlay.mu.Unlock()

		s2a, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "seq.txt", Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open s2a: %v", errno)
		}
		s2b, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "seq.txt", Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open s2b: %v", errno)
		}
		_ = s2a.Close()
		wantSeqMt := time.Date(2025, 11, 8, 12, 0, 0, 0, time.UTC)
		if errno := s2b.(interface{ Utimens(int64, int64) pythonruntime.Errno }).Utimens(experimentalsys.UTIME_OMIT, wantSeqMt.UnixNano()); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("s2b Utimens after s2a close: %v", errno)
		}
		_ = s2b.Close()

		if _, err := overlay.Settle(ctx, true); err != nil {
			t.Fatalf("Settle: %v", err)
		}
		for _, chk := range []struct {
			rel  string
			want time.Time
		}{
			{"same.txt", wantSameMt},
			{"keep_dir", wantDirMt},
			{"seq.txt", wantSeqMt},
		} {
			info, err := os.Stat(filepath.Join(sub, chk.rel))
			if err != nil {
				t.Fatalf("stat %s: %v", chk.rel, err)
			}
			if !info.ModTime().UTC().Equal(chk.want) {
				t.Fatalf("settled %s mtime = %v, want %v", chk.rel, info.ModTime().UTC(), chk.want)
			}
		}
	})

	t.Run("metadata and rename promotion detach shared snapshot before in-place write", func(t *testing.T) {
		sub := t.TempDir()
		if err := os.WriteFile(filepath.Join(sub, "meta.txt"), []byte("abcdef"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, "ren_src.txt"), []byte("123456"), 0o644); err != nil {
			t.Fatal(err)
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

		// Case 1: Utimens promotion followed by non-truncating in-place write within existing length.
		earlyMeta, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "meta.txt", Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open earlyMeta: %v", errno)
		}
		wantMetaMt := time.Date(2025, 11, 9, 10, 0, 0, 0, time.UTC)
		if errno := earlyMeta.(interface{ Utimens(int64, int64) pythonruntime.Errno }).Utimens(experimentalsys.UTIME_OMIT, wantMetaMt.UnixNano()); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("earlyMeta Utimens: %v", errno)
		}
		wMeta, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "meta.txt", Flags: pythonruntime.OpenWrite})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open wMeta: %v", errno)
		}
		if _, werr := wMeta.Write([]byte("Z")); werr != pythonruntime.ErrnoSuccess {
			t.Fatalf("wMeta.Write: %v", werr)
		}
		// Apply explicit timestamp again so both handles observe deterministic live mtime.
		wantMetaMt2 := time.Date(2025, 11, 9, 11, 0, 0, 0, time.UTC)
		if errno := wMeta.(interface{ Utimens(int64, int64) pythonruntime.Errno }).Utimens(experimentalsys.UTIME_OMIT, wantMetaMt2.UnixNano()); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("wMeta Utimens: %v", errno)
		}
		_ = wMeta.Close()

		// Old reader still sees original snapshot bytes and SeekEnd length, plus live updated metadata.
		endPos, serr := earlyMeta.SeekGuest(0, 2 /* io.SeekEnd */)
		if serr != pythonruntime.ErrnoSuccess || endPos != 6 {
			t.Fatalf("earlyMeta SeekEnd = (%d, %v), want (6, SUCCESS)", endPos, serr)
		}
		if _, serr := earlyMeta.SeekGuest(0, 0 /* io.SeekStart */); serr != pythonruntime.ErrnoSuccess {
			t.Fatalf("earlyMeta SeekStart: %v", serr)
		}
		buf := make([]byte, 16)
		n, rerr := earlyMeta.Read(buf)
		if rerr != pythonruntime.ErrnoSuccess || string(buf[:n]) != "abcdef" {
			t.Fatalf("earlyMeta Read = (%q, %v), want (%q, SUCCESS)", string(buf[:n]), rerr, "abcdef")
		}
		if st, serr := earlyMeta.Stat(); serr != pythonruntime.ErrnoSuccess || !st.ModTime.UTC().Equal(wantMetaMt2) {
			t.Fatalf("earlyMeta Stat mtime = %v (err=%v), want %v", st.ModTime.UTC(), serr, wantMetaMt2)
		}
		_ = earlyMeta.Close()

		// New reader sees updated bytes and live updated metadata.
		newMeta, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "meta.txt", Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open newMeta: %v", errno)
		}
		n, rerr = newMeta.Read(buf)
		if rerr != pythonruntime.ErrnoSuccess || string(buf[:n]) != "Zbcdef" {
			t.Fatalf("newMeta Read = (%q, %v), want (%q, SUCCESS)", string(buf[:n]), rerr, "Zbcdef")
		}
		if st, serr := newMeta.Stat(); serr != pythonruntime.ErrnoSuccess || !st.ModTime.UTC().Equal(wantMetaMt2) {
			t.Fatalf("newMeta Stat mtime = %v (err=%v), want %v", st.ModTime.UTC(), serr, wantMetaMt2)
		}
		_ = newMeta.Close()

		// Case 2: Rename promotion followed by non-truncating in-place write within existing length.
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
		if errno := earlyRen.(interface{ Utimens(int64, int64) pythonruntime.Errno }).Utimens(experimentalsys.UTIME_OMIT, wantRenMt.UnixNano()); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("earlyRen Utimens: %v", errno)
		}
		_ = wRen.Close()

		endPos, serr = earlyRen.SeekGuest(0, 2 /* io.SeekEnd */)
		if serr != pythonruntime.ErrnoSuccess || endPos != 6 {
			t.Fatalf("earlyRen SeekEnd = (%d, %v), want (6, SUCCESS)", endPos, serr)
		}
		if _, serr := earlyRen.SeekGuest(0, 0 /* io.SeekStart */); serr != pythonruntime.ErrnoSuccess {
			t.Fatalf("earlyRen SeekStart: %v", serr)
		}
		n, rerr = earlyRen.Read(buf)
		if rerr != pythonruntime.ErrnoSuccess || string(buf[:n]) != "123456" {
			t.Fatalf("earlyRen Read = (%q, %v), want (%q, SUCCESS)", string(buf[:n]), rerr, "123456")
		}
		if st, serr := earlyRen.Stat(); serr != pythonruntime.ErrnoSuccess || !st.ModTime.UTC().Equal(wantRenMt) {
			t.Fatalf("earlyRen Stat mtime = %v (err=%v), want %v", st.ModTime.UTC(), serr, wantRenMt)
		}
		_ = earlyRen.Close()

		newRen, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "ren_dst.txt", Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open newRen: %v", errno)
		}
		n, rerr = newRen.Read(buf)
		if rerr != pythonruntime.ErrnoSuccess || string(buf[:n]) != "923456" {
			t.Fatalf("newRen Read = (%q, %v), want (%q, SUCCESS)", string(buf[:n]), rerr, "923456")
		}
		if st, serr := newRen.Stat(); serr != pythonruntime.ErrnoSuccess || !st.ModTime.UTC().Equal(wantRenMt) {
			t.Fatalf("newRen Stat mtime = %v (err=%v), want %v", st.ModTime.UTC(), serr, wantRenMt)
		}
		_ = newRen.Close()
	})
}

func TestOverlayDirectoryModTimeAdvancesOnChildMutations(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "dir_a"), 0o755); err != nil {
		t.Fatalf("mkdir dir_a: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "dir_b"), 0o755); err != nil {
		t.Fatalf("mkdir dir_b: %v", err)
	}
	store := NewHostDocumentStore([]HostRootConfig{{ID: "ws", Dir: dir}}, nil, nil)
	// Fixed clock deliberately behind the host directory mtime.
	fixedNow := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	adapter := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "dir-mtime-advances",
		Store:       store,
		Roots:       []RootSpec{{ID: "ws", Label: "ws", GuestPath: filepath.ToSlash(dir), Default: true}},
		Now:         func() time.Time { return fixedNow },
	})
	ctx := context.Background()

	assertFloatGT := func(label string, after, before time.Time) {
		t.Helper()
		fa := float64(after.UnixNano()) / 1e9
		fb := float64(before.UnixNano()) / 1e9
		if !(fa > fb) {
			t.Fatalf("%s: float64 mtime %g (%v) not strictly greater than %g (%v)", label, fa, after, fb, before)
		}
	}

	rootFD, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: ".", Flags: pythonruntime.OpenRead | pythonruntime.OpenDirectory})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open root dir fd: %v", errno)
	}
	defer func() { _ = rootFD.Close() }()

	st0, errno := adapter.Stat(ctx, ".")
	if errno != pythonruntime.ErrnoSuccess || !st0.IsDir {
		t.Fatalf("initial Stat(.) = (%+v, %v)", st0, errno)
	}
	// Repeated reads remain stable.
	st0Repeat, errno := adapter.Stat(ctx, ".")
	if errno != pythonruntime.ErrnoSuccess || !st0Repeat.ModTime.Equal(st0.ModTime) {
		t.Fatalf("repeated Stat(.) drifted: %v vs %v (err=%v)", st0Repeat.ModTime, st0.ModTime, errno)
	}

	f, errno := adapter.Open(ctx, pythonruntime.OpenRequest{
		Path:  "helper_mod.py",
		Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("create helper_mod.py: %v", errno)
	}
	_ = f.Close()

	st1, errno := adapter.Stat(ctx, ".")
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Stat(.) after create: %v", errno)
	}
	assertFloatGT("create in root", st1.ModTime, st0.ModTime)
	if fdSt1, serr := rootFD.Stat(); serr != pythonruntime.ErrnoSuccess || !fdSt1.ModTime.Equal(st1.ModTime) {
		t.Fatalf("rootFD.Stat() after create = %v (err=%v), want %v", fdSt1.ModTime, serr, st1.ModTime)
	}
	// Repeated stat after mutation stays stable.
	if st1Repeat, serr := adapter.Stat(ctx, "."); serr != pythonruntime.ErrnoSuccess || !st1Repeat.ModTime.Equal(st1.ModTime) {
		t.Fatalf("repeated Stat(.) after create drifted: %v vs %v", st1Repeat.ModTime, st1.ModTime)
	}

	if errno := adapter.Rename(ctx, "helper_mod.py", "helper_mod2.py"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename: %v", errno)
	}
	st2, errno := adapter.Stat(ctx, ".")
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Stat(.) after rename: %v", errno)
	}
	assertFloatGT("rename in root", st2.ModTime, st1.ModTime)
	if fdSt2, serr := rootFD.Stat(); serr != pythonruntime.ErrnoSuccess || !fdSt2.ModTime.Equal(st2.ModTime) {
		t.Fatalf("rootFD.Stat() after rename = %v (err=%v), want %v", fdSt2.ModTime, serr, st2.ModTime)
	}

	if errno := adapter.Unlink(ctx, "helper_mod2.py"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("unlink: %v", errno)
	}
	st3, errno := adapter.Stat(ctx, ".")
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Stat(.) after unlink: %v", errno)
	}
	assertFloatGT("unlink in root", st3.ModTime, st2.ModTime)

	// Cross-directory rename advances both source and destination directories.
	stA0, _ := adapter.Stat(ctx, "dir_a")
	stB0, _ := adapter.Stat(ctx, "dir_b")
	fA, errno := adapter.Open(ctx, pythonruntime.OpenRequest{
		Path:  "dir_a/mod.py",
		Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("create dir_a/mod.py: %v", errno)
	}
	_ = fA.Close()
	stA1, _ := adapter.Stat(ctx, "dir_a")
	assertFloatGT("create in dir_a", stA1.ModTime, stA0.ModTime)
	if errno := adapter.Rename(ctx, "dir_a/mod.py", "dir_b/mod.py"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("cross-dir rename: %v", errno)
	}
	stA2, _ := adapter.Stat(ctx, "dir_a")
	stB1, _ := adapter.Stat(ctx, "dir_b")
	assertFloatGT("cross-dir rename source dir_a", stA2.ModTime, stA1.ModTime)
	assertFloatGT("cross-dir rename dest dir_b", stB1.ModTime, stB0.ModTime)

	// Directory deletion + recreation preserves distinct fd identity.
	if errno := adapter.Mkdir(ctx, "ephemeral", 0o755); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("mkdir ephemeral: %v", errno)
	}
	oldDirFD, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "ephemeral", Flags: pythonruntime.OpenRead | pythonruntime.OpenDirectory})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open ephemeral fd: %v", errno)
	}
	defer func() { _ = oldDirFD.Close() }()
	oldSt, _ := oldDirFD.Stat()
	if errno := adapter.Rmdir(ctx, "ephemeral"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rmdir ephemeral: %v", errno)
	}
	if errno := adapter.Mkdir(ctx, "ephemeral", 0o755); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("recreate ephemeral: %v", errno)
	}
	fE, errno := adapter.Open(ctx, pythonruntime.OpenRequest{
		Path:  "ephemeral/child.py",
		Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("create ephemeral/child.py: %v", errno)
	}
	_ = fE.Close()
	oldStAfter, _ := oldDirFD.Stat()
	newStAfter, _ := adapter.Stat(ctx, "ephemeral")
	if !oldStAfter.ModTime.Equal(oldSt.ModTime) {
		t.Fatalf("unlinked oldDirFD mtime mutated across recreation: %v vs %v", oldStAfter.ModTime, oldSt.ModTime)
	}
	if newStAfter.Inode == oldSt.Inode {
		t.Fatalf("recreated ephemeral dir reused old inode %d", oldSt.Inode)
	}

	// Host subdirectory with no open handle: create+unlink child, rename to fresh
	// dest AND rename over a previously touched empty directory; effective mtime
	// must move with the renamed directory and agree between path stat and fd stat.
	if err := os.MkdirAll(filepath.Join(dir, "ren_src"), 0o755); err != nil {
		t.Fatalf("mkdir ren_src: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "ren_dst"), 0o755); err != nil {
		t.Fatalf("mkdir ren_dst: %v", err)
	}
	for _, p := range []string{"ren_src/tmp.txt", "ren_dst/tmp.txt"} {
		fh, serr := adapter.Open(ctx, pythonruntime.OpenRequest{
			Path:  p,
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
		})
		if serr != pythonruntime.ErrnoSuccess {
			t.Fatalf("create %s: %v", p, serr)
		}
		_ = fh.Close()
		if uerr := adapter.Unlink(ctx, p); uerr != pythonruntime.ErrnoSuccess {
			t.Fatalf("unlink %s: %v", p, uerr)
		}
	}
	// Extra create+unlink in ren_dst so ren_dst has a distinct effective mtime from ren_src.
	fhDst, serr := adapter.Open(ctx, pythonruntime.OpenRequest{
		Path:  "ren_dst/extra.txt",
		Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
	})
	if serr != pythonruntime.ErrnoSuccess {
		t.Fatalf("create ren_dst/extra.txt: %v", serr)
	}
	_ = fhDst.Close()
	if uerr := adapter.Unlink(ctx, "ren_dst/extra.txt"); uerr != pythonruntime.ErrnoSuccess {
		t.Fatalf("unlink ren_dst/extra.txt: %v", uerr)
	}
	stSrcBefore, _ := adapter.Stat(ctx, "ren_src")
	stDstBefore, _ := adapter.Stat(ctx, "ren_dst")
	if stSrcBefore.ModTime.Equal(stDstBefore.ModTime) {
		t.Fatalf("expected distinct mtimes for ren_src and ren_dst, both %v", stSrcBefore.ModTime)
	}
	if rerr := adapter.Rename(ctx, "ren_src", "ren_moved"); rerr != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename ren_src -> ren_moved: %v", rerr)
	}
	stMoved, _ := adapter.Stat(ctx, "ren_moved")
	if !stMoved.ModTime.Equal(stSrcBefore.ModTime) {
		t.Fatalf("Stat(ren_moved) mtime = %v, want %v", stMoved.ModTime, stSrcBefore.ModTime)
	}
	movedFD, oerr := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "ren_moved", Flags: pythonruntime.OpenRead | pythonruntime.OpenDirectory})
	if oerr != pythonruntime.ErrnoSuccess {
		t.Fatalf("open ren_moved fd: %v", oerr)
	}
	if fdSt, ferr := movedFD.Stat(); ferr != pythonruntime.ErrnoSuccess || !fdSt.ModTime.Equal(stSrcBefore.ModTime) {
		t.Fatalf("ren_moved fd.Stat() mtime = %v (err=%v), want %v", fdSt.ModTime, ferr, stSrcBefore.ModTime)
	}
	_ = movedFD.Close()
	// Now replace the previously touched empty directory ren_dst with ren_moved.
	if rerr := adapter.Rename(ctx, "ren_moved", "ren_dst"); rerr != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename ren_moved -> ren_dst: %v", rerr)
	}
	stReplaced, _ := adapter.Stat(ctx, "ren_dst")
	if !stReplaced.ModTime.Equal(stSrcBefore.ModTime) {
		t.Fatalf("Stat(ren_dst) after replace = %v, want moved source mtime %v (not stale %v)", stReplaced.ModTime, stSrcBefore.ModTime, stDstBefore.ModTime)
	}
	replacedFD, oerr := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "ren_dst", Flags: pythonruntime.OpenRead | pythonruntime.OpenDirectory})
	if oerr != pythonruntime.ErrnoSuccess {
		t.Fatalf("open ren_dst fd: %v", oerr)
	}
	if fdSt, ferr := replacedFD.Stat(); ferr != pythonruntime.ErrnoSuccess || !fdSt.ModTime.Equal(stSrcBefore.ModTime) {
		t.Fatalf("ren_dst fd.Stat() after replace = %v (err=%v), want %v", fdSt.ModTime, ferr, stSrcBefore.ModTime)
	}
	_ = replacedFD.Close()
}
