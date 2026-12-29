package native

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestVerifiedSeekReaderClearsCacheOnBlockVerificationFailure(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "blocks.bin")
	block0 := bytes.Repeat([]byte("A"), sourceBlockBytes)
	block1 := bytes.Repeat([]byte("B"), 64)
	initial := append(append([]byte(nil), block0...), block1...)
	testutil.FailErr(t, "seed file", os.WriteFile(filePath, initial, 0o644))

	f, err := os.Open(filePath)
	testutil.FailErr(t, "open file", err)
	defer func() { _ = f.Close() }()

	resolved := projectpaths.Resolved{Abs: filePath, DisplayPath: "blocks.bin"}
	vs, err := (ExecutionRevisions{}).scanSource(t.Context(), resolved, f, true)
	testutil.FailErr(t, "scan source", err)
	reader := &verifiedSeekReader{verifiedSource: vs, file: f}
	defer func() { _ = reader.Close() }()

	got0 := make([]byte, 16)
	n, err := reader.Read(got0)
	testutil.FailErr(t, "read block 0", err)
	if n != 16 || !bytes.Equal(got0, block0[:16]) {
		t.Fatalf("block 0 = %q, want %q", got0[:n], block0[:16])
	}

	// Mutate block 1 on disk while preserving total file size.
	tampered := append(append([]byte(nil), block0...), bytes.Repeat([]byte("Z"), 64)...)
	testutil.FailErr(t, "tamper block 1", os.WriteFile(filePath, tampered, 0o644))

	_, err = reader.Seek(sourceBlockBytes, io.SeekStart)
	testutil.FailErr(t, "seek block 1", err)
	var conflict *ExecutionRevisionConflict
	if _, err := reader.Read(make([]byte, 16)); !errors.As(err, &conflict) {
		t.Fatalf("expected conflict reading tampered block 1, got %v", err)
	}

	// Seeking back to block 0 must return verified block 0 bytes, never the refused block 1 bytes.
	_, err = reader.Seek(0, io.SeekStart)
	testutil.FailErr(t, "seek back to block 0", err)
	gotAgain := make([]byte, 16)
	n, err = reader.Read(gotAgain)
	testutil.FailErr(t, "re-read block 0", err)
	if n != 16 || !bytes.Equal(gotAgain, block0[:16]) {
		t.Fatalf("re-read block 0 returned %q, want %q", gotAgain[:n], block0[:16])
	}
}
