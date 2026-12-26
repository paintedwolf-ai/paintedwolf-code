package localdata

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/db"
)

// RefuseStoreLoss refuses a missing or empty store beside work that store
// described. A new store would list none of it.
func RefuseStoreLoss(dbPath string) error {
	info, err := os.Stat(dbPath)
	if err == nil && info.Size() > 0 || err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	for _, rel := range storeCoupledRelDirs {
		found, err := holdsFiles(filepath.Join(filepath.Dir(dbPath), rel))
		if err != nil {
			return db.ClassifyStoreFailure(fmt.Errorf("inspect %s beside a missing database: %w", rel, err))
		}
		if found {
			return &db.StoreIncompatibleError{
				Reason: db.RecoveryReasonIntegrityFailed,
				Detail: fmt.Sprintf("The database is missing or empty, but %q still holds saved work.", rel),
			}
		}
	}
	return nil
}

func holdsFiles(dir string) (bool, error) {
	found := false
	err := filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		found = true
		return fs.SkipAll
	})
	if errors.Is(err, fs.ErrNotExist) {
		return found, nil
	}
	return found, err
}
