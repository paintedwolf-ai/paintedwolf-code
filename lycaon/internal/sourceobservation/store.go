// Package sourceobservation stores the rebuildable stat-to-digest index a
// capture reuses: one row per file the host has read, with the stat facts
// that vouch for the digest until the file changes.
package sourceobservation

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/observation"
	_ "modernc.org/sqlite"
)

const schemaVersion = 4
const openLockShards = 32

var openLocks [openLockShards]sync.Mutex

const schema = `
CREATE TABLE IF NOT EXISTS observed_files (
    root_path TEXT NOT NULL,
    path TEXT NOT NULL,
    sha256 TEXT NOT NULL,
    git_oid TEXT NOT NULL,
    size INTEGER NOT NULL CHECK (size >= 0),
    mode INTEGER NOT NULL,
    modified_ns INTEGER NOT NULL,
    provenance TEXT NOT NULL DEFAULT 'server_fs_request',
    completeness TEXT NOT NULL DEFAULT 'exact',
    layer TEXT NOT NULL DEFAULT 'trunk',
    uncertain INTEGER NOT NULL DEFAULT 0,
    source_generation INTEGER NOT NULL DEFAULT 0,
    proof_device INTEGER NOT NULL,
    proof_inode INTEGER NOT NULL,
    proof_changed_ns INTEGER NOT NULL,
    proof_links INTEGER NOT NULL,
    PRIMARY KEY (root_path, path)
) STRICT, WITHOUT ROWID;
PRAGMA user_version = 4;
`
const selectFile = `
SELECT path, sha256, git_oid, size, mode, modified_ns,
       provenance, completeness, layer, uncertain, source_generation,
       proof_device, proof_inode, proof_changed_ns, proof_links
FROM observed_files WHERE root_path = ? AND path = ?`

// File is one file's last verified digests, provenance, layer, and stat/inode facts.
type File struct {
	Path             string
	SHA256           string
	GitOID           string
	Size             int64
	Mode             int64
	ModifiedNS       int64
	Provenance       observation.ObservationProvenance
	Completeness     observation.AttributionCompleteness
	Layer            layeredfs.LayerSource
	Uncertain        bool
	SourceGeneration uint64
	// Settled is the native observation under which the file system proves these
	// digests for as long as it stays equal. The zero value proves nothing.
	Settled fspath.FileObservation
}

// Store is an explicitly rebuildable SQLite index separate from user history.
type Store struct {
	path string
	once sync.Once
	db   *sql.DB
	err  error
}

// New creates a lazy observation store at path.
func New(path string) *Store {
	return &Store{path: filepath.Clean(strings.TrimSpace(path))}
}

func (s *Store) open(ctx context.Context) (*sql.DB, error) {
	if s == nil || s.path == "" || s.path == "." {
		return nil, errors.New("source observation path is not configured")
	}
	s.once.Do(func() {
		lock := observationOpenLock(s.path)
		lock.Lock()
		defer lock.Unlock()
		s.db, s.err = open(context.WithoutCancel(ctx), s.path)
	})
	return s.db, s.err
}

func observationOpenLock(path string) *sync.Mutex {
	index := crc32.ChecksumIEEE([]byte(filepath.Clean(path))) % openLockShards
	return &openLocks[index]
}

func open(ctx context.Context, path string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	fresh, err := freshObservationFile(path)
	if err != nil {
		return nil, err
	}
	database, err := openFile(path)
	if err != nil {
		return nil, err
	}
	var version int
	versionErr := database.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version)
	rebuild := versionErr != nil || (version != schemaVersion && (version != 0 || !fresh))
	if rebuild {
		if err := database.Close(); err != nil {
			return nil, err
		}
		if err := removeFiles(path); err != nil {
			return nil, err
		}
		database, err = openFile(path)
		if err != nil {
			return nil, err
		}
		version = 0
	}
	if version == 0 {
		if _, err := database.ExecContext(ctx, schema); err != nil {
			_ = database.Close()
			return nil, fmt.Errorf("create source observation cache: %w", err)
		}
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = database.Close()
		return nil, err
	}
	return database, nil
}

func openFile(path string) (*sql.DB, error) {
	database, err := sql.Open("sqlite", "file:"+path+"?_txlock=immediate&_pragma=busy_timeout(10000)")
	if err != nil {
		return nil, err
	}
	database.SetMaxOpenConns(1)
	return database, nil
}

func freshObservationFile(path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return info.Size() == 0, nil
}

