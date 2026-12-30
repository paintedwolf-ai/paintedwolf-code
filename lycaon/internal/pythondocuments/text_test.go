package pythondocuments

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
)

// Whatever happens to a file while it is read, its reader gets the text that was
// there at first or an error, and never holds more than one block of it.
func TestTextIsWhatWasReadAtFirst(t *testing.T) {
	const block = textBlockBytes
	for _, size := range []int{0, 1, block - 1, block, block + 1, 3*block + 7} {
		first := make([]byte, size)
		for i := range first {
			first[i] = byte(i*7 + i/block)
		}
		for name, event := range map[string]struct {
			change func(path string) error
			// lost marks a change to the very bytes that are read later.
			lost bool
		}{
			"nothing":  {func(string) error { return nil }, false},
			"appended": {func(path string) error { return writeAt(path, int64(size), []byte("more")) }, false},
			"replaced": {func(path string) error {
				return errors.Join(os.Remove(path), os.WriteFile(path, []byte("other"), 0o600))
			}, false},
			"deleted": {os.Remove, false},
			"edited":  {func(path string) error { return writeAt(path, int64(size/2), []byte("edit")) }, true},
			"emptied": {func(path string) error { return os.Truncate(path, 0) }, true},
		} {
			t.Run(fmt.Sprintf("%d/%s", size, name), func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "text")
				testutil.FailErr(t, "write", os.WriteFile(path, first, 0o600))
				reopen := func() (*os.File, error) {
					return fseffect.OpenRead(fseffect.Location{Root: dir, Rel: "text"})
				}
				f, err := reopen()
				testutil.FailErr(t, "open", err)
				text, sum, err := readFileText(t.Context(), f, reopen)
				testutil.FailErr(t, "read", err)
				defer func() { testutil.FailErr(t, "close", text.Close()) }()
				if sum != SHA256Hex(first) || text.Size() != int64(size) {
					t.Fatalf("%d bytes with sum %s", text.Size(), sum)
				}
				testutil.FailErr(t, name, event.change(path))
				changed := false
				for _, part := range []int{1, block / 3, block, 2*block + 5} {
					for off := 0; off <= size; off += max(part, size/5) {
						got := make([]byte, part)
						n, err := text.ReadAt(got, int64(off))
						if errors.Is(err, ErrTextChanged) {
							changed = true
						} else if want := first[off:min(off+part, size)]; err != nil && !errors.Is(err, io.EOF) || !bytes.Equal(got[:n], want) {
							t.Fatalf("%d bytes from %d: %d other ones, %v", part, off, n, err)
						}
						if len(text.block) > block {
							t.Fatalf("holds %d bytes", len(text.block))
						}
					}
				}
				if want := event.lost && size > block; changed != want {
					t.Fatalf("noticed a change: %t, want %t", changed, want)
				}
			})
		}
	}
}

func writeAt(path string, at int64, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteAt(data, at)
	return errors.Join(err, f.Close())
}

// A text of any length that is not in a file is read the same way.
func TestTextInMemory(t *testing.T) {
	want := bytes.Repeat([]byte("draft "), textBlockBytes/2)
	got, err := memoryText(want).Bytes()
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%d of %d bytes, %v", len(got), len(want), err)
	}
}

// Reading a Text beyond its cached block after Close returns os.ErrClosed
// instead of dereferencing a nil file handle.
func TestTextAfterCloseReturnsClosed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "large")
	testutil.FailErr(t, "write", os.WriteFile(path, make([]byte, textBlockBytes+1), 0o600))
	reopen := func() (*os.File, error) {
		return fseffect.OpenRead(fseffect.Location{Root: dir, Rel: "large"})
	}
	f, err := reopen()
	testutil.FailErr(t, "open", err)
	text, _, err := readFileText(t.Context(), f, reopen)
	testutil.FailErr(t, "read", err)
	testutil.FailErr(t, "close", text.Close())

	buf := make([]byte, 1)
	if _, err := text.ReadAt(buf, 0); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("ReadAt after Close = %v, want os.ErrClosed", err)
	}
	if err := text.Retain(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Retain after Close = %v, want os.ErrClosed", err)
	}
	if _, err := text.Bytes(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Bytes after Close = %v, want os.ErrClosed", err)
	}
}

type recordingDocumentStore struct {
	DocumentStore
	texts []*Text
}

func (s *recordingDocumentStore) ReadDocument(ctx context.Context, target pythonruntime.CanonicalTarget) (DocumentSnapshot, pythonruntime.Errno) {
	snap, errno := s.DocumentStore.ReadDocument(ctx, target)
	if snap.Text != nil {
		s.texts = append(s.texts, snap.Text)
	}
	return snap, errno
}

// A program holds a file of the project open no longer than it needs it.
func TestProgramGivesUpTheFilesItRead(t *testing.T) {
	dir := t.TempDir()
	const size = textBlockBytes + 1
	store := &recordingDocumentStore{
		DocumentStore: NewHostDocumentStore([]HostRootConfig{{ID: "r1", Dir: dir}}, nil, nil),
	}
	overlay := NewOverlayAdapter(OverlayConfig{
		Store: store, Roots: []RootSpec{{ID: "r1", Label: "r1", Default: true}},
	})
	files := overlay.ForRoot("r1", "")
	open := func(name string, flags pythonruntime.OpenFlags) pythonruntime.GuestFile {
		t.Helper()
		f, errno := files.Open(t.Context(), pythonruntime.OpenRequest{Path: name, Flags: flags})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open %s: %v", name, errno)
		}
		return f
	}
	for _, name := range []string{"read", "moved", "target", "changed", "unlinked", "exclusive", "notdir"} {
		testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, name), make([]byte, size), 0o600))
	}
	one, two := open("read", pythonruntime.OpenRead), open("read", pythonruntime.OpenRead)
	_ = one.Close()
	if n, errno := two.Read(make([]byte, 1)); n != 1 || errno != pythonruntime.ErrnoSuccess || len(overlay.texts) != 1 {
		t.Fatalf("read %d, %v, with %d files open", n, errno, len(overlay.texts))
	}
	_ = two.Close()
	if len(overlay.texts) != 0 {
		t.Fatalf("%d files stay open after the last reader", len(overlay.texts))
	}
	if errno := files.Unlink(t.Context(), "unlinked"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("unlink: %v", errno)
	}
	if _, errno := files.Open(t.Context(), pythonruntime.OpenRequest{Path: "exclusive", Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenExclusive}); errno != pythonruntime.ErrnoEEXIST {
		t.Fatalf("exclusive open: %v, want EEXIST", errno)
	}
	if _, errno := files.Open(t.Context(), pythonruntime.OpenRequest{Path: "notdir", Flags: pythonruntime.OpenRead | pythonruntime.OpenDirectory}); errno != pythonruntime.ErrnoENOTDIR {
		t.Fatalf("dir open on file: %v, want ENOTDIR", errno)
	}
	if len(overlay.texts) != 0 {
		t.Fatalf("%d files stay open after unlink and failed opens", len(overlay.texts))
	}
	for i, text := range store.texts {
		if _, err := text.Bytes(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("snapshot %d remained open after unlink/failed opens: %v", i, err)
		}
	}
	if errno := files.Rename(t.Context(), "moved", "target"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("move: %v", errno)
	}
	changed := open("changed", pythonruntime.OpenRead|pythonruntime.OpenWrite)
	var charged int64
	n, errno := changed.(pythonruntime.MeteredGuestFile).WriteMetered([]byte("x"), func(d int64) bool { charged += d; return true })
	if n != 1 || errno != pythonruntime.ErrnoSuccess || charged != size {
		t.Fatalf("write %d, %v, charged=%d want %d", n, errno, charged, size)
	}
	charged = 0
	if n, errno = changed.(pythonruntime.MeteredGuestFile).WriteMetered([]byte("y"), func(d int64) bool { charged += d; return true }); n != 1 || errno != pythonruntime.ErrnoSuccess || charged != 0 {
		t.Fatalf("second in-place write %d, %v, charged=%d want 0", n, errno, charged)
	}
	for _, change := range overlay.SnapshotMutations() {
		if want := map[string]int{"target": 0, "changed": size}[change.Target.RelPath]; len(change.Data) != want {
			t.Errorf("%s carries %d bytes, want %d", change.Target.RelPath, len(change.Data), want)
		}
	}
	overlay.Close()
	if len(overlay.texts) != 0 {
		t.Fatalf("%d files stay open after the program", len(overlay.texts))
	}
	for i, text := range store.texts {
		if _, err := text.Bytes(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("snapshot %d remained open after Close: %v", i, err)
		}
	}
}

