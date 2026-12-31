package checkpoint

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// OpenStoredManifest checks a publication without initializing a missing store.
func OpenStoredManifest(dir, id string) (*Store, Manifest, error) {
	if dir == "" {
		return nil, Manifest{}, ErrCheckpointNotFound
	}
	store := storeAt(dir)
	manifest, err := store.LoadManifest(id)
	if err != nil {
		return nil, Manifest{}, err
	}
	return store, manifest, nil
}

// LoadManifest reads, parses, and validates a published checkpoint manifest and its blobs.
func (s *Store) LoadManifest(checkpointID string) (Manifest, error) {
	m, err := s.ReadManifest(checkpointID)
	if err != nil {
		return Manifest{}, err
	}
	if err := s.validateManifestBlobs(m); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// ReadManifest reads a published manifest without verifying the blobs it names.
func (s *Store) ReadManifest(checkpointID string) (Manifest, error) {
	if strings.TrimSpace(checkpointID) == "" {
		return Manifest{}, ErrCheckpointNotFound
	}
	if !isSafeStoreID(checkpointID) {
		return Manifest{}, fmt.Errorf("%w: invalid checkpoint id %q", ErrInvalidManifest, checkpointID)
	}
	manifestPath := filepath.Join(s.checkpointsDir, checkpointID, "manifest.json")
	info, err := os.Lstat(manifestPath)
	if errors.Is(err, fs.ErrNotExist) {
		return Manifest{}, ErrCheckpointNotFound
	}
	if err != nil {
		return Manifest{}, err
	}
	if !info.Mode().IsRegular() {
		return Manifest{}, fmt.Errorf("%w: checkpoint manifest %q is not a file", ErrInvalidManifest, manifestPath)
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return Manifest{}, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, fmt.Errorf("%w: %w", ErrInvalidManifest, err)
	}
	if m.FormatVersion != FormatVersion || m.CheckpointID != checkpointID {
		return Manifest{}, fmt.Errorf("%w: version=%d id=%q", ErrInvalidManifest, m.FormatVersion, m.CheckpointID)
	}
	return m, nil
}

// ResultEntries returns the newest entry of every path that a checkpoint and the ones it builds on
// changed. The checkpoints in bases, and what is below them, belong to somebody else's result.
func ResultEntries(checkpointID string, bases []string, load func(id string) (Manifest, error)) (map[layeredfs.QualifiedPath]ManifestEntry, error) {
	seen := make(map[string]bool, len(bases))
	for _, base := range bases {
		seen[base] = true
	}
	entries := make(map[layeredfs.QualifiedPath]ManifestEntry)
	for pending := []string{checkpointID}; len(pending) > 0; {
		id := pending[0]
		pending = pending[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		manifest, err := load(id)
		if err != nil {
			return nil, err
		}
		for _, entry := range manifest.Entries {
			if _, newer := entries[entry.Path]; !newer {
				entries[entry.Path] = entry
			}
		}
		pending = append(pending, manifest.ParentCheckpoints...)
	}
	return entries, nil
}

func (s *Store) validateManifestBlobs(m Manifest) error {
	for _, entry := range m.Entries {
		if !entry.Deleted && entry.Kind == layeredfs.EntryRegular {
			if _, err := s.VerifyBlob(entry.Final.SHA256, entry.Final.Size); err != nil {
				return err
			}
		}
		if entry.Base.Kind == layeredfs.EntryRegular && entry.Base.SHA256 != "" {
			if _, err := s.VerifyBlob(entry.Base.SHA256, entry.Base.Size); err != nil {
				return err
			}
		}
	}
	return nil
}

// CheckpointIDs lists every checkpoint the store holds a folder or a retention record for.
func (s *Store) CheckpointIDs() ([]string, error) {
	folders, err := os.ReadDir(s.checkpointsDir)
	if err != nil {
		return nil, err
	}
	records, err := os.ReadDir(s.retentionDir)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]bool, len(folders))
	for _, d := range folders {
		if d.IsDir() {
			ids[d.Name()] = true
		}
	}
	for _, d := range records {
		if id, ok := strings.CutSuffix(d.Name(), ".json"); ok && !d.IsDir() {
			ids[id] = true
		}
	}
	return slices.Sorted(maps.Keys(ids)), nil
}

