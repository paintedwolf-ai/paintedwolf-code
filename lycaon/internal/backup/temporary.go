package backup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
)

// CleanupInterruptedTransfers runs with the exclusive store lease before serving.
// Published transactions and recovery snapshots use separate namespaces.
// Any configured dbPaths (and their SQLite sidecars) are never removed, and only
// artifact kinds actually created by transfers (snapshot directories, export/upload
// zip files) are eligible for cleanup.
func CleanupInterruptedTransfers(configDir string, dbPaths ...string) error {
	protected := make(map[string]struct{}, len(dbPaths)*4)
	for _, p := range dbPaths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = filepath.Clean(p)
		}
		for _, protectedPath := range enginepaths.SQLiteFiles(abs) {
			protected[protectedPath] = struct{}{}
		}
	}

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
		absDir, absErr := filepath.Abs(dir)
		if absErr != nil {
			absDir = filepath.Clean(dir)
		}
		for _, entry := range entries {
			name := entry.Name()
			isSnapshotDir := strings.HasPrefix(name, snapshotTempPrefix) && (entry.IsDir() || entry.Type()&os.ModeSymlink != 0)
			isTransferZip := ((strings.HasPrefix(name, ".backup-export-") && strings.HasSuffix(name, ".zip")) ||
				(strings.HasPrefix(name, ".restore-upload-") && strings.HasSuffix(name, ".zip"))) && entry.Type().IsRegular()
			if !isSnapshotDir && !isTransferZip {
				continue
			}
			fullPath := filepath.Join(absDir, name)
			if _, keep := protected[fullPath]; keep {
				continue
			}
			result = errors.Join(result, os.RemoveAll(filepath.Join(dir, name)))
		}
	}
	return result
}
