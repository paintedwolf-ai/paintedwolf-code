package sourcecatalog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	catalogdb "github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/workcount"
)

const (
	declarationStoreDirName = "declarations-v1"
	declarationFileSuffix   = ".db"
	defaultDeclBatchSize    = 32
)

// declarationSchema is the derived SQLite schema for persisted per-revision
// source declarations. No source line text or credential values are stored.
const declarationSchema = `
CREATE TABLE IF NOT EXISTS decl_meta (
	id INTEGER PRIMARY KEY CHECK(id=1),
	parser_version TEXT NOT NULL,
	revision INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS decl_files (
	path TEXT PRIMARY KEY,
	revision_key TEXT NOT NULL,
	parser_version TEXT NOT NULL,
	state TEXT NOT NULL CHECK(state IN ('complete','empty','error')),
	error_msg TEXT NOT NULL DEFAULT ''
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS decl_rows (
	name TEXT NOT NULL,
	fold_key TEXT NOT NULL,
	kind TEXT NOT NULL,
	path TEXT NOT NULL,
	line INTEGER NOT NULL,
	ordinal INTEGER NOT NULL,
	revision_key TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS decl_by_name ON decl_rows(name, path, line, kind, ordinal);
CREATE INDEX IF NOT EXISTS decl_by_fold ON decl_rows(fold_key, path, line, kind, ordinal);
CREATE INDEX IF NOT EXISTS decl_by_path ON decl_rows(path);
`

// DeclarationState records whether a file's persisted declarations are complete.
type DeclarationState string

const (
	DeclarationStateComplete DeclarationState = "complete"
	DeclarationStateEmpty    DeclarationState = "empty"
	DeclarationStateError    DeclarationState = "error"
)

// ExtractedDeclaration is one verified declaration returned by a DeclarationExtractor.
type ExtractedDeclaration struct {
	Name    string
	Kind    string
	Line    int // 1-based
	Ordinal int
}

// DeclarationExtraction is the outcome of analyzing one source file's bytes.
type DeclarationExtraction struct {
	Declarations []ExtractedDeclaration
	// Supported is false when the file format has no declaration provider.
	Supported bool
	// Partial indicates a parse error occurred even if partial declarations
	// were produced; partial parses must NOT certify completeness.
	Partial bool
	Err     error
}

// DeclarationExtractor extracts verified source declarations from file bytes.
// Implementations must exclude synthetic headings and never include source text.
type DeclarationExtractor interface {
	ParserVersion() string
	ExtractDeclarations(ctx context.Context, relPath string, content []byte) DeclarationExtraction
}

// DeclarationDraftOverlay maps root-relative slash paths to live unsaved
// document bytes for a single session. Drafts shadow all persisted disk rows
// for those paths without writing to the shared persistent store.
type DeclarationDraftOverlay map[string][]byte

// DeclarationRow is one persisted or draft-overlaid source declaration.
type DeclarationRow struct {
	Name        string
	FoldKey     string
	Kind        string
	Path        string
	Line        int // 1-based
	Ordinal     int
	RevisionKey string
	FromDraft   bool
}

// DeclarationFileError reports a read or parse error for an admitted file.
type DeclarationFileError struct {
	Path  string
	Error string
}

// DeclarationQuery selects declarations from a root's declaration inventory.
type DeclarationQuery struct {
	ProjectID     string
	Root          Root
	Scope         FileScope
	SubtreePrefix string
	// Name selects exact matches (subject to FoldCase).
	Name string
	// Prefix selects prefix matches (subject to FoldCase).
	Prefix string
	// FoldCase matches against fold_key (case-insensitive) instead of exact name bytes.
	FoldCase bool
	// Drafts overlays session-scoped unsaved document bytes without mutating shared storage.
	Drafts DeclarationDraftOverlay
	// Extractor parses source files when warming or analyzing drafts.
	// If nil, TreeStores' configured default extractor is used.
	Extractor DeclarationExtractor
	// Admits optionally filters admitted root-relative paths before reading/returning.
	Admits func(relPath string) bool
	// MaxFilesPerBatch bounds per-transaction work during cold/stale scanning.
	// Zero uses defaultDeclBatchSize.
	MaxFilesPerBatch int
	// WarmOnly skips scanning missing/stale files and returns only already-persisted
	// rows (plus drafts), reporting Incomplete=true if any files were uncovered.
	WarmOnly bool
	// Limit optionally caps returned rows when positive; zero means complete
	// unbounded enumeration (used by readtags --project-tags).
	Limit int
}

