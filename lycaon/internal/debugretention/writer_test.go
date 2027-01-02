package debugretention

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCappedFileContinuesInNextPartAtLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "capture.jsonl")
	file, err := OpenFile(path, 12)
	testutil.FailErr(t, "open", err)
	testutil.FailErr(t, "write first", writeAll(file, []byte("first\n")))
	testutil.FailErr(t, "write second", writeAll(file, []byte("second\n")))
	testutil.FailErr(t, "write third", writeAll(file, []byte("third\n")))
	if file.Part() != 3 {
		t.Fatalf("Part() = %d, want 3", file.Part())
	}
	testutil.FailErr(t, "close", file.Close())

	parts, err := Parts(path)
	testutil.FailErr(t, "parts", err)
	if len(parts) != 3 {
		t.Fatalf("parts = %v, want 3", parts)
	}
	want := []string{"first\n", "second\n", "third\n"}
	for i, p := range parts {
		raw, err := os.ReadFile(p)
		testutil.FailErr(t, "read part", err)
		if string(raw) != want[i] {
			t.Fatalf("part %d (%s) = %q, want %q", i+1, p, raw, want[i])
		}
	}

	// Reopening the base path appends to the latest existing part rather than
	// overwriting or interleaving into part 1.
	reopened, err := OpenFile(path, 12)
	testutil.FailErr(t, "reopen", err)
	if reopened.Part() != 3 {
		t.Fatalf("reopened Part() = %d, want 3", reopened.Part())
	}
	testutil.FailErr(t, "write fourth", writeAll(reopened, []byte("four\n")))
	testutil.FailErr(t, "close reopened", reopened.Close())
	raw3, err := os.ReadFile(parts[2])
	testutil.FailErr(t, "read part 3", err)
	if string(raw3) != "third\nfour\n" {
		t.Fatalf("part 3 after reopen = %q, want %q", raw3, "third\nfour\n")
	}
}

func TestCappedFileFitsWithoutTruncationAndMaxBytes(t *testing.T) {
	var nilFile *File
	if nilFile.MaxBytes() != 0 || nilFile.FitsWithoutTruncation(0) {
		t.Fatalf("nil file: max=%d fits=%v", nilFile.MaxBytes(), nilFile.FitsWithoutTruncation(0))
	}

	path := filepath.Join(t.TempDir(), "capture.jsonl")
	file, err := OpenFile(path, 12)
	testutil.FailErr(t, "open", err)

	if file.MaxBytes() != 12 {
		t.Fatalf("MaxBytes = %d, want 12", file.MaxBytes())
	}
	if file.FitsWithoutTruncation(-1) {
		t.Fatal("expected negative size not to fit")
	}
	if !file.FitsWithoutTruncation(0) || !file.FitsWithoutTruncation(12) {
		t.Fatal("expected 0..12 bytes to fit empty 12-byte file")
	}
	if file.FitsWithoutTruncation(13) {
		t.Fatal("expected 13 bytes not to fit 12-byte file")
	}

	testutil.FailErr(t, "write first", writeAll(file, []byte("first\n")))
	if !file.FitsWithoutTruncation(6) {
		t.Fatal("expected 6 more bytes to fit 6/12 file")
	}
	if file.FitsWithoutTruncation(7) {
		t.Fatal("expected 7 more bytes to require truncation on 6/12 file")
	}

	// Oversized write is refused without truncating the current segment.
	if _, err := file.Write([]byte("0123456789abc")); err == nil {
		t.Fatal("expected oversized write to fail")
	}
	if !file.FitsWithoutTruncation(6) {
		t.Fatal("expected 6 bytes to still fit after refused oversized write")
	}

	// Writing 7 bytes truncates to a fresh 7-byte segment.
	testutil.FailErr(t, "write second", writeAll(file, []byte("second\n")))
	if !file.FitsWithoutTruncation(5) || file.FitsWithoutTruncation(6) {
		t.Fatalf("after 7-byte segment: fits(5)=%v fits(6)=%v", file.FitsWithoutTruncation(5), file.FitsWithoutTruncation(6))
	}

	testutil.FailErr(t, "close", file.Close())
	if file.FitsWithoutTruncation(0) {
		t.Fatal("expected closed file not to fit writes")
	}
}

// partialWriteStream wraps an *os.File to inject deterministic partial writes
// and rollback failures for testing File.Write recovery.
type partialWriteStream struct {
	*os.File
	failWriteBytes int
	failWriteErr   error
	failTruncate   bool
	failSeek       bool
}

func (s *partialWriteStream) Write(p []byte) (int, error) {
	if s.failWriteBytes > 0 {
		limit := s.failWriteBytes
		if limit > len(p) {
			limit = len(p)
		}
		s.failWriteBytes = 0
		err := s.failWriteErr
		s.failWriteErr = nil
		n, wErr := s.File.Write(p[:limit])
		if wErr != nil {
			return n, wErr
		}
		if err == nil {
			err = io.ErrShortWrite
		}
		return n, err
	}
	return s.File.Write(p)
}