// Growth through Truncate, Seek+Write, and Pwrite is reserved through the
// metered bridge before allocation, including sparse gaps and near-MaxInt64.
func TestMeteredBridgeFileGrowthLimits(t *testing.T) {
	const limit int64 = 4096
	for _, tc := range []struct {
		name      string
		op        func(experimentalsys.File) experimentalsys.Errno
		wantErrno experimentalsys.Errno
		wantStage int64
	}{
		{
			name:      "truncate_under_limit",
			op:        func(f experimentalsys.File) experimentalsys.Errno { return f.Truncate(limit) },
			wantErrno: 0, wantStage: limit,
		},
		{
			name:      "truncate_over_limit",
			op:        func(f experimentalsys.File) experimentalsys.Errno { return f.Truncate(limit + 1) },
			wantErrno: experimentalsys.EACCES, wantStage: 0,
		},
		{
			name:      "truncate_near_max_int64",
			op:        func(f experimentalsys.File) experimentalsys.Errno { return f.Truncate(math.MaxInt64 - 1) },
			wantErrno: experimentalsys.EACCES, wantStage: 0,
		},
		{
			name: "seek_write_under_limit",
			op: func(f experimentalsys.File) experimentalsys.Errno {
				if _, e := f.Seek(limit-4, io.SeekStart); e != 0 {
					return e
				}
				_, e := f.Write([]byte("abcd"))
				return e
			},
			wantErrno: 0, wantStage: limit,
		},
		{
			name: "seek_write_over_limit",
			op: func(f experimentalsys.File) experimentalsys.Errno {
				if _, e := f.Seek(limit-3, io.SeekStart); e != 0 {
					return e
				}
				_, e := f.Write([]byte("abcd"))
				return e
			},
			wantErrno: experimentalsys.EACCES, wantStage: 0,
		},
		{
			name: "seek_write_near_max_int64",
			op: func(f experimentalsys.File) experimentalsys.Errno {
				if _, e := f.Seek(math.MaxInt64-2, io.SeekStart); e != 0 {
					return e
				}
				_, e := f.Write([]byte("abcd"))
				return e
			},
			wantErrno: experimentalsys.EACCES, wantStage: 0,
		},
		{
			name: "pwrite_under_limit",
			op: func(f experimentalsys.File) experimentalsys.Errno {
				_, e := f.Pwrite([]byte("xy"), limit-2)
				return e
			},
			wantErrno: 0, wantStage: limit,
		},
		{
			name: "pwrite_over_limit",
			op: func(f experimentalsys.File) experimentalsys.Errno {
				_, e := f.Pwrite([]byte("xy"), limit-1)
				return e
			},
			wantErrno: experimentalsys.EACCES, wantStage: 0,
		},
		{
			name: "pwrite_near_max_int64",
			op: func(f experimentalsys.File) experimentalsys.Errno {
				_, e := f.Pwrite([]byte("xy"), math.MaxInt64-1)
				return e
			},
			wantErrno: experimentalsys.EACCES, wantStage: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			latch := pythonruntime.NewStopLatch(cancel)
			meter := pythonruntime.NewWorkMeter(0, 100, limit, latch)
			store := NewMemoryDocumentStore()
			overlay := NewOverlayAdapter(OverlayConfig{
				ExecutionID: "exec-growth-" + tc.name,
				Store:       store,
				Roots:       []RootSpec{{ID: "r1", Label: "app", GuestPath: "/app", Default: true}},
			})
			defer overlay.Close()
			wfs := pythonruntime.NewWorkspaceSysFS(pythonruntime.WorkspaceSysFSConfig{
				Context:     ctx,
				ExecutionID: "exec-growth-" + tc.name,
				Adapter:     overlay,
				Latch:       latch,
				Meter:       meter,
			})
			sf, errno := wfs.OpenFile("grow.bin", experimentalsys.O_RDWR|experimentalsys.O_CREAT, 0o644)
			if errno != 0 {
				t.Fatalf("OpenFile: %v", errno)
			}
			defer func() { _ = sf.Close() }()
			got := tc.op(sf)
			if got != tc.wantErrno {
				t.Fatalf("errno = %v, want %v", got, tc.wantErrno)
			}
			if meter.StagedBytes() != tc.wantStage {
				t.Fatalf("StagedBytes = %d, want %d", meter.StagedBytes(), tc.wantStage)
			}
			if tc.wantErrno == experimentalsys.EACCES && tc.name != "seek_write_near_max_int64" && tc.name != "pwrite_near_max_int64" {
				if !latch.Stopped() || latch.Stop().Code != policycode.PythonWorkLimitExceeded {
					t.Fatalf("expected PythonWorkLimitExceeded latch, got stopped=%t stop=%+v", latch.Stopped(), latch.Stop())
				}
			}
		})
	}
}

// Repeatedly opening a >1 MiB file, unlinking/renaming/replacing it, and
// closing the reader releases its descriptor immediately each time.
func TestRemovedRenamedReplacedReaderReleasesDescriptor(t *testing.T) {
	const size = textBlockBytes + 1
	for _, action := range []string{"unlink", "rename", "replace", "truncate_overlay"} {
		t.Run(action, func(t *testing.T) {
			dir := t.TempDir()
			store := &recordingDocumentStore{DocumentStore: NewHostDocumentStore([]HostRootConfig{{ID: "r", Dir: dir}}, nil, nil)}
			overlay := NewOverlayAdapter(OverlayConfig{
				ExecutionID: "exec-fd-" + action,
				Store:       store,
				Roots:       []RootSpec{{ID: "r", Label: "r", GuestPath: "/work", Default: true}},
			})
			defer overlay.Close()
			for i := range 32 {
				name := fmt.Sprintf("f-%d.bin", i)
				testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, name), make([]byte, size), 0o600))
				openFlags := pythonruntime.OpenRead
				if action == "truncate_overlay" {
					openFlags = pythonruntime.OpenRead | pythonruntime.OpenWrite
				}
				reader, errno := overlay.Open(t.Context(), pythonruntime.OpenRequest{Path: "/work/" + name, Flags: openFlags})
				if errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("iter %d open read: %v", i, errno)
				}
				readerText := store.texts[len(store.texts)-1]
				switch action {
				case "unlink":
					if errno := overlay.Unlink(t.Context(), "/work/"+name); errno != pythonruntime.ErrnoSuccess {
						t.Fatalf("iter %d unlink: %v", i, errno)
					}
				case "rename":
					src := fmt.Sprintf("src-%d.bin", i)
					testutil.FailErr(t, "write src", os.WriteFile(filepath.Join(dir, src), []byte("small"), 0o600))
					if errno := overlay.Rename(t.Context(), "/work/"+src, "/work/"+name); errno != pythonruntime.ErrnoSuccess {
						t.Fatalf("iter %d rename over open reader: %v", i, errno)
					}
				case "replace", "truncate_overlay":
					w, errno := overlay.Open(t.Context(), pythonruntime.OpenRequest{
						Path:  "/work/" + name,
						Flags: pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
					})
					if errno != pythonruntime.ErrnoSuccess {
						t.Fatalf("iter %d open write: %v", i, errno)
					}
					_ = w.Close()
				}
				if action != "truncate_overlay" {
					// Reader can still read its pinned bytes before closing.
					buf := make([]byte, 1)
					if n, errno := reader.Read(buf); n != 1 || errno != pythonruntime.ErrnoSuccess {
						t.Fatalf("iter %d read after %s: n=%d errno=%v", i, action, n, errno)
					}
				}
				_ = reader.Close()
				if len(overlay.texts) != 0 {
					t.Fatalf("iter %d after %s+Close: %d texts still open", i, action, len(overlay.texts))
				}
				if _, err := readerText.Bytes(); !errors.Is(err, os.ErrClosed) {
					t.Fatalf("iter %d after %s+Close: Text file still open (%v)", i, action, err)
				}
			}
		})
	}
}