// LatestCheckpointID returns the ID of the most recently published checkpoint.
func (s *Store) LatestCheckpointID() (string, error) {
	raw, err := os.ReadFile(filepath.Join(s.rootDir, "latest"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", ErrCheckpointNotFound
		}
		return "", err
	}
	id := strings.TrimSpace(string(raw))
	if id == "" {
		return "", ErrCheckpointNotFound
	}
	return id, nil
}

// ReadEntryContent reads the immutable published content bytes for a regular file in checkpointID.
func (s *Store) ReadEntryContent(checkpointID string, qpath layeredfs.QualifiedPath) ([]byte, error) {
	m, err := s.LoadManifest(checkpointID)
	if err != nil {
		return nil, err
	}
	for _, e := range m.Entries {
		if e.Path == qpath {
			if e.Deleted || e.Kind != layeredfs.EntryRegular {
				return nil, fs.ErrNotExist
			}
			return s.ReadBlob(e.Final.SHA256)
		}
	}
	return nil, fs.ErrNotExist
}

// ReadBaseContent reads the immutable captured base bytes for a regular file in checkpointID.
func (s *Store) ReadBaseContent(checkpointID string, qpath layeredfs.QualifiedPath) ([]byte, error) {
	m, err := s.LoadManifest(checkpointID)
	if err != nil {
		return nil, err
	}
	for _, e := range m.Entries {
		if e.Path == qpath {
			if e.Base.Kind != layeredfs.EntryRegular {
				return nil, fs.ErrNotExist
			}
			return s.ReadBlob(e.Base.SHA256)
		}
	}
	return nil, fs.ErrNotExist
}

// OpenParentLayer mounts a published checkpoint as a read-only ParentLayer.
func (s *Store) OpenParentLayer(checkpointID string) (*CheckpointParentLayer, error) {
	m, err := s.LoadManifest(checkpointID)
	if err != nil {
		return nil, err
	}
	return NewCheckpointParentLayer(s, m)
}

// LoadRetentionRecord loads the retention record for checkpointID.
func (s *Store) LoadRetentionRecord(checkpointID string) (RetentionRecord, error) {
	if !isSafeStoreID(checkpointID) {
		return RetentionRecord{}, fmt.Errorf("%w: invalid checkpoint id %q", ErrInvalidManifest, checkpointID)
	}
	raw, err := os.ReadFile(filepath.Join(s.retentionDir, checkpointID+".json"))
	if err != nil {
		return RetentionRecord{}, err
	}
	var rec RetentionRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return RetentionRecord{}, err
	}
	return rec, nil
}

// LoadPromotionRecord loads a durable promotion journal record by transaction ID.
func (s *Store) LoadPromotionRecord(txID string) (PromotionJournalRecord, bool, error) {
	if !isSafeStoreID(txID) {
		return PromotionJournalRecord{}, false, fmt.Errorf("%w: invalid transaction id %q", ErrInvalidManifest, txID)
	}
	raw, err := os.ReadFile(filepath.Join(s.promotionsDir, txID+".json"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return PromotionJournalRecord{}, false, nil
		}
		return PromotionJournalRecord{}, false, err
	}
	var rec PromotionJournalRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return PromotionJournalRecord{}, false, err
	}
	if rec.TransactionID != txID || rec.State != PromotionStateApplied || !isSafeStoreID(rec.CheckpointID) ||
		rec.FilePromotionStatus != EffectCompleted || (rec.RefImportStatus != EffectCompleted && rec.RefImportStatus != EffectSkipped) {
		return PromotionJournalRecord{}, false, fmt.Errorf("%w: incomplete or mismatched promotion %q", ErrInvalidManifest, txID)
	}
	return rec, true, nil
}

func (pr *Promoter) savePromotionRecord(rec PromotionJournalRecord) error {
	if !isSafeStoreID(rec.TransactionID) {
		return fmt.Errorf("%w: invalid transaction id %q", ErrInvalidManifest, rec.TransactionID)
	}
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicJSONOrText(pr.cfg.Store.promotionsDir, rec.TransactionID+".json", raw, 0o600)
}
