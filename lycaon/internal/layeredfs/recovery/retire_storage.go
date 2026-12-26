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

func (p *WorkingProof) retireBacking() error {
	if p.backing == "" {
		return nil
	}
	path := removalPath(p.backing)
	if !p.removing {
		identity, err := fspath.EntryIdentity(p.backing)
		if err != nil {
			return err
		}
		info, err := os.Lstat(p.backing)
		if err != nil || !os.SameFile(info, p.dir) {
			return errors.Join(ErrUnresolvedSettlement, err)
		}
		name := filepath.Base(p.backing)
		if err := fseffect.RenameGuarded(filepath.Dir(p.backing), name, filepath.Join(enginepaths.WorkerRemoving.Name(), name), identity); err != nil {
			return err
		}
	}
	staged, err := removingBacking(p.backing)
	if err != nil || staged == nil || !os.SameFile(staged, p.dir) {
		return errors.Join(ErrUnresolvedSettlement, err)
	}
	return clearDirEntries(path)
}

func (c *Coordinator) withdrawBacking(proof *WorkingProof) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	j, err := loadWorkerJournalLocked(c, proof.worker)
	if err != nil {
		return err
	}
	staged := *proof
	staged.removing = true
	if err := staged.validate(j); err != nil {
		return err
	}
	j.BackingDir = ""
	if err := saveWorkerJournalLocked(c, j); err != nil {
		return err
	}
	return os.Remove(removalPath(proof.backing))
}