func TestOverlayRenameOverOpenReadWriteAndUnlinkRenamedReleasesText(t *testing.T) {
	const size = textBlockBytes + 1

	t.Run("rename over open r+ overlay node releases text on close", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "write dst", os.WriteFile(filepath.Join(dir, "dst.txt"), make([]byte, size), 0o600))
		testutil.FailErr(t, "write src", os.WriteFile(filepath.Join(dir, "src.txt"), []byte("replacement"), 0o600))

		store := &recordingDocumentStore{DocumentStore: NewHostDocumentStore([]HostRootConfig{{ID: "r", Dir: dir}}, nil, nil)}
		overlay := NewOverlayAdapter(OverlayConfig{
			ExecutionID: "exec-d3-rw",
			Store:       store,
			Roots:       []RootSpec{{ID: "r", Label: "r", GuestPath: "/work", Default: true}},
		})
		defer overlay.Close()

		dst, errno := overlay.Open(t.Context(), pythonruntime.OpenRequest{
			Path:  "/work/dst.txt",
			Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open dst r+: %v", errno)
		}
		if errno := overlay.Rename(t.Context(), "/work/src.txt", "/work/dst.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename src -> dst: %v", errno)
		}
		if info, errno := dst.Stat(); errno != pythonruntime.ErrnoSuccess || info.Size != size {
			t.Fatalf("dst.Stat after rename = (%+v, %v), want size %d", info, errno, size)
		}
		buf := make([]byte, 1)
		if n, errno := dst.Read(buf); n != 1 || errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("dst.Read after rename = (%d, %v)", n, errno)
		}
		_ = dst.Close()
		if len(overlay.texts) != 0 {
			t.Fatalf("overlay.texts = %d after closing unlinked r+ handle, want 0", len(overlay.texts))
		}
	})

	t.Run("rename then unlink overlay node releases text immediately", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "write a", os.WriteFile(filepath.Join(dir, "a.txt"), make([]byte, size), 0o600))

		store := &recordingDocumentStore{DocumentStore: NewHostDocumentStore([]HostRootConfig{{ID: "r", Dir: dir}}, nil, nil)}
		overlay := NewOverlayAdapter(OverlayConfig{
			ExecutionID: "exec-d3-unlink",
			Store:       store,
			Roots:       []RootSpec{{ID: "r", Label: "r", GuestPath: "/work", Default: true}},
		})
		defer overlay.Close()

		if errno := overlay.Rename(t.Context(), "/work/a.txt", "/work/b.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename a -> b: %v", errno)
		}
		if errno := overlay.Unlink(t.Context(), "/work/b.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("unlink b: %v", errno)
		}
		if len(overlay.texts) != 0 {
			t.Fatalf("overlay.texts = %d after rename+unlink, want 0", len(overlay.texts))
		}
	})

	t.Run("absent file does not match unsaved absent editor draft", func(t *testing.T) {
		absentDisk := DocumentRevision{Absent: true, UnsavedDraft: false, Version: 0}
		unsavedNew := DocumentRevision{Absent: true, UnsavedDraft: true, Version: 2}
		if absentDisk.Matches(unsavedNew) {
			t.Fatalf("absent disk revision matched unsaved absent editor draft")
		}
		if unsavedNew.Matches(absentDisk) {
			t.Fatalf("unsaved absent editor draft matched absent disk revision")
		}
	})
}

func TestSecondOpenSeesChangedFileAndMatchingReceipt(t *testing.T) {
	firstBytes := bytes.Repeat([]byte("A"), textBlockBytes+17)
	secondBytes := bytes.Repeat([]byte("B"), textBlockBytes+29)
	firstSHA := SHA256Hex(firstBytes)
	secondSHA := SHA256Hex(secondBytes)

	for _, change := range []string{"replaced", "in_place"} {
		for _, closeOrder := range []string{"first_then_second", "second_then_first"} {
			t.Run(change+"/"+closeOrder, func(t *testing.T) {
				dir := t.TempDir()
				filePath := filepath.Join(dir, "doc.bin")
				testutil.FailErr(t, "write first", os.WriteFile(filePath, firstBytes, 0o600))

				ev := NewEvidenceLog()
				store := NewHostDocumentStore([]HostRootConfig{{ID: "r", Dir: dir}}, nil, nil)
				overlay := NewOverlayAdapter(OverlayConfig{
					ExecutionID: "exec-reread-" + change + "-" + closeOrder,
					Store:       store,
					Evidence:    ev,
					Roots:       []RootSpec{{ID: "r", Label: "r", GuestPath: "/work", Default: true}},
				})
				defer overlay.Close()

				r1, errno := overlay.Open(t.Context(), pythonruntime.OpenRequest{
					Path:  "/work/doc.bin",
					Flags: pythonruntime.OpenRead,
				})
				if errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("open r1: %v", errno)
				}

				if change == "replaced" {
					tmp := filepath.Join(dir, "doc.tmp")
					testutil.FailErr(t, "write tmp", os.WriteFile(tmp, secondBytes, 0o600))
					testutil.FailErr(t, "replace doc", os.Rename(tmp, filePath))
				} else {
					testutil.FailErr(t, "overwrite doc in place", os.WriteFile(filePath, secondBytes, 0o600))
				}

				r2, errno := overlay.Open(t.Context(), pythonruntime.OpenRequest{
					Path:  "/work/doc.bin",
					Flags: pythonruntime.OpenRead,
				})
				if errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("open r2: %v", errno)
				}

				buf1 := make([]byte, len(firstBytes))
				if n, errno := r1.Read(buf1); errno != pythonruntime.ErrnoSuccess || n != len(firstBytes) || !bytes.Equal(buf1, firstBytes) {
					if change == "replaced" {
						t.Fatalf("r1 read after replace: n=%d errno=%v match=%t", n, errno, bytes.Equal(buf1[:n], firstBytes))
					}
				}
				buf2 := make([]byte, len(secondBytes))
				if n, errno := r2.Read(buf2); errno != pythonruntime.ErrnoSuccess || n != len(secondBytes) || !bytes.Equal(buf2, secondBytes) {
					t.Fatalf("r2 read = (n=%d, errno=%v, match=%t), want secondBytes", n, errno, bytes.Equal(buf2[:n], secondBytes))
				}

				reads := ev.Reads()
				if len(reads) != 2 {
					t.Fatalf("expected 2 document read records, got %d", len(reads))
				}
				if reads[0].Revision.DiskSHA256 != firstSHA {
					t.Fatalf("read[0] sha = %s, want %s", reads[0].Revision.DiskSHA256, firstSHA)
				}
				if reads[1].Revision.DiskSHA256 != secondSHA {
					t.Fatalf("read[1] sha = %s, want %s", reads[1].Revision.DiskSHA256, secondSHA)
				}

				if closeOrder == "first_then_second" {
					_ = r1.Close()
					_ = r2.Close()
				} else {
					_ = r2.Close()
					_ = r1.Close()
				}
				if len(overlay.texts) != 0 {
					t.Fatalf("overlay.texts = %d after closing both readers, want 0", len(overlay.texts))
				}
			})
		}
	}

	t.Run("write after external replacement conflicts against earliest pin", func(t *testing.T) {
		store := NewMemoryDocumentStore()
		store.SetSaved("r", "", "doc.txt", []byte("first\n"), 0o644)
		overlay := NewOverlayAdapter(OverlayConfig{
			ExecutionID: "exec-write-conflict",
			Store:       store,
			Roots:       []RootSpec{{ID: "r", Label: "r", GuestPath: "/work", Default: true}},
		})
		defer overlay.Close()

		r1, errno := overlay.Open(t.Context(), pythonruntime.OpenRequest{Path: "/work/doc.txt", Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open r1: %v", errno)
		}
		defer func() { _ = r1.Close() }()

		store.ReplaceWithNewObject("r", "", "doc.txt", []byte("second\n"))

		w, errno := overlay.Open(t.Context(), pythonruntime.OpenRequest{
			Path:  "/work/doc.txt",
			Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open write: %v", errno)
		}
		if _, werr := w.Write([]byte("third\n")); werr != pythonruntime.ErrnoSuccess {
			t.Fatalf("write: %v", werr)
		}
		_ = w.Close()

		report, err := publishChanges(t.Context(), overlay)
		if !errors.Is(err, ErrRevisionConflict) {
			t.Fatalf("expected ErrRevisionConflict, got %v (report=%+v)", err, report)
		}
		got, ok := store.SavedBytes("r", "", "doc.txt")
		if !ok || string(got) != "second\n" {
			t.Fatalf("saved bytes = %q (%t), want %q", got, ok, "second\n")
		}
	})

	t.Run("replaced folder opens fresh readObjects node", func(t *testing.T) {
		dir := t.TempDir()
		sub := filepath.Join(dir, "sub")
		testutil.FailErr(t, "mkdir sub", os.Mkdir(sub, 0o755))

		store := NewHostDocumentStore([]HostRootConfig{{ID: "r", Dir: dir}}, nil, nil)
		overlay := NewOverlayAdapter(OverlayConfig{
			ExecutionID: "exec-dir-replace",
			Store:       store,
			Roots:       []RootSpec{{ID: "r", Label: "r", GuestPath: "/work", Default: true}},
		})
		defer overlay.Close()

		d1, errno := overlay.Open(t.Context(), pythonruntime.OpenRequest{Path: "/work/sub", Flags: pythonruntime.OpenRead | pythonruntime.OpenDirectory})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open dir d1: %v", errno)
		}
		other := filepath.Join(dir, "sub-other")
		testutil.FailErr(t, "mkdir other", os.Mkdir(other, 0o755))
		testutil.FailErr(t, "remove sub", os.Remove(sub))
		testutil.FailErr(t, "rename other to sub", os.Rename(other, sub))
		d2, errno := overlay.Open(t.Context(), pythonruntime.OpenRequest{Path: "/work/sub", Flags: pythonruntime.OpenRead | pythonruntime.OpenDirectory})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open dir d2: %v", errno)
		}
		if d1.(*overlayFile).node == d2.(*overlayFile).node {
			t.Fatal("expected replaced folder to open a fresh readObjects node")
		}
		_ = d1.Close()
		_ = d2.Close()
		overlay.mu.Lock()
		remaining := len(overlay.readObjects)
		overlay.mu.Unlock()
		if remaining != 0 {
			t.Fatalf("readObjects count after closing both dir handles = %d, want 0", remaining)
		}
	})
}

