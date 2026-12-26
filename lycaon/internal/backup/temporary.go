package backup

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/localdata"
)

// CleanupInterruptedTransfers runs with the exclusive store lease before serving.
// Recovery snapshots and the staging of a pending restore are kept.
func CleanupInterruptedTransfers(configDir string) error {
	var result error
	for _, dir := range []string{configDir, filepath.Join(configDir, db.UpgradeRecoveryDirName)} {
		entries, err := os.ReadDir(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			result = errors.Join(result, err)
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, snapshotTempPrefix) &&
				!(strings.HasPrefix(name, ".backup-export-") && strings.HasSuffix(name, ".zip")) &&
				!(strings.HasPrefix(name, ".restore-upload-") && strings.HasSuffix(name, ".zip")) {
				continue
			}
			result = errors.Join(result, os.RemoveAll(filepath.Join(dir, name)))
		}
	}
	return errors.Join(result, removeUnclaimedRestoreStaging(configDir))
}

// removeUnclaimedRestoreStaging removes staging that no pending restore names.
// A marker that cannot be read may name any of it.
func removeUnclaimedRestoreStaging(configDir string) error {
	entries, err := os.ReadDir(configDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var staged []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), localdata.RestoreStagingDirPrefix+"-") {
			staged = append(staged, entry.Name())
		}
	}
	if len(staged) == 0 {
		return nil
	}
	// Until the directory is synced, a crash can bring back an earlier marker.
	if err := syncDirectory(configDir); err != nil {
		return err
	}
	var marker PendingMarker
	raw, err := os.ReadFile(PendingMarkerPath(configDir))
	if err == nil {
		err = json.Unmarshal(raw, &marker)
	}
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("keep restore staging: %w", err)
	}
	var result error
	for _, name := range staged {
		if name != filepath.Base(marker.StagingDir) {
			result = errors.Join(result, os.RemoveAll(filepath.Join(configDir, name)))
		}
	}
	return result
}
