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

func TestOverlaySetTimesAndMultiRootHostPaths(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmp := t.TempDir()
	apiDir := filepath.Join(tmp, "api")
	webDir := filepath.Join(tmp, "web")
	outDir := filepath.Join(tmp, "output")
	for _, d := range []string{apiDir, webDir, outDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			testutil.FailErr(t, "create directory", err)
		}
	}
	if err := os.WriteFile(filepath.Join(apiDir, "@literal.txt"), []byte("at-bytes"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "trail "), []byte("space-bytes"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if err := os.WriteFile(filepath.Join(webDir, "note.txt"), []byte("web-bytes"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "ro.txt"), []byte("readonly"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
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

	targetTime := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	if errno := outAdapter.Utimens(ctx, "ro.txt", experimentalsys.UTIME_OMIT, targetTime.UnixNano(), true); errno != pythonruntime.ErrnoEROFS {
		t.Fatalf("utimens on read-only output: got %v, want EROFS", errno)
	}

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

	if errno := apiAdapter.Utimens(ctx, "@literal.txt", targetTime.UnixNano(), targetTime.UnixNano(), true); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("utimens @literal.txt: %v", errno)
	}
	stAfter, errno := apiAdapter.Stat(ctx, "@literal.txt")
	if errno != pythonruntime.ErrnoSuccess || !stAfter.ModTime.Equal(targetTime) {
		t.Fatalf("staged mtime = %v (errno=%v), want %v", stAfter.ModTime, errno, targetTime)
	}

	if stWeb, errno := webAdapter.Stat(ctx, "note.txt"); errno != pythonruntime.ErrnoSuccess || stWeb.Size != 9 {
		t.Fatalf("stat web/note.txt: st=%+v errno=%v", stWeb, errno)
	}

	report, err := publishChanges(ctx, overlay)
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if len(report.Published) != 1 || report.Published[0].Operation != "set_times" || report.Published[0].BytesWritten != 0 {
		t.Fatalf("unexpected settlement report: %+v", report.Published)
	}

	info, err := os.Stat(filepath.Join(apiDir, "@literal.txt"))
	testutil.FailErr(t, "stat path", err)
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
		testutil.FailErr(t, "write file", err)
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

	omitCtx := pythonruntime.WithParentOperationID(ctx, "op-both-omit-path")
	if errno := adapter.Utimens(omitCtx, "doc.txt", experimentalsys.UTIME_OMIT, experimentalsys.UTIME_OMIT, true); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("both-OMIT path Utimens: %v", errno)
	}
	f, errno := adapter.Open(pythonruntime.WithParentOperationID(ctx, "op-both-omit-fd"), pythonruntime.OpenRequest{Path: "doc.txt", Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open doc.txt: %v", errno)
	}
	ut, ok := f.(interface {
		Utimens(int64, int64) pythonruntime.Errno
	})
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
	report, err := publishChanges(ctx, overlay)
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

	t.Run("fd Utimens with OMIT atime plus no-follow symlink refusal", func(t *testing.T) {
		t.Parallel()
		verifyFdUtimensOmitAndNoFollow(t, ctx)
	})
	t.Run("metadata failure after content publication reports partial publication", func(t *testing.T) {
		t.Parallel()
		verifyMetadataFailureAfterContentPublication(t, ctx)
	})
}

func verifyFdUtimensOmitAndNoFollow(t *testing.T, ctx context.Context) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "target.txt"), []byte("v1"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if err := os.Symlink("target.txt", filepath.Join(dir, "link.txt")); err != nil {
		testutil.FailErr(t, "os.Symlink failed", err)
	}
	door := &testMutationDoor{rootDir: dir}
	store := NewHostDocumentStore([]HostRootConfig{{ID: "r1", Dir: dir}}, nil, door)
	overlay := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "omit-fd-nofollow",
		Store:       store,
		Roots:       []RootSpec{{ID: "r1", Label: "r1", GuestPath: filepath.ToSlash(dir), Default: true}},
	})
	adapter := overlay.ForRoot("r1", "")

	if errno := adapter.Utimens(ctx, "link.txt", time.Now().UnixNano(), experimentalsys.UTIME_OMIT, false); errno == pythonruntime.ErrnoSuccess {
		t.Fatalf("expected non-success for no-follow Utimens on symlink")
	}

	wantMtime := time.Date(2025, 8, 3, 9, 30, 0, 0, time.UTC)
	f, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "target.txt", Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open target.txt: %v", errno)
	}
	ut, ok := f.(interface {
		Utimens(int64, int64) pythonruntime.Errno
	})
	if !ok {
		t.Fatalf("expected overlay file to implement Utimens")
	}
	if errno := ut.Utimens(experimentalsys.UTIME_OMIT, wantMtime.UnixNano()); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("fd Utimens: %v", errno)
	}
	_ = f.Close()

	report, err := publishChanges(ctx, overlay)
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if len(report.Published) != 1 || report.Published[0].Operation != "set_times" || report.Published[0].BytesWritten != 0 {
		t.Fatalf("unexpected report: %+v", report.Published)
	}
	info, err := os.Stat(filepath.Join(dir, "target.txt"))
	testutil.FailErr(t, "stat path", err)
	if !info.ModTime().UTC().Equal(wantMtime) {
		t.Fatalf("disk mtime = %v, want %v", info.ModTime().UTC(), wantMtime)
	}
}

func verifyMetadataFailureAfterContentPublication(t *testing.T, ctx context.Context) {
	t.Helper()
	sub := t.TempDir()
	if err := os.WriteFile(filepath.Join(sub, "doc.txt"), []byte("before"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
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

	report, err := publishChanges(ctx, overlay)
	if err == nil {
		t.Fatal("expected settlement error when SetTimesPath fails after content write")
	}
	if len(report.Published) == 0 || report.Published[0].Target.RelPath != "doc.txt" {
		t.Fatalf("expected partial publication entry for content write, got %+v", report.Published)
	}
	gotBytes, readErr := os.ReadFile(filepath.Join(sub, "doc.txt"))
	if readErr != nil || string(gotBytes) != "after-content" {
		t.Fatalf("disk content = %q (err=%v), want after-content", string(gotBytes), readErr)
	}
}