type cancelAfterFirstBlockReader struct {
	remaining         int
	canceled          bool
	cancel            context.CancelFunc
	readsAfterCancel  int
}

func (r *cancelAfterFirstBlockReader) Read(p []byte) (int, error) {
	if r.canceled {
		r.readsAfterCancel++
		return 0, io.EOF
	}
	n := min(len(p), r.remaining)
	for i := range n {
		p[i] = 'x'
	}
	r.remaining -= n
	if r.remaining == 0 {
		r.canceled = true
		r.cancel()
	}
	return n, nil
}

func TestReadFileTextStopsOnContextCancelAndBoundsGrowth(t *testing.T) {
	t.Run("canceling after first block reads zero further blocks", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "big.bin")
		testutil.FailErr(t, "write big", os.WriteFile(path, make([]byte, 2*textBlockBytes), 0o600))
		f, err := os.Open(path)
		testutil.FailErr(t, "open big", err)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := &cancelAfterFirstBlockReader{remaining: textBlockBytes, cancel: cancel}

		text, _, readErr := readFileTextBounded(ctx, r, f, nil, 2*textBlockBytes, true)
		if !errors.Is(readErr, context.Canceled) {
			t.Fatalf("readFileTextBounded err = %v, want context.Canceled", readErr)
		}
		if text != nil {
			t.Fatalf("expected nil Text on cancel, got %+v", text)
		}
		if r.readsAfterCancel != 0 {
			t.Fatalf("blocks read after cancel = %d, want 0", r.readsAfterCancel)
		}
		if _, err := f.Read(make([]byte, 1)); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("expected file closed on cancel, got %v", err)
		}
	})

	t.Run("canceled open records no document read", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "a.bin"), make([]byte, textBlockBytes+1), 0o600))
		ev := NewEvidenceLog()
		store := NewHostDocumentStore([]HostRootConfig{{ID: "r", Dir: dir}}, nil, nil)
		overlay := NewOverlayAdapter(OverlayConfig{
			ExecutionID: "exec-cancel-open",
			Store:       store,
			Evidence:    ev,
			Roots:       []RootSpec{{ID: "r", Label: "r", GuestPath: "/work", Default: true}},
		})
		defer overlay.Close()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, errno := overlay.Open(ctx, pythonruntime.OpenRequest{Path: "/work/a.bin", Flags: pythonruntime.OpenRead}); errno == pythonruntime.ErrnoSuccess {
			t.Fatalf("expected canceled Open to fail")
		}
		if reads := ev.Reads(); len(reads) != 0 {
			t.Fatalf("expected 0 document reads on canceled open, got %d", len(reads))
		}
	})

	t.Run("regular file shrinking at block boundary returns ErrTextChanged", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "shrink-boundary.bin")
		testutil.FailErr(t, "write 1 block", os.WriteFile(path, bytes.Repeat([]byte("a"), textBlockBytes), 0o600))
		f, err := os.Open(path)
		testutil.FailErr(t, "open", err)

		text, _, readErr := readFileTextBounded(t.Context(), f, f, nil, 2*textBlockBytes, true)
		if !errors.Is(readErr, ErrTextChanged) {
			t.Fatalf("readFileTextBounded err = %v, want ErrTextChanged", readErr)
		}
		if text != nil {
			t.Fatalf("expected nil Text on boundary shrink, got %+v", text)
		}
	})

	t.Run("regular file shrinking mid-block returns ErrTextChanged", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "shrink-mid.bin")
		testutil.FailErr(t, "write 1.5 blocks", os.WriteFile(path, bytes.Repeat([]byte("b"), textBlockBytes+textBlockBytes/2), 0o600))
		f, err := os.Open(path)
		testutil.FailErr(t, "open", err)

		text, _, readErr := readFileTextBounded(t.Context(), f, f, nil, 2*textBlockBytes, true)
		if !errors.Is(readErr, ErrTextChanged) {
			t.Fatalf("readFileTextBounded err = %v, want ErrTextChanged", readErr)
		}
		if text != nil {
			t.Fatalf("expected nil Text on mid-block shrink, got %+v", text)
		}
	})
}