// DeclarationResult is the output of EnumerateDeclarations.
type DeclarationResult struct {
	Rows          []DeclarationRow
	Errors        []DeclarationFileError
	Incomplete    bool
	Limited       bool
	FilesScanned  int
	FilesReused   int
	FilesErrored  int
	RowsExamined  int64
	ParserVersion string
	Revision      uint64
}

type declFileRecord struct {
	path          string
	revisionKey   string
	parserVersion string
	state         DeclarationState
	errorMsg      string
}

type declFileUpdate struct {
	path        string
	revisionKey string
	state       DeclarationState
	errorMsg    string
	rows        []DeclarationRow
}

// declarationStore owns one root's derived SQLite declaration inventory and
// coalesces background warming for that root.
type declarationStore struct {
	projectID string
	root      Root
	file      string

	// writeMu serializes SQLite write transactions and parser-version resets.
	writeMu sync.Mutex

	mu        sync.Mutex
	retired   bool
	dirty     map[string]struct{}
	dirtyAll  bool
	warming   bool
	warmDone  chan struct{}
	warmCancel context.CancelFunc
}

var (
	declRowsExamined = workcount.For("catalog_declaration_rows_examined")
	declFilesScanned = workcount.For("catalog_declaration_files_scanned")
	declFilesReused  = workcount.For("catalog_declaration_files_reused")
)

// CompareDeclarationOrder compares two declarations by the canonical readtags
// order: unsigned name bytes, unsigned path bytes, 1-based line, unsigned kind
// bytes, and parser ordinal.
func CompareDeclarationOrder(a, b DeclarationRow) int {
	if cmp := strings.Compare(a.Name, b.Name); cmp != 0 {
		return cmp
	}
	if cmp := strings.Compare(a.Path, b.Path); cmp != 0 {
		return cmp
	}
	if a.Line != b.Line {
		if a.Line < b.Line {
			return -1
		}
		return 1
	}
	if cmp := strings.Compare(a.Kind, b.Kind); cmp != 0 {
		return cmp
	}
	if a.Ordinal != b.Ordinal {
		if a.Ordinal < b.Ordinal {
			return -1
		}
		return 1
	}
	return 0
}

// SetDeclarationExtractor installs the default extractor used when a
// DeclarationQuery omits Extractor.
func (c *TreeStores) SetDeclarationExtractor(extractor DeclarationExtractor) {
	if c == nil {
		return
	}
	c.declMu.Lock()
	c.declExtractor = extractor
	c.declMu.Unlock()
}

func (c *TreeStores) defaultDeclarationExtractor() DeclarationExtractor {
	if c == nil {
		return nil
	}
	c.declMu.Lock()
	ex := c.declExtractor
	c.declMu.Unlock()
	return ex
}

func (c *TreeStores) declarationDirPath() (string, error) {
	if c.treeDir != "" {
		return filepath.Join(c.treeDir, declarationStoreDirName), nil
	}
	base, err := configdir.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(enginepaths.SourceCatalogCacheRootUnder(base), declarationStoreDirName), nil
}

func (c *TreeStores) declarationStoreFor(projectID string, root Root) (*declarationStore, error) {
	cleaned, err := cleanRoots([]Root{root})
	if err != nil {
		return nil, err
	}
	root = cleaned[0]
	key := rootKey(projectID, root)

	c.declMu.Lock()
	if c.declStores == nil {
		c.declStores = make(map[string]*declarationStore)
	}
	if existing, ok := c.declStores[key]; ok && existing != nil {
		existing.mu.Lock()
		retired := existing.retired
		existing.mu.Unlock()
		if !retired {
			c.declMu.Unlock()
			return existing, nil
		}
	}
	c.declMu.Unlock()

	dir, err := c.declarationDirPath()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(declarationSchema + "\x00" + key))
	file := filepath.Join(dir, hex.EncodeToString(sum[:])+declarationFileSuffix)

	c.declMu.Lock()
	defer c.declMu.Unlock()
	if c.declStores == nil {
		c.declStores = make(map[string]*declarationStore)
	}
	if existing, ok := c.declStores[key]; ok && existing != nil {
		existing.mu.Lock()
		retired := existing.retired
		existing.mu.Unlock()
		if !retired {
			return existing, nil
		}
	}
	s := &declarationStore{
		projectID: projectID,
		root:      root,
		file:      file,
	}
	c.declStores[key] = s
	return s, nil
}