func (s *partialWriteStream) Truncate(size int64) error {
	if s.failTruncate {
		s.failTruncate = false
		return errors.New("injected truncate error")
	}
	return s.File.Truncate(size)
}

func (s *partialWriteStream) Seek(offset int64, whence int) (int64, error) {
	if s.failSeek {
		s.failSeek = false
		return 0, errors.New("injected seek error")
	}
	return s.File.Seek(offset, whence)
}

func openPartialTestFile(t *testing.T, maxBytes int64) (string, *partialWriteStream, *File) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "capture.jsonl")
	raw, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) // #nosec G304 -- temp test file
	testutil.FailErr(t, "open raw file", err)
	stream := &partialWriteStream{File: raw}
	file, err := NewFile(stream, 0, maxBytes)
	testutil.FailErr(t, "wrap file", err)
	return path, stream, file
}

func TestCappedFileRollsBackPartialWriteOnAppendAndRollover(t *testing.T) {
	t.Run("ordinary append partial write rolls back to prior offset", func(t *testing.T) {
		path, stream, file := openPartialTestFile(t, 64)
		defer func() { _ = file.Close() }()

		testutil.FailErr(t, "write first", writeAll(file, []byte("first\n")))

		// Write 3 bytes of "broken\n" then fail.
		stream.failWriteBytes = 3
		stream.failWriteErr = errors.New("disk full")
		if n, err := file.Write([]byte("broken\n")); err == nil || n != 0 {
			t.Fatalf("partial append: n=%d err=%v, want 0 and error", n, err)
		}
		// File must still contain only "first\n" and have 58 bytes of headroom.
		if !file.FitsWithoutTruncation(58) || file.FitsWithoutTruncation(59) {
			t.Fatalf("after rollback: fits(58)=%v fits(59)=%v", file.FitsWithoutTruncation(58), file.FitsWithoutTruncation(59))
		}

		// Subsequent write appends cleanly after "first\n".
		testutil.FailErr(t, "write second", writeAll(file, []byte("second\n")))
		raw, err := os.ReadFile(path)
		testutil.FailErr(t, "read", err)
		if string(raw) != "first\nsecond\n" {
			t.Fatalf("capture = %q, want %q", raw, "first\nsecond\n")
		}
	})

	t.Run("rollover partial write rolls back to zero", func(t *testing.T) {
		path, stream, file := openPartialTestFile(t, 12)
		defer func() { _ = file.Close() }()

		testutil.FailErr(t, "write first", writeAll(file, []byte("first\n")))

		// Writing 7 bytes triggers rollover truncation, writes 3 bytes, then fails.
		stream.failWriteBytes = 3
		stream.failWriteErr = errors.New("disk full")
		if n, err := file.Write([]byte("broken\n")); err == nil || n != 0 {
			t.Fatalf("partial rollover: n=%d err=%v, want 0 and error", n, err)
		}
		if !file.FitsWithoutTruncation(12) {
			t.Fatal("expected full 12-byte cap available after rollover rollback to 0")
		}

		// Subsequent write lands cleanly at offset 0.
		testutil.FailErr(t, "write clean", writeAll(file, []byte("clean\n")))
		raw, err := os.ReadFile(path)
		testutil.FailErr(t, "read", err)
		if string(raw) != "clean\n" {
			t.Fatalf("capture = %q, want %q", raw, "clean\n")
		}
	})

	t.Run("rollback failure fails closed", func(t *testing.T) {
		path, stream, file := openPartialTestFile(t, 64)
		defer func() { _ = file.Close() }()

		testutil.FailErr(t, "write first", writeAll(file, []byte("first\n")))

		stream.failWriteBytes = 3
		stream.failWriteErr = errors.New("disk full")
		stream.failTruncate = true
		if n, err := file.Write([]byte("broken\n")); err == nil || n != 0 {
			t.Fatalf("failed rollback: n=%d err=%v, want 0 and error", n, err)
		}
		if file.FitsWithoutTruncation(1) {
			t.Fatal("expected broken file not to fit further writes")
		}
		// Subsequent writes must be refused without gluing onto the partial line.
		if n, err := file.Write([]byte("after\n")); err == nil || n != 0 {
			t.Fatalf("write after broken: n=%d err=%v, want 0 and error", n, err)
		}
		raw, err := os.ReadFile(path)
		testutil.FailErr(t, "read", err)
		if string(raw) != "first\nbro" {
			t.Fatalf("capture = %q, want unchanged partial tail %q", raw, "first\nbro")
		}
	})
}

func writeAll(file *File, data []byte) error {
	_, err := file.Write(data)
	return err
}
