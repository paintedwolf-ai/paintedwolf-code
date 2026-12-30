package backup

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCleanupInterruptedTransfersPreservesConfiguredDBAndNonTransferFiles(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, ".backup-snapshot-configured.db")
	dbWal := dbPath + "-wal"
	dbShm := dbPath + "-shm"
	nonTransferFile := filepath.Join(dir, ".backup-snapshot-notes.txt")
	snapshotDir := filepath.Join(dir, ".backup-snapshot-interrupted")
	exportZip := filepath.Join(dir, ".backup-export-123.zip")

	testutil.FailErr(t, "write db", os.WriteFile(dbPath, []byte("sqlite-db"), 0o600))
	testutil.FailErr(t, "write wal", os.WriteFile(dbWal, []byte("wal"), 0o600))
	testutil.FailErr(t, "write shm", os.WriteFile(dbShm, []byte("shm"), 0o600))
	testutil.FailErr(t, "write non-transfer file", os.WriteFile(nonTransferFile, []byte("keep"), 0o600))
	testutil.FailErr(t, "mkdir snapshot dir", os.MkdirAll(snapshotDir, 0o700))
	testutil.FailErr(t, "write export zip", os.WriteFile(exportZip, []byte("zip"), 0o600))

	testutil.FailErr(t, "cleanup", CleanupInterruptedTransfers(dir, dbPath))

	for _, keep := range []string{dbPath, dbWal, dbShm, nonTransferFile} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("expected %s preserved, stat err = %v", filepath.Base(keep), err)
		}
	}
	for _, gone := range []string{snapshotDir, exportZip} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected %s removed, stat err = %v", filepath.Base(gone), err)
		}
	}
}
