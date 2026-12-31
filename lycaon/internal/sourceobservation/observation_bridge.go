package sourceobservation

import (
	"context"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/observation"
)

func normalizeFileDefaults(f File) File {
	if f.Provenance == "" {
		f.Provenance = observation.ProvenanceServerFSRequest
	}
	if f.Completeness == "" {
		f.Completeness = observation.CompletenessComplete
	}
	if f.Layer == "" {
		f.Layer = layeredfs.LayerTrunk
	}
	if f.Uncertain {
		f.Provenance = observation.ProvenanceUncertainOverflow
		f.Completeness = observation.CompletenessPartialKernelCached
	}
	return f
}

// DeletePaths removes paths that left the tree.
func (s *Store) DeletePaths(ctx context.Context, rootPath string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	database, err := s.open(ctx)
	if err != nil {
		return err
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, path := range paths {
		if _, err := tx.ExecContext(ctx, `DELETE FROM observed_files WHERE root_path = ? AND path = ?`, rootPath, path); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteRoot removes a detached root's rebuildable observations.
func (s *Store) DeleteRoot(ctx context.Context, rootPath string) error {
	database, err := s.open(ctx)
	if err != nil {
		return err
	}
	_, err = database.ExecContext(ctx, `DELETE FROM observed_files WHERE root_path = ?`, rootPath)
	return err
}

// Clear removes every rebuildable observation and compacts the cache file.
func (s *Store) Clear(ctx context.Context) error {
	database, err := s.open(ctx)
	if err != nil {
		return err
	}
	if _, err := database.ExecContext(ctx, `DELETE FROM observed_files`); err != nil {
		return err
	}
	_, err = database.ExecContext(ctx, `VACUUM`)
	return err
}

// Close releases the cache database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}