func removeFiles(path string) error {
	for _, candidate := range enginepaths.SQLiteFiles(path) {
		if err := os.Remove(candidate); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// Get returns one path's observation, or false when none is held.
func (s *Store) Get(ctx context.Context, rootPath, path string) (File, bool, error) {
	database, err := s.open(ctx)
	if err != nil {
		return File{}, false, err
	}
	return scanFile(database.QueryRowContext(ctx, selectFile, rootPath, path))
}

// Reader answers many point lookups through one prepared statement, which
// is what a survey of a large root does.
type Reader struct {
	stmt *sql.Stmt
}

// Reader prepares the lookup a capture repeats for every file it meets.
func (s *Store) Reader(ctx context.Context) (*Reader, error) {
	database, err := s.open(ctx)
	if err != nil {
		return nil, err
	}
	stmt, err := database.PrepareContext(ctx, selectFile)
	if err != nil {
		return nil, err
	}
	return &Reader{stmt: stmt}, nil
}

// Get returns one path's observation, or false when none is held.
func (r *Reader) Get(ctx context.Context, rootPath, path string) (File, bool, error) {
	return scanFile(r.stmt.QueryRowContext(ctx, rootPath, path))
}

// Close releases the prepared statement.
func (r *Reader) Close() error {
	if r == nil || r.stmt == nil {
		return nil
	}
	return r.stmt.Close()
}

func scanFile(row *sql.Row) (File, bool, error) {
	var file File
	var prov, comp, layer string
	var uncertain int64
	var gen, device, inode, changed, links int64
	err := row.Scan(
		&file.Path, &file.SHA256, &file.GitOID, &file.Size, &file.Mode, &file.ModifiedNS,
		&prov, &comp, &layer, &uncertain, &gen,
		&device, &inode, &changed, &links,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return File{}, false, nil
	}
	if err != nil {
		return File{}, false, err
	}
	file.Provenance = observation.ObservationProvenance(prov)
	file.Completeness = observation.AttributionCompleteness(comp)
	file.Layer = layeredfs.LayerSource(layer)
	file.Uncertain = uncertain != 0
	file.SourceGeneration = uint64(gen) //nolint:gosec // SQLite holds 64-bit values signed; they round-trip bit for bit.
	if changed != 0 {
		file.Settled = fspath.FileObservation{
			Identity: fspath.AllocationIdentity{Device: uint64(device), Inode: uint64(inode)}, //nolint:gosec // SQLite holds 64-bit values signed; they round-trip bit for bit.
			Changed:  changed, Size: file.Size, Links: uint64(links), Known: true,             //nolint:gosec // SQLite holds 64-bit values signed; they round-trip bit for bit.
		}
	}
	return file, true, nil
}

// ForEachPath streams one root's observed paths in byte order, so a survey
// can compare them with what it admitted without holding either set.
func (s *Store) ForEachPath(ctx context.Context, rootPath string, fn func(path string) error) error {
	database, err := s.open(ctx)
	if err != nil {
		return err
	}
	rows, err := database.QueryContext(ctx, `SELECT path FROM observed_files WHERE root_path = ? ORDER BY path`, rootPath)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return err
		}
		if err := fn(path); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Put stores a batch captured from one root atomically.
func (s *Store) Put(ctx context.Context, rootPath string, files []File) error {
	if len(files) == 0 {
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
	for _, file := range files {
		norm := normalizeFileDefaults(file)
		uncertainInt := int64(0)
		if norm.Uncertain {
			uncertainInt = 1
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO observed_files (root_path, path, sha256, git_oid, size, mode, modified_ns, provenance, completeness, layer, uncertain, source_generation, proof_device, proof_inode, proof_changed_ns, proof_links)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(root_path, path) DO UPDATE SET
sha256=excluded.sha256, git_oid=excluded.git_oid, size=excluded.size, mode=excluded.mode, modified_ns=excluded.modified_ns,
provenance=excluded.provenance, completeness=excluded.completeness, layer=excluded.layer,
uncertain=excluded.uncertain, source_generation=excluded.source_generation,
proof_device=excluded.proof_device, proof_inode=excluded.proof_inode, proof_changed_ns=excluded.proof_changed_ns, proof_links=excluded.proof_links
WHERE observed_files.layer != 'private' OR excluded.layer = 'private'`,
			rootPath, norm.Path, norm.SHA256, norm.GitOID, norm.Size, norm.Mode, norm.ModifiedNS,
			string(norm.Provenance), string(norm.Completeness), string(norm.Layer),
			uncertainInt, int64(norm.SourceGeneration), //nolint:gosec // SQLite holds 64-bit values signed; they round-trip bit for bit.
			int64(norm.Settled.Identity.Device), int64(norm.Settled.Identity.Inode), //nolint:gosec // SQLite holds 64-bit values signed; they round-trip bit for bit.
			norm.Settled.Changed, int64(norm.Settled.Links)); err != nil { //nolint:gosec // SQLite holds 64-bit values signed; they round-trip bit for bit.
			return err
		}
	}
	return tx.Commit()
}