func TestRenameAndUtimensHoldNoDescriptorsOrBlocksWithoutOpenHandle(t *testing.T) {
	dir := t.TempDir()
	body := bytes.Repeat([]byte("z"), textBlockBytes+64)
	const count = 1000
	for i := range count {
		name := filepath.Join(dir, fmt.Sprintf("f-%04d.bin", i))
		testutil.FailErr(t, "seed file", os.WriteFile(name, body, 0o600))
	}

	store := NewHostDocumentStore([]HostRootConfig{{ID: "r", Dir: dir}}, nil, nil)
	overlay := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "exec-1000-rename-utimens",
		Store:       store,
		Roots:       []RootSpec{{ID: "r", Label: "r", GuestPath: "/work", Default: true}},
	})
	defer overlay.Close()
	ctx := t.Context()

	assertNoneHeld := func(label string) {
		t.Helper()
		overlay.mu.Lock()
		defer overlay.mu.Unlock()
		if len(overlay.texts) != 0 {
			t.Fatalf("%s: len(overlay.texts) = %d, want 0", label, len(overlay.texts))
		}
		for k, n := range overlay.overlay {
			if n.text != nil {
				n.text.mu.Lock()
				hasFile := n.text.file != nil
				hasBlock := n.text.block != nil
				n.text.mu.Unlock()
				if hasFile || hasBlock {
					t.Fatalf("%s: node %s still holds file=%v block=%v", label, k.RelPath, hasFile, hasBlock)
				}
			}
		}
	}

	// Rename 1,000 multi-block files: no descriptors or cached blocks held.
	for i := range count {
		src := fmt.Sprintf("/work/f-%04d.bin", i)
		dst := fmt.Sprintf("/work/m-%04d.bin", i)
		if errno := overlay.Rename(ctx, src, dst); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename %s->%s: %v", src, dst, errno)
		}
	}
	assertNoneHeld("after 1000 renames")

	// Set times on 1,000 multi-block files: no descriptors or blocks held.
	ts := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC).UnixNano()
	for i := range count {
		name := fmt.Sprintf("/work/m-%04d.bin", i)
		if errno := overlay.Utimens(ctx, name, ts, ts, true); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("utimens %s: %v", name, errno)
		}
	}
	assertNoneHeld("after 1000 utimens")

	// Reading one of the renamed files returns its exact content and releases on close.
	f, errno := overlay.Open(ctx, pythonruntime.OpenRequest{Path: "/work/m-0000.bin", Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open renamed m-0000.bin: %v", errno)
	}
	got := readAllGuest(t, f)
	if !bytes.Equal(got, body) {
		t.Fatalf("read renamed m-0000.bin len=%d, want %d", len(got), len(body))
	}
	_ = f.Close()
	assertNoneHeld("after reading and closing m-0000.bin")

	// External modification of a renamed file's backing disk file causes an error on read.
	changed := bytes.Repeat([]byte("X"), textBlockBytes+64)
	testutil.FailErr(t, "external overwrite f-0001.bin", os.WriteFile(filepath.Join(dir, "f-0001.bin"), changed, 0o600))
	f2, errno := overlay.Open(ctx, pythonruntime.OpenRequest{Path: "/work/m-0001.bin", Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open renamed m-0001.bin: %v", errno)
	}
	buf := make([]byte, 128)
	if _, rerrno := f2.Read(buf); rerrno == pythonruntime.ErrnoSuccess {
		t.Fatal("expected error reading externally modified renamed file, got success")
	}
	_ = f2.Close()
	assertNoneHeld("after failed read of m-0001.bin")

	// File opened with r+, renamed while open, then closed: nothing held afterward.
	rwPath := filepath.Join(dir, "rw.bin")
	testutil.FailErr(t, "seed rw.bin", os.WriteFile(rwPath, body, 0o600))
	fRW, errno := overlay.Open(ctx, pythonruntime.OpenRequest{Path: "/work/rw.bin", Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open r+ rw.bin: %v", errno)
	}
	if errno := overlay.Rename(ctx, "/work/rw.bin", "/work/rw-moved.bin"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename open rw.bin: %v", errno)
	}
	_ = fRW.Close()
	assertNoneHeld("after r+ open, rename, close")
}

type unreadableReadStore struct {
	DocumentStore
	failRead map[string]pythonruntime.Errno
}

func (s *unreadableReadStore) ReadDocument(ctx context.Context, target pythonruntime.CanonicalTarget) (DocumentSnapshot, pythonruntime.Errno) {
	if errno, ok := s.failRead[target.RelPath]; ok {
		return DocumentSnapshot{Target: target}, errno
	}
	return s.DocumentStore.ReadDocument(ctx, target)
}

func TestUnreadableContentRefusesDeleteRenameAndReplaceWithoutMutation(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "seed bad.txt", os.WriteFile(filepath.Join(dir, "bad.txt"), []byte("secret\n"), 0o600))
	testutil.FailErr(t, "seed good.txt", os.WriteFile(filepath.Join(dir, "good.txt"), []byte("good\n"), 0o600))

	baseStore := NewHostDocumentStore([]HostRootConfig{{ID: "r", Dir: dir}}, nil, nil)
	store := &unreadableReadStore{
		DocumentStore: baseStore,
		failRead:      map[string]pythonruntime.Errno{"bad.txt": pythonruntime.ErrnoEIO},
	}
	overlay := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "exec-unreadable",
		Store:       store,
		Roots:       []RootSpec{{ID: "r", Label: "r", GuestPath: "/work", Default: true}},
	})
	defer overlay.Close()
	ctx := t.Context()

	// Unlink unreadable file -> EIO, no tombstone, state unchanged.
	if errno := overlay.Unlink(ctx, "/work/bad.txt"); errno != pythonruntime.ErrnoEIO {
		t.Fatalf("Unlink(bad.txt) = %v, want EIO", errno)
	}
	if len(overlay.SnapshotMutations()) != 0 {
		t.Fatalf("expected 0 mutations after failed Unlink, got %+v", overlay.SnapshotMutations())
	}

	// Rename unreadable source -> EIO, state unchanged.
	if errno := overlay.Rename(ctx, "/work/bad.txt", "/work/out.txt"); errno != pythonruntime.ErrnoEIO {
		t.Fatalf("Rename(bad.txt->out.txt) = %v, want EIO", errno)
	}
	if len(overlay.SnapshotMutations()) != 0 {
		t.Fatalf("expected 0 mutations after failed Rename source, got %+v", overlay.SnapshotMutations())
	}

	// Rename readable source onto unreadable existing target -> EIO, state unchanged.
	if errno := overlay.Rename(ctx, "/work/good.txt", "/work/bad.txt"); errno != pythonruntime.ErrnoEIO {
		t.Fatalf("Rename(good.txt->bad.txt) = %v, want EIO", errno)
	}
	if len(overlay.SnapshotMutations()) != 0 {
		t.Fatalf("expected 0 mutations after failed Rename target, got %+v", overlay.SnapshotMutations())
	}

	// Replace unreadable file via Open(O_WRONLY|O_CREAT|O_TRUNC) -> EIO, state unchanged.
	if _, errno := overlay.Open(ctx, pythonruntime.OpenRequest{
		Path:  "/work/bad.txt",
		Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
	}); errno != pythonruntime.ErrnoEIO {
		t.Fatalf("Open replace bad.txt = %v, want EIO", errno)
	}
	if len(overlay.SnapshotMutations()) != 0 {
		t.Fatalf("expected 0 mutations after failed Replace, got %+v", overlay.SnapshotMutations())
	}

	// pinnedBase must distinguish missing pin from absent file.
	if rev, ok := overlay.Pins().pinnedBase(pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r", RelPath: "never-pinned.txt"}); ok || rev.Absent {
		t.Fatalf("pinnedBase(never-pinned) = (%+v, %v), want (zero, false)", rev, ok)
	}
}

