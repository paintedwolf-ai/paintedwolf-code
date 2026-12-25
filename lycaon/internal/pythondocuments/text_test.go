package pythondocuments

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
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
				path := filepath.Join(t.TempDir(), "text")
				testutil.FailErr(t, "write", os.WriteFile(path, first, 0o600))
				f, err := os.Open(path)
				testutil.FailErr(t, "open", err)
				text, sum, err := readFileText(f)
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
	path := filepath.Join(t.TempDir(), "large")
	testutil.FailErr(t, "write", os.WriteFile(path, make([]byte, textBlockBytes+1), 0o600))
	f, err := os.Open(path)
	testutil.FailErr(t, "open", err)
	text, _, err := readFileText(f)
	testutil.FailErr(t, "read", err)
	testutil.FailErr(t, "close", text.Close())

	// readFileText leaves the last block (block 1) cached, so reading offset 0
	// must load block 0 from t.file and fail with os.ErrClosed.
	buf := make([]byte, 1)
	if _, err := text.ReadAt(buf, 0); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("ReadAt after Close = %v, want os.ErrClosed", err)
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
		if _, err := text.ReadAt(make([]byte, 1), 0); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("snapshot %d remained open after unlink/failed opens: %v", i, err)
		}
	}
	if errno := files.Rename(t.Context(), "moved", "target"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("move: %v", errno)
	}
	changed := open("changed", pythonruntime.OpenRead|pythonruntime.OpenWrite)
	if unloaded := changed.(pythonruntime.UnloadedGuestFile).Unloaded(); unloaded != size {
		t.Fatalf("a write would load %d bytes, want %d", unloaded, size)
	}
	if n, errno := changed.Write([]byte("x")); n != 1 || errno != pythonruntime.ErrnoSuccess || changed.(pythonruntime.UnloadedGuestFile).Unloaded() != 0 {
		t.Fatalf("write %d, %v", n, errno)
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
		if _, err := text.ReadAt(make([]byte, 1), 0); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("snapshot %d remained open after Close: %v", i, err)
		}
	}
}
