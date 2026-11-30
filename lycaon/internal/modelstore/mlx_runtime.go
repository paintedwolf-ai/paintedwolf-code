package modelstore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/filelock"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fssync"
)

// ErrInterruptedMLXRuntime means the last host could not record the end of this model's MLX run.
var ErrInterruptedMLXRuntime = errors.New("the previous local model run ended unexpectedly; use the model repair action to retry")

// MLXRuntimeAttempt holds the profile lock and durable marker for one native process.
type MLXRuntimeAttempt struct {
	root   *os.Root
	lock   *os.File
	marker string
}

func mlxRuntimeMarker(identity string) (string, error) {
	if !digestShape.MatchString(identity) {
		return "", errors.New("modelstore: invalid MLX runtime identity")
	}
	return "mlx-run-" + identity, nil
}

// InterruptedMLXRuntime checks whether a run still has a durable marker.
// Callers use this only to choose a recovery action. BeginMLXRuntime arbitrates
// the actual load against any other process using the profile.
func (s *Store) InterruptedMLXRuntime(identity string) (_ bool, resultErr error) {
	marker, err := mlxRuntimeMarker(identity)
	if err != nil {
		return false, err
	}
	root, err := s.openRoot()
	if err != nil {
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	_, err = root.Lstat(marker)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	lock, err := filelock.Open(filepath.Join(s.root, "mlx-runtime.lock"))
	if err != nil {
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, lock.Close()) }()
	held, err := filelock.TryExclusive(lock)
	if err != nil || !held {
		return false, err
	}
	// A healthy runner can release its marker between the first stat and lock acquisition.
	_, err = root.Lstat(marker)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// BeginMLXRuntime records the attempt before native GPU work. Normal process
// teardown closes the attempt. A reboot cannot clear the marker, so the same
// model will wait for a person to retry.
func (s *Store) BeginMLXRuntime(identity string, retryInterrupted bool) (_ *MLXRuntimeAttempt, resultErr error) {
	marker, err := mlxRuntimeMarker(identity)
	if err != nil {
		return nil, err
	}
	root, err := s.openRoot()
	if err != nil {
		return nil, err
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, root.Close())
		}
	}()
	lock, err := filelock.Open(filepath.Join(s.root, "mlx-runtime.lock"))
	if err != nil {
		return nil, err
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, lock.Close())
		}
	}()
	held, err := filelock.TryExclusive(lock)
	if err != nil {
		return nil, err
	}
	if !held {
		return nil, errors.New("modelstore: another MLX runtime is active in this profile")
	}
	file, err := root.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	switch {
	case errors.Is(err, os.ErrExist):
		if !retryInterrupted {
			return nil, ErrInterruptedMLXRuntime
		}
		info, err := root.Lstat(marker)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Size() != 0 {
			return nil, errors.New("modelstore: invalid MLX runtime marker")
		}
	case err != nil:
		return nil, err
	default:
		if err := errors.Join(fssync.File(file), file.Close()); err != nil {
			return nil, errors.Join(err, root.Remove(marker))
		}
		if err := fseffect.SyncDirectory(root, "."); err != nil {
			return nil, errors.Join(err, root.Remove(marker))
		}
	}
	return &MLXRuntimeAttempt{root: root, lock: lock, marker: marker}, nil
}

func (a *MLXRuntimeAttempt) Close() error {
	err := a.root.Remove(a.marker)
	if err == nil {
		err = fseffect.SyncDirectory(a.root, ".")
	}
	if err != nil {
		err = fmt.Errorf("modelstore: finish MLX runtime: %w", err)
	}
	return errors.Join(err, a.root.Close(), a.lock.Close())
}

// Interrupt releases ownership while preserving the marker for explicit recovery.
func (a *MLXRuntimeAttempt) Interrupt() error {
	return errors.Join(a.root.Close(), a.lock.Close())
}
