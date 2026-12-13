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
