package workspace

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
)

// InterruptedWork lists the unsaved changes that were set aside from a branch's lost views. A record
// names a folder only when it holds copies.
func (m *Manager) InterruptedWork(root string) ([]recovery.InterruptedWorkingRecord, error) {
	coord := m.recoveryCoordinator()
	if coord == nil {
		return nil, nil
	}
	records, err := coord.ListInterruptedRecords(filepath.Base(root))
	if err != nil {
		return nil, err
	}
	for i := range records {
		kept, err := os.ReadDir(records[i].QuarantineDir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if len(kept) == 0 {
			records[i].QuarantineDir = ""
		}
	}
	return records, nil
}