func TestTextLifecycleRuleInvariants(t *testing.T) {
	const block = textBlockBytes
	sizes := []int{0, 1, block - 1, block, block + 1, 2 * block}
	rng := rand.New(rand.NewSource(2026122601))

	for _, size := range sizes {
		t.Run(fmt.Sprintf("size_%d", size), func(t *testing.T) {
			root := t.TempDir()
			outside := t.TempDir()
			outsideFile := filepath.Join(outside, "escape.bin")
			testutil.FailErr(t, "seed outside", os.WriteFile(outsideFile, []byte("escaped"), 0o600))

			first := make([]byte, size)
			for i := range first {
				first[i] = byte((i*13 + size) % 251)
			}
			rel := "doc.bin"
			abs := filepath.Join(root, rel)
			testutil.FailErr(t, "seed doc", os.WriteFile(abs, first, 0o600))

			reopen := func() (*os.File, error) {
				return fseffect.OpenRead(fseffect.Location{Root: root, Rel: rel})
			}
			f, err := reopen()
			testutil.FailErr(t, "open initial", err)
			txt, sum, err := readFileText(t.Context(), f, reopen)
			testutil.FailErr(t, "readFileText", err)
			if sum != SHA256Hex(first) || txt.Size() != int64(size) {
				t.Fatalf("initial sum/size mismatch: size=%d want=%d", txt.Size(), size)
			}

			// Exercise state transitions: retain, read, release, external replacements
			// (shorter file, escaping symlink, FIFO/pipe), and final close.
			activeRefs := 1
			closed := false
			mutated := false

			checkInvariants := func(stepLabel string) {
				t.Helper()
				txt.mu.Lock()
				st, hasFile, hasBlock := txt.state, txt.file != nil, txt.block != nil
				txt.mu.Unlock()
				if closed {
					if st != textClosed || hasFile || hasBlock {
						t.Fatalf("%s: closed state=%v hasFile=%v hasBlock=%v", stepLabel, st, hasFile, hasBlock)
					}
					if _, rerr := txt.ReadAt(make([]byte, 1), 0); !errors.Is(rerr, os.ErrClosed) {
						t.Fatalf("%s: ReadAt after Close = %v, want os.ErrClosed", stepLabel, rerr)
					}
					if rerr := txt.Retain(); !errors.Is(rerr, os.ErrClosed) {
						t.Fatalf("%s: Retain after Close = %v, want os.ErrClosed", stepLabel, rerr)
					}
					return
				}
				if activeRefs == 0 {
					if st != textReleased || hasFile || hasBlock {
						t.Fatalf("%s: released state=%v hasFile=%v hasBlock=%v, want released with no file/block", stepLabel, st, hasFile, hasBlock)
					}
				}
			}

			// Run random retain/release/read steps while intact.
			for step := 0; step < 18; step++ {
				switch rng.Intn(4) {
				case 0: // retain
					testutil.FailErr(t, "retain", txt.Retain())
					activeRefs++
				case 1: // release
					if activeRefs > 0 {
						testutil.FailErr(t, "release", txt.Release())
						activeRefs--
					}
				case 2, 3: // read slice
					off := int64(0)
					if size > 0 {
						off = int64(rng.Intn(size))
					}
					nWant := min(64, size-int(off))
					buf := make([]byte, max(1, nWant))
					n, rerr := txt.ReadAt(buf, off)
					if activeRefs == 0 {
						if !errors.Is(rerr, os.ErrClosed) {
							t.Fatalf("step %d ReadAt while released = %v, want os.ErrClosed", step, rerr)
						}
						break
					}
					if rerr != nil && !errors.Is(rerr, io.EOF) {
						t.Fatalf("step %d ReadAt(%d) unexpected err: %v", step, off, rerr)
					}
					if !bytes.Equal(buf[:n], first[off:off+int64(n)]) {
						t.Fatalf("step %d ReadAt(%d) bytes mismatch", step, off)
					}
				}
				checkInvariants(fmt.Sprintf("intact-step-%d", step))
			}

			// Release all active users -> must hold neither FD nor block regardless of size!
			for activeRefs > 0 {
				testutil.FailErr(t, "release all", txt.Release())
				activeRefs--
			}
			checkInvariants("all-released")

			// Open (Retain) then externally replace or delete BEFORE first ReadAt:
			// because Retain already opened the backing FD, reading still returns
			// the bytes of the first reading.
			if size > 0 {
				verifyOpenBeforeExternalMutation(t, txt, abs, first, size, &activeRefs, checkInvariants)
			}

			// External replacement cases while released (Retain opens via fseffect rules).
			for _, kind := range []string{"delete", "shorter", "symlink", "pipe"} {
				if size == 0 {
					continue
				}
				if kind == "pipe" && runtime.GOOS == "windows" {
					continue
				}
				_ = os.Remove(abs)
				switch kind {
				case "delete":
					// Leave abs absent.
				case "shorter":
					testutil.FailErr(t, "write shorter", os.WriteFile(abs, make([]byte, max(0, size-1)), 0o600))
				case "symlink":
					testutil.FailErr(t, "symlink outside", os.Symlink(outsideFile, abs))
				case "pipe":
					testutil.FailErr(t, "mkfifo", syscall.Mkfifo(abs, 0o600))
				}
				mutated = true
				retErr := txt.Retain()
				if kind == "delete" || kind == "symlink" || kind == "pipe" {
					if !errors.Is(retErr, ErrTextChanged) {
						t.Fatalf("Retain after external %s = %v, want ErrTextChanged", kind, retErr)
					}
					// Failed Retain must leave refcount and released state unchanged.
					checkInvariants("after-failed-retain-" + kind)
					continue
				}
				testutil.FailErr(t, "retain after "+kind, retErr)
				activeRefs++
				buf := make([]byte, 1)
				if _, rerr := txt.ReadAt(buf, 0); !errors.Is(rerr, ErrTextChanged) {
					t.Fatalf("ReadAt after external %s = %v, want ErrTextChanged", kind, rerr)
				}
				testutil.FailErr(t, "release after "+kind, txt.Release())
				activeRefs--
				checkInvariants("after-" + kind)
			}
			_ = mutated

			// Final Close -> permanent closed state.
			testutil.FailErr(t, "close", txt.Close())
			closed = true
			activeRefs = 0
			checkInvariants("final-close")

			// First-reading consistency: changed handle stamp triggers block
			// verification (growing/chmod succeed with initial bytes; overwrites fail).
			if size > textBlockBytes {
				verifyFirstReadStampChanges(t, root, size)
			}
		})
	}
}

func verifyOpenBeforeExternalMutation(t *testing.T, txt *Text, abs string, first []byte, size int, activeRefs *int, checkInvariants func(string)) {
	t.Helper()
	for _, kind := range []string{"replace", "delete"} {
		testutil.FailErr(t, "restore before "+kind, os.WriteFile(abs, first, 0o600))
		testutil.FailErr(t, "retain before "+kind, txt.Retain())
		*activeRefs++
		testutil.FailErr(t, "remove for "+kind, os.Remove(abs))
		if kind == "replace" {
			testutil.FailErr(t, "write replacement", os.WriteFile(abs, []byte("other"), 0o600))
		}
		buf := make([]byte, min(64, size))
		n, rerr := txt.ReadAt(buf, 0)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			t.Fatalf("ReadAt after open+%s = %v, want first bytes", kind, rerr)
		}
		if !bytes.Equal(buf[:n], first[:n]) {
			t.Fatalf("ReadAt after open+%s returned wrong bytes", kind)
		}
		testutil.FailErr(t, "release after open+"+kind, txt.Release())
		*activeRefs--
		checkInvariants("after-open-" + kind)
	}
}

func readFileText(ctx context.Context, f *os.File, reopen func() (*os.File, error)) (*Text, string, error) {
	t, sha, _, err := readFileTextWithInfo(ctx, f, reopen)
	return t, sha, err
}

func readFileTextBounded(ctx context.Context, r io.Reader, f *os.File, reopen func() (*os.File, error), limit int64, bounded bool) (*Text, string, error) {
	var beforeInfo os.FileInfo
	if f != nil {
		var err error
		beforeInfo, err = f.Stat()
		if err != nil {
			return nil, "", errors.Join(err, f.Close())
		}
	}
	return readFileTextBoundedWithInfo(ctx, r, f, reopen, limit, bounded, beforeInfo)
}

type midFirstReadMutatingReader struct {
	r       io.Reader
	trigger int64
	read    int64
	fired   bool
	mutate  func()
}

func (m *midFirstReadMutatingReader) Read(p []byte) (int, error) {
	n, err := m.r.Read(p)
	m.read += int64(n)
	if !m.fired && m.read >= m.trigger {
		m.fired = true
		m.mutate()
	}
	return n, err
}

