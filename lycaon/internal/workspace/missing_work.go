package workspace

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
)

// ActiveRoundOf reads the round recorded in branchRoot's lifecycle journal.
// A branch nobody ever worked in (no journal or empty ActiveRoundID) returns "", nil.
func (m *Manager) ActiveRoundOf(branchRoot string) (string, error) {
	coord := m.recoveryCoordinator()
	if coord == nil || strings.TrimSpace(branchRoot) == "" {
		return "", nil
	}
	j, err := coord.LoadWorkerJournal(filepath.Base(filepath.Clean(branchRoot)))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(j.ActiveRoundID)), nil
}

// InterruptedWork lists the unsaved changes that were set aside from a round's lost views. A record
// names a folder only when it holds copies. unread is true when one or more records for this round
// could not be read alongside the readable ones.
func (m *Manager) InterruptedWork(root string, round recovery.RoundID) ([]recovery.InterruptedWorkingRecord, bool, error) {
	coord := m.recoveryCoordinator()
	if coord == nil {
		return nil, false, nil
	}
	records, err := coord.ListInterruptedRecordsForRound(recovery.WorkspaceID(filepath.Base(root)), round)
	unread := false
	var unreadErr *recovery.UnreadInterruptedRecordsError
	if errors.As(err, &unreadErr) {
		unread = true
		err = nil
	}
	if err != nil {
		return nil, false, err
	}
	if _, jErr := coord.LoadWorkerJournal(filepath.Base(filepath.Clean(root))); errors.Is(jErr, recovery.ErrCorruptRecoveryMetadata) {
		unread = true
	}
	for i := range records {
		kept, err := os.ReadDir(records[i].QuarantineDir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			unread = true
			records[i].QuarantineDir = ""
			continue
		}
		if len(kept) == 0 {
			records[i].QuarantineDir = ""
		}
	}
	return records, unread, nil
}
