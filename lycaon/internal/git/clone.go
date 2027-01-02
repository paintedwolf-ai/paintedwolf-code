package git

import (
	"errors"
	"fmt"
	"os"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ErrCloneDestinationExists refuses every existing destination, including empty
// directories and dangling symlinks. Clone never adopts a pre-existing folder.
var ErrCloneDestinationExists = errors.New("clone destination already exists")

type cloneDestination struct {
	path string
	info os.FileInfo
}

// The destination lease covers the exclusive claim, clone, and rollback.
func claimCloneDestination(path string) (cloneDestination, error) {
	if err := os.Mkdir(path, 0o700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return cloneDestination{}, fmt.Errorf("%w: %s", ErrCloneDestinationExists, path)
		}
		return cloneDestination{}, fmt.Errorf("create clone destination: %w", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return cloneDestination{path: path}, fmt.Errorf("inspect clone destination: %w", err)
	}
	return cloneDestination{path: path, info: info}, nil
}

// CloneResult keeps Git's status separate from the result of removing a
// failed checkout. A concurrent writer can prevent complete rollback.
type CloneResult struct {
	Diagnostics []byte
	ExitCode    int
	Effect      toolcontract.EffectCertainty
	RollbackErr error
}

func (d cloneDestination) settle(diagnostics []byte, code int, err error) (CloneResult, error) {
	result := CloneResult{Diagnostics: diagnostics, ExitCode: code, Effect: toolcontract.EffectCompleted}
	if err != nil || code != 0 {
		result.RollbackErr = d.rollback()
		result.Effect = toolcontract.EffectNone
		if result.RollbackErr != nil {
			result.Effect = toolcontract.EffectUnknown
		}
	}
	return result, err
}

func (d cloneDestination) rollback() error {
	info, err := os.Lstat(d.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect failed clone destination: %w", err)
	}
	if !os.SameFile(d.info, info) {
		return fmt.Errorf("clone destination replaced; retained %s", d.path)
	}
	// Empty-directory removal preserves files added by concurrent writers.
	if err := os.Remove(d.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("failed clone retained at %s: %w", d.path, err)
	}
	return nil
}
