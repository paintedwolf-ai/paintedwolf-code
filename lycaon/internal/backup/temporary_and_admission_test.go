package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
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

func TestAdmitPendingRestoreReverifiesRecordedAppliedFiles(t *testing.T) {
	configDir := t.TempDir()
	txID := uuid.New()
	stagingDir := filepath.Join(configDir, pendingStagingPrefix+txID.String())
	testutil.FailErr(t, "mkdir staging", os.MkdirAll(stagingDir, 0o700))

	stagedBytes := []byte("authoritative-staged-store")
	sum := sha256.Sum256(stagedBytes)
	stagedPath := filepath.Join(stagingDir, storeRelPath)
	testutil.FailErr(t, "write staged store", os.WriteFile(stagedPath, stagedBytes, 0o600))

	// Live destination was modified after the failed restore recorded it in Applied.
	livePath := filepath.Join(configDir, storeRelPath)
	testutil.FailErr(t, "write modified live store", os.WriteFile(livePath, []byte("corrupted-after-failure"), 0o600))

	marker := PendingMarker{
		Version:       pendingMarkerVersion,
		Operation:     PendingOperationRestore,
		TransactionID: txID.String(),
		StagingDir:    stagingDir,
		Files: []manifestEntry{{
			RelPath: storeRelPath,
			Kind:    fileKindRegular,
			Size:    int64(len(stagedBytes)),
			SHA256:  hex.EncodeToString(sum[:]),
		}},
		Applied: []string{storeRelPath},
	}
	markerBytes, err := json.Marshal(marker)
	testutil.FailErr(t, "marshal marker", err)
	markerPath := filepath.Join(configDir, pendingMarkerName)
	testutil.FailErr(t, "write marker", os.WriteFile(markerPath, markerBytes, 0o600))

	restore, err := admitPendingRestore(configDir, markerPath)
	testutil.FailErr(t, "admitPendingRestore", err)
	if _, skipped := restore.appliedSet[storeRelPath]; skipped {
		t.Fatalf("modified live file %s was blindly kept in appliedSet and would be skipped on retry", storeRelPath)
	}

	// Now write exact staged bytes to live destination and verify it IS admitted as applied.
	testutil.FailErr(t, "write matching live store", os.WriteFile(livePath, stagedBytes, 0o600))
	restoreOK, err := admitPendingRestore(configDir, markerPath)
	testutil.FailErr(t, "admitPendingRestore matching", err)
	if _, skipped := restoreOK.appliedSet[storeRelPath]; !skipped {
		t.Fatalf("matching live file %s was not admitted as applied", storeRelPath)
	}
}
