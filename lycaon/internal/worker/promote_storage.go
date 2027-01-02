package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

// landingStorage finds where landings keep their lock, journal and spilled result, which belong to
// one host directory for each project.
type landingStorage struct{ dataDir string }

func (s *MergeService) landings() landingStorage { return landingStorage{dataDir: s.DataDir} }

func (l landingStorage) dirFor(task *api.WorkerTask) (string, error) {
	if task == nil {
		return "", errors.New("promotion requires a worker task")
	}
	id := strings.TrimSpace(task.ProjectID)
	if id == "" {
		path := project.PathKeyedHostDataDir(l.dataDir, task.WorkspacePath)
		if path == "" {
			return "", errors.New("no project or path for promotion")
		}
		id = filepath.Base(path)
	}
	dir, err := project.EnsureHostDataDir(l.dataDir, id)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("not a promotion directory: %s", dir)
	}
	return dir, nil
}

func (l landingStorage) lock(ctx context.Context, task *api.WorkerTask) (*promoteFileLock, error) {
	dir, err := l.dirFor(task)
	if err != nil {
		return nil, err
	}
	return acquirePromoteFileLock(ctx, dir)
}

// Shipped builds could use a path key even for a project with an ID.
// The project may since have moved. Check every possible store and both
// formats before allowing the first rollback to change a file.
func (l landingStorage) journal(ctx context.Context, task *api.WorkerTask, jobID string) (string, error) {
	current, err := l.dirFor(task)
	if err != nil {
		return "", err
	}
	dirs, err := project.PathKeyedHostDataDirs(l.dataDir)
	if err != nil {
		return "", err
	}
	var journal string
	for _, dir := range append(dirs, current) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if dir == journal {
			continue
		}
		found, err := inspectPromotionJournal(dir, jobID)
		if err != nil {
			return "", err
		}
		if !found {
			continue
		}
		if journal != "" {
			return "", fmt.Errorf("multiple promotion journals for %s", jobID)
		}
		journal = dir
	}
	return journal, nil
}

func (s *MergeService) recoverLanding(ctx context.Context, task *api.WorkerTask, jobID string) error {
	journal, err := s.landings().journal(ctx, task, jobID)
	if err != nil || journal == "" {
		return err
	}
	roots := s.taskRootRefs(ctx, task)
	if len(roots) == 0 {
		return fmt.Errorf("cannot read promotion roots for %s", jobID)
	}
	found, err := recoverPromoteTransaction(ctx, journal, jobID, PromoteRootsForTask(task, roots), task)
	if err == nil && !found {
		return fmt.Errorf("promotion journal for %s disappeared", jobID)
	}
	return err
}

// inspect reports what a crash left of a job's landing. It changes
// nothing.
func (l landingStorage) inspect(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef) checkpoint.TransactionRemains {
	journal, err := l.journal(ctx, task, task.ID)
	if err != nil || journal == "" {
		return checkpoint.TransactionRemains{Blocked: err}
	}
	return inspectPromoteTransaction(journal, task.ID, PromoteRootsForTask(task, roots), task)
}

// removeRecord drops the journal of a job whose end is recorded.
func (l landingStorage) removeRecord(ctx context.Context, task *api.WorkerTask) error {
	journal, err := l.journal(ctx, task, task.ID)
	if err != nil || journal == "" {
		return err
	}
	return removePromoteRecords(journal, task.ID)
}

// promotionEntry distinguishes absence from a redirected or unreadable
// storage location. A zero type denotes a regular file.
func promotionEntry(path string, kind os.FileMode) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode().Type() != kind {
		return false, fmt.Errorf("invalid promotion storage entry %s", path)
	}
	return true, nil
}

func inspectPromotionJournal(dir, jobID string) (bool, error) {
	parent := filepath.Join(dir, promoteTransactionsDirName)
	if exists, err := promotionEntry(parent, os.ModeDir); err != nil || !exists {
		return false, err
	}
	legacy, err := promotionEntry(shippedPromoteJournalPath(dir, jobID), 0)
	if err != nil {
		return false, err
	}
	tx := promoteTransactionDir(dir, jobID)
	if exists, err := promotionEntry(tx, os.ModeDir); err != nil || !exists {
		return legacy, err
	}
	id, found, err := checkpoint.ReadTransactionID(tx)
	if err != nil {
		return false, err
	}
	if found && id != promoteTransactionID(jobID) {
		return false, fmt.Errorf("%w: promotion transaction identity mismatch for %s", checkpoint.ErrInvalidManifest, jobID)
	}
	if found && legacy {
		return false, fmt.Errorf("multiple promotion journals for %s", jobID)
	}
	return legacy || found, nil
}
