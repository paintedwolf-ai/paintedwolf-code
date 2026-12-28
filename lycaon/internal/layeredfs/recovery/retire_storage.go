package recovery

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

func removalPath(backing string) string {
	return filepath.Join(filepath.Dir(backing), enginepaths.WorkerRemoving.Name(), filepath.Base(backing))
}

// A stop during deletion leaves the renamed directory in place until
// the journal is gone. Never take the absence of a live folder as proof.
func removingBacking(backing string) (os.FileInfo, error) {
	if backing == "" {
		return nil, nil
	}
	name := filepath.Base(backing)
	if !filepath.IsAbs(backing) || filepath.Clean(backing) != backing || !filepath.IsLocal(name) ||
		name != strings.TrimSpace(name) || name == enginepaths.WorkerRemoving.Name() {
		return nil, ErrCorruptRecoveryMetadata
	}
	path := removalPath(backing)
	parent, err := os.Lstat(filepath.Dir(path))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !parent.IsDir() {
		return nil, errors.Join(ErrCorruptRecoveryMetadata, err)
	}
	staged, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !staged.IsDir() {
		return nil, errors.Join(ErrCorruptRecoveryMetadata, err)
	}
	if _, err := os.Lstat(backing); !errors.Is(err, os.ErrNotExist) {
		return nil, errors.Join(ErrUnresolvedSettlement, err)
	}
	return staged, nil
}

// FinishWithdrawal completes the last unlink after the journal dropped
// the address. Neither a live directory nor any remaining content is ours.
func (p *WorkingProof) FinishWithdrawal(initial, rebuilt string) error {
	if p.coordinator == nil || p.backing != "" {
		return ErrUnresolvedSettlement
	}
	var pending string
	for _, path := range []string{initial, rebuilt} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return errors.Join(ErrUnresolvedSettlement, err)
		}
		staged, err := removingBacking(path)
		if err != nil {
			return err
		}
		if staged != nil {
			if pending != "" {
				return ErrUnresolvedSettlement
			}
			pending = removalPath(path)
		}
	}
	if pending == "" {
		return nil
	}
	return os.Remove(pending)
}

// MoveToRemoving moves the storage alongside a previously moved tree.
// Neither can be cleared until both are out of their live locations.
func (p *WorkingProof) MoveToRemoving() error {
	if p.coordinator == nil {
		return ErrUnresolvedSettlement
	}
	if err := injectFault(p.coordinator, PhaseRelease, "before_storage_move"); err != nil {
		return err
	}
	if p.backing == "" {
		return nil
	}
	if !p.removing {
		j, err := p.coordinator.LoadWorkerJournal(p.worker)
		if err != nil {
			return err
		}
		if err := p.validate(j); err != nil {
			return err
		}
		identity, err := fspath.EntryIdentity(p.backing)
		if err != nil {
			return err
		}
		info, err := os.Lstat(p.backing)
		if err != nil || !os.SameFile(info, p.dir) {
			return errors.Join(ErrUnresolvedSettlement, err)
		}
		name := filepath.Base(p.backing)
		defer fseffect.ReleaseCachedParents(filepath.Dir(p.backing))
		if err := fseffect.RenameGuarded(filepath.Dir(p.backing), name, filepath.Join(enginepaths.WorkerRemoving.Name(), name), identity); err != nil {
			return err
		}
	}
	staged, err := removingBacking(p.backing)
	if err != nil || staged == nil || !os.SameFile(staged, p.dir) {
		return errors.Join(ErrUnresolvedSettlement, err)
	}
	p.removing = true
	return injectFault(p.coordinator, PhaseRelease, "after_storage_move")
}

func (p *WorkingProof) retireBacking() error {
	if p.backing == "" {
		return nil
	}
	if err := p.MoveToRemoving(); err != nil {
		return err
	}
	return clearDirEntries(removalPath(p.backing))
}

func (c *Coordinator) withdrawBacking(proof *WorkingProof) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	j, err := loadWorkerJournalLocked(c, proof.worker)
	if err != nil {
		return err
	}
	if err := proof.validate(j); err != nil {
		return err
	}
	j.BackingDir = ""
	if err := saveWorkerJournalLocked(c, j); err != nil {
		return err
	}
	if err := injectFault(c, PhaseRelease, "after_storage_withdrawal"); err != nil {
		return err
	}
	return os.Remove(removalPath(proof.backing))
}