func openDeclarationDB(ctx context.Context, file string) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: file}
	db, err := catalogdb.OpenCatalog(u.String() + fmt.Sprintf(
		"?_pragma=auto_vacuum(INCREMENTAL)&_pragma=busy_timeout(%d)&_pragma=cache_size(-4096)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=journal_size_limit(%d)&_pragma=temp_store(MEMORY)",
		treeBusyTimeoutMS, treeJournalSizeLimit,
	))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.ExecContext(ctx, declarationSchema); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// ensureParserVersion checks decl_meta.parser_version and atomically discards
// stale persisted rows if the parser version changed (including recovery after
// an interrupted upgrade).
func ensureDeclarationParserVersion(ctx context.Context, db *sql.DB, parserVersion string) (uint64, bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var storedVersion string
	var revision uint64
	err = tx.QueryRowContext(ctx, "SELECT parser_version, revision FROM decl_meta WHERE id=1").Scan(&storedVersion, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		now := time.Now().UnixNano()
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO decl_meta(id, parser_version, revision, updated_at) VALUES(1, ?, 1, ?)",
			parserVersion, now,
		); err != nil {
			return 0, false, err
		}
		if err := tx.Commit(); err != nil {
			return 0, false, err
		}
		return 1, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if storedVersion == parserVersion {
		return revision, false, nil
	}

	// Parser version changed: discard all stale rows and files transactionally.
	if _, err := tx.ExecContext(ctx, "DELETE FROM decl_rows"); err != nil {
		return 0, false, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM decl_files"); err != nil {
		return 0, false, err
	}
	now := time.Now().UnixNano()
	newRev := revision + 1
	if _, err := tx.ExecContext(ctx,
		"UPDATE decl_meta SET parser_version=?, revision=?, updated_at=? WHERE id=1",
		parserVersion, newRev, now,
	); err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return newRev, true, nil
}

func loadDeclFiles(ctx context.Context, db *sql.DB) (map[string]declFileRecord, error) {
	rows, err := db.QueryContext(ctx, "SELECT path, revision_key, parser_version, state, error_msg FROM decl_files")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]declFileRecord)
	for rows.Next() {
		var rec declFileRecord
		var state string
		if err := rows.Scan(&rec.path, &rec.revisionKey, &rec.parserVersion, &state, &rec.errorMsg); err != nil {
			return nil, err
		}
		rec.state = DeclarationState(state)
		out[rec.path] = rec
	}
	return out, rows.Err()
}

