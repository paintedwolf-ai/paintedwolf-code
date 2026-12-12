package debugretention

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCappedFileStartsFreshSegmentAtLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "capture.jsonl")
	file, err := OpenFile(path, 12)
	testutil.FailErr(t, "open", err)
	testutil.FailErr(t, "write first", writeAll(file, []byte("first\n")))
	testutil.FailErr(t, "write second", writeAll(file, []byte("second\n")))
	testutil.FailErr(t, "close", file.Close())
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read", err)
	if string(raw) != "second\n" {
		t.Fatalf("capture = %q, want fresh segment", raw)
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

func writeAll(file *File, data []byte) error {
	_, err := file.Write(data)
	return err
}