func verifyFirstReadStampChanges(t *testing.T, dir string, sz int) {
	t.Helper()
	cases := []struct {
		name    string
		wantErr error
		mutate  func(path string, orig []byte)
	}{
		{
			name:    "appended",
			wantErr: nil,
			mutate: func(path string, _ []byte) {
				wf, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
				if err != nil {
					return
				}
				_, _ = wf.Write([]byte("appended-log-line\n"))
				_ = wf.Close()
			},
		},
		{
			name:    "chmod",
			wantErr: nil,
			mutate: func(path string, _ []byte) {
				_ = os.Chmod(path, 0o640)
			},
		},
		{
			name:    "same_size_overwrite",
			wantErr: ErrTextChanged,
			mutate: func(path string, orig []byte) {
				wf, err := os.OpenFile(path, os.O_WRONLY, 0)
				if err != nil {
					return
				}
				_, _ = wf.WriteAt([]byte{orig[0] ^ 0xff}, 0)
				_ = wf.Close()
				later := time.Now().Add(2 * time.Second)
				_ = os.Chtimes(path, later, later)
			},
		},
		{
			name:    "appended_and_overwritten",
			wantErr: ErrTextChanged,
			mutate: func(path string, orig []byte) {
				wf, err := os.OpenFile(path, os.O_WRONLY, 0)
				if err != nil {
					return
				}
				_, _ = wf.WriteAt([]byte{orig[0] ^ 0xff}, 0)
				_, _ = wf.WriteAt([]byte("appended-tail\n"), int64(len(orig)))
				_ = wf.Close()
			},
		},
	}
	for _, tc := range cases {
		name := fmt.Sprintf("first-read-%s-%d.bin", tc.name, sz)
		path := filepath.Join(dir, name)
		orig := make([]byte, sz)
		for i := range orig {
			orig[i] = byte((i*13 + 7) & 0xff)
		}
		testutil.FailErr(t, "write "+name, os.WriteFile(path, orig, 0o600))
		reopen := func() (*os.File, error) {
			return fseffect.OpenRead(fseffect.Location{Root: dir, Rel: name})
		}
		f, err := reopen()
		testutil.FailErr(t, "open "+name, err)
		mr := &midFirstReadMutatingReader{
			r:       f,
			trigger: textBlockBytes,
			mutate:  func() { tc.mutate(path, orig) },
		}
		txt, sum, rerr := readFileTextBounded(t.Context(), mr, f, reopen, int64(sz), true)
		if tc.wantErr != nil {
			if !errors.Is(rerr, tc.wantErr) {
				t.Fatalf("%s: err = %v, want %v", tc.name, rerr, tc.wantErr)
			}
			continue
		}
		testutil.FailErr(t, tc.name+" readFileTextBounded", rerr)
		if txt.Size() != int64(sz) || sum != SHA256Hex(orig) {
			t.Fatalf("%s: size=%d sum=%s, want size=%d sum=%s", tc.name, txt.Size(), sum, sz, SHA256Hex(orig))
		}
		got, berr := txt.Bytes()
		testutil.FailErr(t, tc.name+" Bytes", berr)
		if !bytes.Equal(got, orig) {
			t.Fatalf("%s: content differs from initial bytes", tc.name)
		}
		testutil.FailErr(t, tc.name+" close", txt.Close())
	}
}

type nthReadFailStore struct {
	DocumentStore
	failAt int
	reads  int
}

func (s *nthReadFailStore) nextRead() pythonruntime.Errno {
	s.reads++
	if s.reads == s.failAt {
		return pythonruntime.ErrnoEIO
	}
	return pythonruntime.ErrnoSuccess
}

func (s *nthReadFailStore) ReadDocument(ctx context.Context, target pythonruntime.CanonicalTarget) (DocumentSnapshot, pythonruntime.Errno) {
	if errno := s.nextRead(); errno != pythonruntime.ErrnoSuccess {
		return DocumentSnapshot{Target: target}, errno
	}
	return s.DocumentStore.ReadDocument(ctx, target)
}

func (s *nthReadFailStore) StatDocument(ctx context.Context, target pythonruntime.CanonicalTarget) (DocumentSnapshot, pythonruntime.Errno) {
	if errno := s.nextRead(); errno != pythonruntime.ErrnoSuccess {
		return DocumentSnapshot{Target: target}, errno
	}
	return s.DocumentStore.StatDocument(ctx, target)
}

func TestOverlayNthReadFailureLeavesStateUnchangedOrRecordsDeletion(t *testing.T) {
	ctx := t.Context()
	ops := []struct {
		name    string
		run     func(ov *OverlayAdapter) pythonruntime.Errno
		delPath string
	}{
		{
			name:    "unlink_file",
			run:     func(ov *OverlayAdapter) pythonruntime.Errno { return ov.Unlink(ctx, "/work/a.txt") },
			delPath: "a.txt",
		},
		{
			name:    "rmdir_folder",
			run:     func(ov *OverlayAdapter) pythonruntime.Errno { return ov.Rmdir(ctx, "/work/empty") },
			delPath: "empty",
		},
		{
			name:    "rename_host_source",
			run:     func(ov *OverlayAdapter) pythonruntime.Errno { return ov.Rename(ctx, "/work/a.txt", "/work/new.txt") },
			delPath: "a.txt",
		},
		{
			name:    "rename_onto_host_target",
			run:     func(ov *OverlayAdapter) pythonruntime.Errno { return ov.Rename(ctx, "/work/a.txt", "/work/b.txt") },
			delPath: "a.txt",
		},
	}
	for _, op := range ops {
		for failAt := 1; failAt <= 8; failAt++ {
			t.Run(fmt.Sprintf("%s/fail_read_%d", op.name, failAt), func(t *testing.T) {
				mem := NewMemoryDocumentStore()
				mem.SetSaved("r1", "", "a.txt", []byte("alpha\n"), 0o644)
				mem.SetSaved("r1", "", "b.txt", []byte("beta\n"), 0o644)
				mem.SetDir("r1", "", "empty", 0o755)
				fsStore := &nthReadFailStore{DocumentStore: mem, failAt: failAt}
				ov := NewOverlayAdapter(OverlayConfig{
					ExecutionID: "exec-nth-fail",
					Store:       fsStore,
					Roots:       []RootSpec{{ID: "r1", GuestPath: "/work", Default: true}},
				})
				errno := op.run(ov)
				delTarget := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: op.delPath}
				delKey := CanonicalKeyOf(delTarget)
				if errno != pythonruntime.ErrnoSuccess {
					if len(ov.overlay) != 0 {
						t.Fatalf("failed %s (errno=%v) mutated overlay: %+v", op.name, errno, ov.overlay)
					}
					return
				}
				node, ok := ov.overlay[delKey]
				if !ok || node.kind != nodeTombstone {
					t.Fatalf("succeeded %s without recording tombstone for %s: node=%+v", op.name, op.delPath, node)
				}
				if _, pinned := ov.pins.Get(delTarget); !pinned {
					t.Fatalf("succeeded %s without pinning %s", op.name, op.delPath)
				}
			})
		}
	}
}

func TestSmallOpenFilesDoNotOverallocateBlockBuffers(t *testing.T) {
	dir := t.TempDir()
	sizes := []int{0, 1, 16, 4096}
	var open []*Text
	defer func() {
		for _, txt := range open {
			_ = txt.Close()
		}
	}()
	for i := 0; i < 64; i++ {
		sz := sizes[i%len(sizes)]
		rel := fmt.Sprintf("small-%02d.txt", i)
		body := bytes.Repeat([]byte("a"), sz)
		testutil.FailErr(t, "write small", os.WriteFile(filepath.Join(dir, rel), body, 0o600))
		reopen := func() (*os.File, error) {
			return fseffect.OpenRead(fseffect.Location{Root: dir, Rel: rel})
		}
		f, err := reopen()
		testutil.FailErr(t, "open small", err)
		txt, _, err := readFileText(t.Context(), f, reopen)
		testutil.FailErr(t, "read small", err)
		open = append(open, txt)
		if cap(txt.block) > max(sz, 16) {
			t.Fatalf("%s (size=%d): cap(txt.block)=%d exceeds file size", rel, sz, cap(txt.block))
		}
	}

	// Unknown-size reader trims kept buffer to exact length.
	txt, _, err := readFileTextBounded(t.Context(), bytes.NewReader([]byte("hello")), nil, nil, 0, false)
	testutil.FailErr(t, "read unbounded small", err)
	defer func() { _ = txt.Close() }()
	if cap(txt.block) > 16 {
		t.Fatalf("unbounded small cap(txt.block) = %d, want <= 16 (trimmed from 1 MiB)", cap(txt.block))
	}
}

