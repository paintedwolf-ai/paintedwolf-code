package checkpoint

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

func writeRepeatingFile(t *testing.T, path string, totalBytes int64, fill byte) string {
	t.Helper()
	f, err := os.Create(path)
	testutil.FailErr(t, "create file", err)
	defer func() { _ = f.Close() }()
	chunk := make([]byte, 64*1024)
	for i := range chunk {
		chunk[i] = fill
	}
	h := sha256.New()
	w := io.MultiWriter(f, h)
	remaining := totalBytes
	for remaining > 0 {
		n := int64(len(chunk))
		if remaining < n {
			n = remaining
		}
		_, err := w.Write(chunk[:n])
		testutil.FailErr(t, "write chunk", err)
		remaining -= n
	}
	testutil.FailErr(t, "close file", f.Close())
	return hex.EncodeToString(h.Sum(nil))
}

func streamDigestForTest(t *testing.T, path string) (string, int64) {
	t.Helper()
	f, err := os.Open(path)
	testutil.FailErr(t, "open file", err)
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	testutil.FailErr(t, "hash file", err)
	return hex.EncodeToString(h.Sum(nil)), n
}

func TestTransactionStreamsLargeSourceAndRollbackWithoutBufferingFile(t *testing.T) {
	const fileSize = 10 << 20 // 10 MiB

	primary := t.TempDir()
	staging := t.TempDir()
	txnDir := filepath.Join(t.TempDir(), "txn")
	targetPath := filepath.Join(primary, "large.bin")
	sourcePath := filepath.Join(staging, "large.bin")

	origSHA := writeRepeatingFile(t, targetPath, fileSize, 'A')
	newSHA := writeRepeatingFile(t, sourcePath, fileSize, 'B')

	txn, err := BeginTransaction(TransactionConfig{Dir: txnDir, ID: "stream-large"})
	testutil.FailErr(t, "BeginTransaction", err)

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	err = txn.ApplyChanges(t.Context(), map[string]string{"primary": primary}, []PlannedChange{{
		Path:       layeredfs.QualifiedPath{RootID: "primary", Rel: "large.bin"},
		Action:     ActionWriteRegular,
		Mode:       0o644,
		SourceRoot: staging, SourcePath: sourcePath,
		SourceSize:   fileSize,
		MergedSHA256: newSHA,
	}}, nil)
	testutil.FailErr(t, "ApplyChanges", err)

	gotSHA, gotSize := streamDigestForTest(t, targetPath)
	if gotSize != fileSize || gotSHA != newSHA {
		t.Fatalf("after apply: size=%d sha=%s, want size=%d sha=%s", gotSize, gotSHA, fileSize, newSHA)
	}

	testutil.FailErr(t, "Rollback", txn.Rollback(t.Context()))

	runtime.ReadMemStats(&after)
	allocDelta := after.TotalAlloc - before.TotalAlloc
	if allocDelta >= fileSize/2 {
		t.Fatalf("streaming apply+rollback allocated %d bytes for %d-byte file; expected O(1) memory", allocDelta, fileSize)
	}

	restoredSHA, restoredSize := streamDigestForTest(t, targetPath)
	if restoredSize != fileSize || restoredSHA != origSHA {
		t.Fatalf("after rollback: size=%d sha=%s, want size=%d sha=%s", restoredSize, restoredSHA, fileSize, origSHA)
	}
}

func TestTransactionStreamDetectsCorruptSourceBeforeRename(t *testing.T) {
	primary := t.TempDir()
	staging := t.TempDir()
	txnDir := filepath.Join(t.TempDir(), "txn")
	targetPath := filepath.Join(primary, "asset.bin")
	sourcePath := filepath.Join(staging, "asset.bin")

	testutil.FailErr(t, "write target", os.WriteFile(targetPath, []byte("original"), 0o644))
	testutil.FailErr(t, "write source", os.WriteFile(sourcePath, []byte("tampered"), 0o644))

	txn, err := BeginTransaction(TransactionConfig{Dir: txnDir, ID: "stream-corrupt"})
	testutil.FailErr(t, "BeginTransaction", err)

	err = txn.ApplyChanges(t.Context(), map[string]string{"primary": primary}, []PlannedChange{{
		Path:       layeredfs.QualifiedPath{RootID: "primary", Rel: "asset.bin"},
		Action:     ActionWriteRegular,
		Mode:       0o644,
		SourceRoot: staging, SourcePath: sourcePath,
		SourceSize:   int64(len("tampered")),
		MergedSHA256: sha256Hex([]byte("expected")),
	}}, nil)
	if !errors.Is(err, ErrCorruptBlob) {
		t.Fatalf("ApplyChanges err = %v, want ErrCorruptBlob", err)
	}
	got, err := os.ReadFile(targetPath)
	testutil.FailErr(t, "read target", err)
	if string(got) != "original" {
		t.Fatalf("target = %q, want %q", got, "original")
	}
}

func TestTransactionStreamWithoutPresetDigestAndMissingPaths(t *testing.T) {
	primary := t.TempDir()
	staging := t.TempDir()
	txnDir := filepath.Join(t.TempDir(), "txn")
	targetPath := filepath.Join(primary, "plain.bin")
	sourcePath := filepath.Join(staging, "plain.bin")

	testutil.FailErr(t, "write target", os.WriteFile(targetPath, []byte("before"), 0o644))
	testutil.FailErr(t, "write source", os.WriteFile(sourcePath, []byte("after-no-sha"), 0o644))

	txn, err := BeginTransaction(TransactionConfig{Dir: txnDir, ID: "stream-no-sha"})
	testutil.FailErr(t, "BeginTransaction", err)

	err = txn.ApplyChanges(t.Context(), map[string]string{"primary": primary}, []PlannedChange{{
		Path:       layeredfs.QualifiedPath{RootID: "primary", Rel: "plain.bin"},
		Action:     ActionWriteRegular,
		Mode:       0o644,
		SourceRoot: staging, SourcePath: sourcePath,
	}}, nil)
	testutil.FailErr(t, "ApplyChanges without preset digest", err)
	got, err := os.ReadFile(targetPath)
	testutil.FailErr(t, "read target", err)
	if string(got) != "after-no-sha" {
		t.Fatalf("target = %q, want %q", got, "after-no-sha")
	}

	if _, err := originalBodyPath(txn.originalsDir(), "../bad"); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("originalPath invalid = %v, want ErrInvalidManifest", err)
	}
	if _, err := originalBodyPath(txn.originalsDir(), "missing"); err == nil {
		t.Fatal("originalPath missing = nil, want error")
	}
	dirEntry := filepath.Join(txn.originalsDir(), "adir")
	testutil.FailErr(t, "mkdir original dir", os.MkdirAll(dirEntry, 0o700))
	if _, err := originalBodyPath(txn.originalsDir(), "adir"); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("originalPath dir = %v, want ErrInvalidManifest", err)
	}

	err = txn.ApplyChanges(t.Context(), map[string]string{"primary": primary}, []PlannedChange{{
		Path:       layeredfs.QualifiedPath{RootID: "primary", Rel: "plain.bin"},
		Action:     ActionWriteRegular,
		Mode:       0o644,
		SourceRoot: staging, SourcePath: filepath.Join(staging, "does-not-exist"),
	}}, nil)
	if err == nil {
		t.Fatal("ApplyChanges missing source = nil, want error")
	}
}
