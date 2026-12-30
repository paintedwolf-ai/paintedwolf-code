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
	"github.com/lycaon/lycaon/pkg/api"
)

// The lock, journal and spilled result belong to the same host directory.
func (s *MergeService) hostDataDirFor(task *api.WorkerTask) (string, error) {
	if task == nil {
		return "", errors.New("promotion requires a worker task")
	}
	id := strings.TrimSpace(task.ProjectID)
	if id == "" {
		path := project.PathKeyedHostDataDir(s.DataDir, task.WorkspacePath)
		if path == "" {
			return "", errors.New("no project or path for promotion")
		}
		id = filepath.Base(path)
	}
	dir, err := project.EnsureHostDataDir(s.DataDir, id)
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

func (s *MergeService) lockPromotion(ctx context.Context, task *api.WorkerTask) (*promoteFileLock, error) {
	dir, err := s.hostDataDirFor(task)
	if err != nil {
		return nil, err
	}
	return acquirePromoteFileLock(ctx, dir)
}

// Shipped builds could use a path key even for a project with an ID.
// The project may since have moved. Check every possible store and both
// formats before allowing the first rollback to change a file.
func (s *MergeService) recoverLanding(ctx context.Context, task *api.WorkerTask, jobID string) error {
	current, err := s.hostDataDirFor(task)
	if err != nil {
		return err
	}
	dirs, err := project.PathKeyedHostDataDirs(s.DataDir)
	if err != nil {
		return err
	}
	var journal string
	for _, dir := range append(dirs, current) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if dir == journal {
			continue
		}
		found, err := inspectPromotionJournal(dir, jobID)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		if journal != "" {
			return fmt.Errorf("multiple promotion journals for %s", jobID)
		}
		journal = dir
	}
	if journal == "" {
		return nil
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

func inspectPromotionJournal(dir, jobID string) (bool, error) {
	parent := filepath.Join(dir, promoteTransactionsDirName)
	info, err := os.Lstat(parent)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, fmt.Errorf("invalid promotion journal directory %s", parent)
	}
	shipped := shippedPromoteJournalPath(dir, jobID)
	info, err = os.Lstat(shipped)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	legacy := err == nil
	if legacy && !info.Mode().IsRegular() {
		return false, fmt.Errorf("invalid promotion journal %s", shipped)
	}
	tx := promoteTransactionDir(dir, jobID)
	info, err = os.Lstat(tx)
	if errors.Is(err, os.ErrNotExist) {
		return legacy, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, fmt.Errorf("invalid promotion transaction directory %s", tx)
	}
	id, found, err := checkpoint.ReadTransactionID(tx)
	if err != nil {
		return false, err
	}
	if found && id != promoteTransactionID(jobID) {
		return false, fmt.Errorf("promotion transaction identity mismatch for %s", jobID)
	}
	if found && legacy {
		return false, fmt.Errorf("multiple promotion journals for %s", jobID)
	}
	return legacy || found, nil
}