func TestRenameOpenReadOnlyOntoUnreadableTargetPreservesReadObject(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	testutil.FailErr(t, "write src", os.WriteFile(filepath.Join(dir, "src.txt"), []byte("src-content"), 0o600))
	testutil.FailErr(t, "write dst", os.WriteFile(filepath.Join(dir, "dst.txt"), []byte("dst-content"), 0o600))

	base := NewHostDocumentStore([]HostRootConfig{{ID: "r", Dir: dir}}, nil, nil)
	store := &unreadableTargetStore{DocumentStore: base, failRel: "dst.txt", failErrno: pythonruntime.ErrnoEIO}
	overlay := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "exec-d6-ro-rename",
		Store:       store,
		Roots:       []RootSpec{{ID: "r", GuestPath: "/workspace", PhysicalDir: dir, Default: true}},
	})
	defer overlay.Close()

	reader, errno := overlay.Open(ctx, pythonruntime.OpenRequest{Path: "src.txt", Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open src.txt read-only: %v", errno)
	}
	defer func() { _ = reader.Close() }()

	srcKey := overlay.canonicalKey(pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r", RelPath: "src.txt"})
	roBefore, ok := overlay.readObjects[srcKey]
	if !ok || roBefore == nil {
		t.Fatalf("expected readObjects[%v] to be populated", srcKey)
	}
	if roBefore.originTarget != nil {
		t.Fatalf("expected nil originTarget before rename, got %+v", roBefore.originTarget)
	}

	if renameErrno := overlay.Rename(ctx, "src.txt", "dst.txt"); renameErrno != pythonruntime.ErrnoEIO {
		t.Fatalf("Rename(src.txt, unreadable dst.txt) = %v, want EIO", renameErrno)
	}
	if roAfter, stillPresent := overlay.readObjects[srcKey]; !stillPresent || roAfter != roBefore {
		t.Fatalf("readObjects[%v] was mutated on failed rename: present=%v same=%v", srcKey, stillPresent, roAfter == roBefore)
	}
	roBefore.mu.Lock()
	origAfter := roBefore.originTarget
	roBefore.mu.Unlock()
	if origAfter != nil {
		t.Fatalf("readObject originTarget was mutated on failed rename: %+v", origAfter)
	}
	if len(overlay.overlay) != 0 {
		t.Fatalf("overlay mutated on failed rename: %d entries", len(overlay.overlay))
	}
}

type unreadableTargetStore struct {
	DocumentStore
	failRel   string
	failErrno pythonruntime.Errno
}

func (u *unreadableTargetStore) ReadDocument(ctx context.Context, target pythonruntime.CanonicalTarget) (DocumentSnapshot, pythonruntime.Errno) {
	if cleanRelPath(target.RelPath) == u.failRel {
		return DocumentSnapshot{Target: target}, u.failErrno
	}
	return u.DocumentStore.ReadDocument(ctx, target)
}

func TestTruncateLargeFileReservesAndReadsOnlyKeptPrefix(t *testing.T) {
	const (
		fileSize = textBlockBytes + 64<<10
		limit    = 64 << 10
	)
	content := make([]byte, fileSize)
	for i := range content {
		content[i] = byte('a' + (i % 26))
	}

	cases := []struct {
		name      string
		cutTo     int64
		wantErrno experimentalsys.Errno
		wantStage int64
	}{
		{name: "cut_to_zero", cutTo: 0, wantErrno: 0, wantStage: 0},
		{name: "cut_to_small_rest", cutTo: 1024, wantErrno: 0, wantStage: 1024},
		{name: "cut_to_rest_above_limit", cutTo: limit + 1, wantErrno: experimentalsys.EACCES, wantStage: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			diskPath := filepath.Join(dir, "big.bin")
			testutil.FailErr(t, "write big.bin", os.WriteFile(diskPath, content, 0o600))

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			latch := pythonruntime.NewStopLatch(cancel)
			meter := pythonruntime.NewWorkMeter(0, 100, limit, latch)
			store := &recordingDocumentStore{DocumentStore: NewHostDocumentStore([]HostRootConfig{{ID: "r1", Dir: dir}}, nil, nil)}
			overlay := NewOverlayAdapter(OverlayConfig{
				ExecutionID: "exec-trunc-" + tc.name,
				Store:       store,
				Roots:       []RootSpec{{ID: "r1", Label: "app", GuestPath: "/app", Default: true}},
			})
			defer overlay.Close()
			wfs := pythonruntime.NewWorkspaceSysFS(pythonruntime.WorkspaceSysFSConfig{
				Context:     ctx,
				ExecutionID: "exec-trunc-" + tc.name,
				Adapter:     overlay,
				Latch:       latch,
				Meter:       meter,
			})

			// Open a second reader before the r+b handle truncates.
			reader, rErrno := wfs.OpenFile("big.bin", experimentalsys.O_RDONLY, 0)
			if rErrno != 0 {
				t.Fatalf("open reader: %v", rErrno)
			}
			defer func() { _ = reader.Close() }()

			writer, wErrno := wfs.OpenFile("big.bin", experimentalsys.O_RDWR, 0)
			if wErrno != 0 {
				t.Fatalf("open writer: %v", wErrno)
			}
			defer func() { _ = writer.Close() }()

			gotErrno := writer.Truncate(tc.cutTo)
			if gotErrno != tc.wantErrno {
				t.Fatalf("Truncate(%d) errno = %v, want %v", tc.cutTo, gotErrno, tc.wantErrno)
			}
			if meter.StagedBytes() != tc.wantStage {
				t.Fatalf("StagedBytes = %d, want %d", meter.StagedBytes(), tc.wantStage)
			}

			// The second reader opened before truncation still reads the full old text.
			tailOff := int64(fileSize - 32)
			tailBuf := make([]byte, 32)
			n, pErrno := reader.Pread(tailBuf, tailOff)
			if pErrno != 0 || n != len(tailBuf) || !bytes.Equal(tailBuf, content[tailOff:]) {
				t.Fatalf("prior reader Pread tail = n=%d errno=%v match=%v", n, pErrno, bytes.Equal(tailBuf, content[tailOff:]))
			}

			if tc.wantErrno == experimentalsys.EACCES {
				if !latch.Stopped() || latch.Stop().Code != policycode.PythonWorkLimitExceeded {
					t.Fatalf("expected PythonWorkLimitExceeded latch, got stopped=%v stop=%+v", latch.Stopped(), latch.Stop())
				}
				return
			}

			gotBuf := make([]byte, tc.cutTo+16)
			wn, wrErrno := writer.Pread(gotBuf, 0)
			if wrErrno != 0 || int64(wn) != tc.cutTo || !bytes.Equal(gotBuf[:wn], content[:tc.cutTo]) {
				t.Fatalf("writer Pread = n=%d errno=%v match=%v", wn, wrErrno, bytes.Equal(gotBuf[:wn], content[:tc.cutTo]))
			}

			// At cutTo == 0, the writer's own Text was released immediately.
			if tc.cutTo == 0 {
				writerText := store.texts[len(store.texts)-1]
				if !writerText.Released() {
					t.Fatalf("writer Text still in use after Truncate(0)")
				}
			}

			if err := writer.Close(); err != 0 {
				t.Fatalf("close writer: %v", err)
			}
			if err := reader.Close(); err != 0 {
				t.Fatalf("close reader: %v", err)
			}

			report, err := publishChanges(t.Context(), overlay)
			if err != nil {
				t.Fatalf("publishChanges: %v", err)
			}
			if len(report.Conflicts) > 0 || report.PartialFailureError != "" || len(report.Published) != 1 {
				t.Fatalf("Settle report = %+v, want 1 clean publish", report)
			}
			onDisk, err := os.ReadFile(diskPath)
			testutil.FailErr(t, "read settled big.bin", err)
			if !bytes.Equal(onDisk, content[:tc.cutTo]) {
				t.Fatalf("settled len=%d, want %d", len(onDisk), tc.cutTo)
			}
		})
	}
}
