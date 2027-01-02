package recovery

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// mountIdentities records which mount and processes each worker view has.
type mountIdentities struct {
	mountsDir string
	bootID    string
	writeHook func(dir, name string, raw []byte) error
	filesMu   sync.Mutex
	// identityMu serializes read-modify-write of a mount identity, since commands start concurrently.
	identityMu sync.Mutex
}

// RecordMountIdentity persists runtime mount and process lineage identity for a worker view.
func (m *mountIdentities) RecordMountIdentity(rec MountIdentityRecord) error {
	m.filesMu.Lock()
	defer m.filesMu.Unlock()
	if rec.WorkerID == "" || rec.ViewID == "" {
		return fmt.Errorf("%w: worker_id and view_id required", ErrCorruptRecoveryMetadata)
	}
	rec.FormatVersion = FormatVersion
	if rec.BootID == "" {
		rec.BootID = m.bootID
	}
	rec.UpdatedAt = time.Now().UTC()
	return writeAtomicJSON(m.writeHook, m.mountsDir, mountKey(rec.WorkerID, rec.ViewID)+".json", rec)
}

// LoadMountIdentity loads a worker view's recorded mount identity.
func (m *mountIdentities) LoadMountIdentity(workerID, viewID string) (MountIdentityRecord, bool, error) {
	m.filesMu.Lock()
	defer m.filesMu.Unlock()
	p := filepath.Join(m.mountsDir, mountKey(workerID, viewID)+".json")
	raw, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return MountIdentityRecord{}, false, nil
		}
		return MountIdentityRecord{}, false, err
	}
	var rec MountIdentityRecord
	if err := decodeVersionedJSON(raw, &rec); err != nil {
		return MountIdentityRecord{}, false, err
	}
	if rec.WorkerID != workerID || rec.ViewID != viewID {
		return MountIdentityRecord{}, false, fmt.Errorf("%w: mount identity mismatch", ErrCorruptRecoveryMetadata)
	}
	return rec, true, nil
}

// ListMountIdentities returns every recorded view identity of workerID. An unreadable record
// is refused: it may name a mount, so its absence cannot be assumed.
func (m *mountIdentities) ListMountIdentities(workerID string) ([]MountIdentityRecord, error) {
	m.filesMu.Lock()
	defer m.filesMu.Unlock()
	entries, err := os.ReadDir(m.mountsDir)
	if err != nil {
		return nil, err
	}
	prefix := workerID + "__"
	var out []MountIdentityRecord
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), prefix) || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(m.mountsDir, entry.Name()))
		if err != nil {
			return nil, err
		}
		var rec MountIdentityRecord
		if err := decodeVersionedJSON(raw, &rec); err != nil {
			return nil, err
		}
		// Worker ids may themselves contain the separator, so the prefix only narrows.
		if rec.WorkerID == workerID {
			out = append(out, rec)
		}
	}
	return out, nil
}

// RemoveMountIdentity deletes a settled worker view's mount identity record.
func (m *mountIdentities) RemoveMountIdentity(workerID, viewID string) error {
	m.filesMu.Lock()
	defer m.filesMu.Unlock()
	err := os.Remove(filepath.Join(m.mountsDir, mountKey(workerID, viewID)+".json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func mountKey(workerID, viewID string) string {
	return workerID + "__" + viewID
}
