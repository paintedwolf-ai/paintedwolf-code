package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/localdata"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestLoadPendingRestoreReverifiesRecordedAppliedFiles(t *testing.T) {
	configDir := t.TempDir()
	txID := uuid.New().String()
	stagingDir := filepath.Join(configDir, localdata.RestoreStagingDirPrefix+txID)
	recoveryDir := filepath.Join(configDir, localdata.RestorePreImageDirPrefix+txID)
	testutil.FailErr(t, "mkdir staging", os.MkdirAll(stagingDir, 0o700))
	testutil.FailErr(t, "mkdir recovery", os.MkdirAll(recoveryDir, 0o700))

	stagedBytes := []byte("authoritative-staged-store")
	sum := sha256.Sum256(stagedBytes)
	stagedPath := filepath.Join(stagingDir, storeRelPath)
	testutil.FailErr(t, "write staged store", os.WriteFile(stagedPath, stagedBytes, 0o600))

	// Live destination was modified after the failed restore recorded it in Applied.
	livePath := filepath.Join(configDir, storeRelPath)
	testutil.FailErr(t, "write modified live store", os.WriteFile(livePath, []byte("corrupted-after-failure"), 0o600))

	marker := PendingMarker{
		TransactionID:     txID,
		LiveStoreFilename: storeRelPath,
		Operation:         PendingOperationRestore,
		StagingDir:        stagingDir,
		RecoveryDir:       recoveryDir,
		Files: []PendingFile{{
			RelPath: storeRelPath,
			Kind:    fileKindRegular,
			Mode:    0o600,
			Size:    int64(len(stagedBytes)),
			SHA256:  hex.EncodeToString(sum[:]),
		}},
		Applied: []string{storeRelPath},
	}
	markerBytes, err := json.Marshal(marker)
	testutil.FailErr(t, "marshal marker", err)
	testutil.FailErr(t, "write marker", os.WriteFile(PendingMarkerPath(configDir), markerBytes, 0o600))

	restore, err := loadPendingRestore(configDir)
	testutil.FailErr(t, "loadPendingRestore", err)
	if _, skipped := restore.appliedSet[storeRelPath]; skipped {
		t.Fatalf("modified live file %s was blindly kept in appliedSet and would be skipped on retry", storeRelPath)
	}

	// Now write exact staged bytes to live destination and verify it IS admitted as applied.
	testutil.FailErr(t, "write matching live store", os.WriteFile(livePath, stagedBytes, 0o600))
	restoreOK, err := loadPendingRestore(configDir)
	testutil.FailErr(t, "loadPendingRestore matching", err)
	if _, skipped := restoreOK.appliedSet[storeRelPath]; !skipped {
		t.Fatalf("matching live file %s was not admitted as applied", storeRelPath)
	}
}
