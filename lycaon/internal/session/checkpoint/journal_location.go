package checkpoint

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/session/store"
)

// JournalRelPaths lists the installation-relative paths where a rewind journal
// may live: under SavedRootKey first, and under ProjectKey when an earlier
// version wrote it before the path moved behind a link.
func JournalRelPaths(projectDir, operationID string) ([]string, error) {
	id, ok := safeIDSegment(operationID)
	if !ok || id != operationID || strings.TrimSpace(projectDir) == "" {
		return nil, fmt.Errorf("invalid rewind journal identity")
	}
	clean := filepath.Clean(projectDir)
	saved := enginepaths.SavedRootKey(clean)
	paths := []string{filepath.Join(enginepaths.SessionCheckpointsDirName, saved, rewindDirName, id, rewindJournalName)}
	if prior := enginepaths.ProjectKey(clean); prior != saved {
		paths = append(paths, filepath.Join(enginepaths.SessionCheckpointsDirName, prior, rewindDirName, id, rewindJournalName))
	}
	return paths, nil
}

// JournalRelPath binds a journal to installation-owned checkpoint storage.
func JournalRelPath(projectDir, operationID string) (string, error) {
	paths, err := JournalRelPaths(projectDir, operationID)
	if err != nil {
		return "", err
	}
	return paths[0], nil
}

func LoadOperationJournal(stateRoot string, op store.RewindOperation) (*Journal, error) {
	rels, err := JournalRelPaths(op.ProjectDir, op.ID)
	if err != nil {
		return nil, err
	}
	var journal *Journal
	for _, rel := range rels {
		journal, err = LoadJournal(filepath.Join(stateRoot, rel))
		if !errors.Is(err, os.ErrNotExist) {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	if err := journal.ValidateOperation(op); err != nil {
		return nil, err
	}
	return journal, nil
}

func (j *Journal) ValidateOperation(op store.RewindOperation) error {
	if j.ID != op.ID || j.TranscriptID != op.SessionID || j.AnchorMessageID != op.AnchorMessageID || filepath.Clean(j.ProjectDir) != filepath.Clean(op.ProjectDir) {
		return fmt.Errorf("rewind operation identity diverged")
	}
	return nil
}