// applyDeclUpdates atomically replaces per-file declarations and removes
// tombstoned paths in a single SQLite transaction.
func applyDeclUpdates(ctx context.Context, db *sql.DB, parserVersion string, updates []declFileUpdate, tombstones []string) (uint64, error) {
	if len(updates) == 0 && len(tombstones) == 0 {
		var rev uint64
		_ = db.QueryRowContext(ctx, "SELECT revision FROM decl_meta WHERE id=1").Scan(&rev)
		return rev, nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	delRows, err := tx.PrepareContext(ctx, "DELETE FROM decl_rows WHERE path=?")
	if err != nil {
		return 0, err
	}
	defer func() { _ = delRows.Close() }()

	delFile, err := tx.PrepareContext(ctx, "DELETE FROM decl_files WHERE path=?")
	if err != nil {
		return 0, err
	}
	defer func() { _ = delFile.Close() }()

	for _, rel := range tombstones {
		if _, err := delRows.ExecContext(ctx, rel); err != nil {
			return 0, err
		}
		if _, err := delFile.ExecContext(ctx, rel); err != nil {
			return 0, err
		}
	}

	if len(updates) > 0 {
		upsertFile, err := tx.PrepareContext(ctx,
			`INSERT INTO decl_files(path, revision_key, parser_version, state, error_msg)
			 VALUES(?, ?, ?, ?, ?)
			 ON CONFLICT(path) DO UPDATE SET
			   revision_key=excluded.revision_key,
			   parser_version=excluded.parser_version,
			   state=excluded.state,
			   error_msg=excluded.error_msg`)
		if err != nil {
			return 0, err
		}
		defer func() { _ = upsertFile.Close() }()

		insRow, err := tx.PrepareContext(ctx,
			`INSERT INTO decl_rows(name, fold_key, kind, path, line, ordinal, revision_key)
			 VALUES(?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return 0, err
		}
		defer func() { _ = insRow.Close() }()

		for _, u := range updates {
			if _, err := delRows.ExecContext(ctx, u.path); err != nil {
				return 0, err
			}
			if _, err := upsertFile.ExecContext(ctx, u.path, u.revisionKey, parserVersion, string(u.state), u.errorMsg); err != nil {
				return 0, err
			}
			// Never persist declaration rows for errored/partial files.
			if u.state != DeclarationStateComplete {
				continue
			}
			for _, row := range u.rows {
				if _, err := insRow.ExecContext(ctx, row.Name, row.FoldKey, row.Kind, row.Path, row.Line, row.Ordinal, u.revisionKey); err != nil {
					return 0, err
				}
			}
		}
	}

	var revision uint64
	now := time.Now().UnixNano()
	if err := tx.QueryRowContext(ctx,
		`UPDATE decl_meta SET revision=revision+1, updated_at=? WHERE id=1 RETURNING revision`, now,
	).Scan(&revision); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return revision, nil
}

// prefixUpperBound computes the smallest byte string strictly greater than all
// strings starting with prefix, or ("", false) when all bytes are 0xFF.
func prefixUpperBound(prefix string) (string, bool) {
	b := []byte(prefix)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			out := make([]byte, i+1)
			copy(out, b[:i])
			out[i] = b[i] + 1
			return string(out), true
		}
	}
	return "", false
}

func queryPersistedDeclarations(ctx context.Context, db *sql.DB, req DeclarationQuery, draftPaths map[string]struct{}, subtree string) ([]DeclarationRow, int64, error) {
	var (
		query string
		args  []any
	)
	switch {
	case req.Name != "" && !req.FoldCase:
		query = "SELECT name, fold_key, kind, path, line, ordinal, revision_key FROM decl_rows INDEXED BY decl_by_name WHERE name=? ORDER BY name, path, line, kind, ordinal"
		args = []any{req.Name}
	case req.Name != "" && req.FoldCase:
		query = "SELECT name, fold_key, kind, path, line, ordinal, revision_key FROM decl_rows INDEXED BY decl_by_fold WHERE fold_key=? ORDER BY name, path, line, kind, ordinal"
		args = []any{strings.ToLower(req.Name)}
	case req.Prefix != "" && !req.FoldCase:
		if upper, ok := prefixUpperBound(req.Prefix); ok {
			query = "SELECT name, fold_key, kind, path, line, ordinal, revision_key FROM decl_rows INDEXED BY decl_by_name WHERE name>=? AND name<? ORDER BY name, path, line, kind, ordinal"
			args = []any{req.Prefix, upper}
		} else {
			query = "SELECT name, fold_key, kind, path, line, ordinal, revision_key FROM decl_rows INDEXED BY decl_by_name WHERE name>=? ORDER BY name, path, line, kind, ordinal"
			args = []any{req.Prefix}
		}
	case req.Prefix != "" && req.FoldCase:
		folded := strings.ToLower(req.Prefix)
		if upper, ok := prefixUpperBound(folded); ok {
			query = "SELECT name, fold_key, kind, path, line, ordinal, revision_key FROM decl_rows INDEXED BY decl_by_fold WHERE fold_key>=? AND fold_key<? ORDER BY name, path, line, kind, ordinal"
			args = []any{folded, upper}
		} else {
			query = "SELECT name, fold_key, kind, path, line, ordinal, revision_key FROM decl_rows INDEXED BY decl_by_fold WHERE fold_key>=? ORDER BY name, path, line, kind, ordinal"
			args = []any{folded}
		}
	default:
		query = "SELECT name, fold_key, kind, path, line, ordinal, revision_key FROM decl_rows INDEXED BY decl_by_name ORDER BY name, path, line, kind, ordinal"
	}

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	var out []DeclarationRow
	var examined int64
	for rows.Next() {
		var r DeclarationRow
		if err := rows.Scan(&r.Name, &r.FoldKey, &r.Kind, &r.Path, &r.Line, &r.Ordinal, &r.RevisionKey); err != nil {
			return nil, examined, err
		}
		examined++
		if _, shadowed := draftPaths[r.Path]; shadowed {
			continue
		}
		if !pathInSubtree(r.Path, subtree) {
			continue
		}
		if req.Admits != nil && !req.Admits(r.Path) {
			continue
		}
		out = append(out, r)
	}
	return out, examined, rows.Err()
}

func pathInSubtree(rel, subtree string) bool {
	if subtree == "" || subtree == "." {
		return true
	}
	return rel == subtree || strings.HasPrefix(rel, subtree+"/")
}

func normalizeDraftOverlay(drafts DeclarationDraftOverlay) map[string][]byte {
	if len(drafts) == 0 {
		return nil
	}
	out := make(map[string][]byte, len(drafts))
	for raw, data := range drafts {
		rel := normalizeDeclRelPath(raw)
		if rel == "" {
			continue
		}
		out[rel] = data
	}
	return out
}

func normalizeDeclRelPath(raw string) string {
	cleaned := path.Clean(strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/")))
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return ""
	}
	return cleaned
}

func declarationMatchesFilter(row DeclarationRow, req DeclarationQuery) bool {
	if req.Name != "" {
		if req.FoldCase {
			return row.FoldKey == strings.ToLower(req.Name)
		}
		return row.Name == req.Name
	}
	if req.Prefix != "" {
		if req.FoldCase {
			return strings.HasPrefix(row.FoldKey, strings.ToLower(req.Prefix))
		}
		return strings.HasPrefix(row.Name, req.Prefix)
	}
	return true
}

// markDirty records invalidated paths on a declarationStore so subsequent
// queries re-verify those files even if filesystem timestamps did not advance.
func (s *declarationStore) markDirty(paths []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(paths) == 0 {
		s.dirtyAll = true
		s.dirty = nil
		return
	}
	if s.dirtyAll {
		return
	}
	if s.dirty == nil {
		s.dirty = make(map[string]struct{}, len(paths))
	}
	for _, p := range paths {
		if rel := normalizeDeclRelPath(p); rel != "" {
			s.dirty[rel] = struct{}{}
		}
	}
}

func (s *declarationStore) takeDirty() (bool, map[string]struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := s.dirtyAll
	dirty := s.dirty
	s.dirtyAll = false
	s.dirty = nil
	return all, dirty
}

func (c *TreeStores) invalidateDeclarations(rootPath string, paths []string) {
	if c == nil {
		return
	}
	c.declMu.Lock()
	stores := make([]*declarationStore, 0, len(c.declStores))
	for _, s := range c.declStores {
		stores = append(stores, s)
	}
	c.declMu.Unlock()

	for _, s := range stores {
		changed, relevant := treeChangesForRoot(rootPath, s.root.Path, paths)
		if !relevant {
			continue
		}
		s.markDirty(changed)
	}
}

func (c *TreeStores) drainDeclarations(ctx context.Context) error {
	if c == nil {
		return nil
	}
	c.declMu.Lock()
	var pending []<-chan struct{}
	for _, s := range c.declStores {
		s.mu.Lock()
		if s.warming && s.warmCancel != nil {
			s.warmCancel()
			pending = append(pending, s.warmDone)
		}
		s.mu.Unlock()
	}
	c.declMu.Unlock()

	for _, done := range pending {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
		}
	}
	return nil
}

func (c *TreeStores) clearDeclarationStores(ctx context.Context) {
	if c == nil {
		return
	}
	c.declMu.Lock()
	for _, s := range c.declStores {
		s.mu.Lock()
		s.retired = true
		if s.warming && s.warmCancel != nil {
			s.warmCancel()
		}
		s.mu.Unlock()
	}
	c.declMu.Unlock()
	_ = c.drainDeclarations(context.WithoutCancel(ctx))
	c.declMu.Lock()
	c.declStores = nil
	c.declMu.Unlock()
}

func (c *TreeStores) releaseDeclarationRoot(ctx context.Context, rootPath string) {
	if c == nil {
		return
	}
	rootPath = filepath.Clean(strings.TrimSpace(rootPath))
	c.declMu.Lock()
	var files []string
	var pending []<-chan struct{}
	for key, s := range c.declStores {
		if filepath.Clean(s.root.Path) != rootPath {
			continue
		}
		s.mu.Lock()
		s.retired = true
		if s.warming && s.warmCancel != nil {
			s.warmCancel()
			pending = append(pending, s.warmDone)
		}
		s.mu.Unlock()
		files = append(files, s.file)
		delete(c.declStores, key)
	}
	c.declMu.Unlock()

	for _, done := range pending {
		select {
		case <-ctx.Done():
			return
		case <-done:
		}
	}
	for _, f := range files {
		_ = os.Remove(f)
		_ = os.Remove(f + "-wal")
		_ = os.Remove(f + "-shm")
	}
}

func (c *TreeStores) suspendProjectDeclarations(projectID string) {
	if c == nil {
		return
	}
	c.declMu.Lock()
	for key, s := range c.declStores {
		if s.projectID != projectID {
			continue
		}
		s.mu.Lock()
		s.retired = true
		if s.warming && s.warmCancel != nil {
			s.warmCancel()
		}
		s.mu.Unlock()
		delete(c.declStores, key)
	}
	c.declMu.Unlock()
}

// sortDeclarationRows sorts rows in canonical readtags order.
func sortDeclarationRows(rows []DeclarationRow) {
	slices.SortFunc(rows, CompareDeclarationOrder)
}
