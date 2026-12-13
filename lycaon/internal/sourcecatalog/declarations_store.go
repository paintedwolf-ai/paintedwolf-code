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
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	catalogdb "github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/pagedview"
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
	updated_at INTEGER NOT NULL,
	catalog_instance INTEGER NOT NULL DEFAULT 0,
	catalog_revision INTEGER NOT NULL DEFAULT 0,
	verified_seq INTEGER NOT NULL DEFAULT 0,
	verified_scope INTEGER NOT NULL DEFAULT 0,
	complete_snapshot INTEGER NOT NULL DEFAULT 0,
	total_files INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS decl_files (
	path TEXT PRIMARY KEY,
	revision_key TEXT NOT NULL,
	content_sha256 TEXT NOT NULL DEFAULT '',
	parser_version TEXT NOT NULL,
	state TEXT NOT NULL CHECK(state IN ('complete','empty','error','oversized')),
	error_msg TEXT NOT NULL DEFAULT '',
	verified_seq INTEGER NOT NULL DEFAULT 0,
	write_gen INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS decl_files_issues ON decl_files(path) WHERE state IN ('error','oversized');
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
	DeclarationStateComplete  DeclarationState = "complete"
	DeclarationStateEmpty     DeclarationState = "empty"
	DeclarationStateError     DeclarationState = "error"
	DeclarationStateOversized DeclarationState = "oversized"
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

// DeclarationFileError reports a read, parse, or discovery error for an admitted file or directory.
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
	// Subseq selects ordered-rune subsequence matches (subject to FoldCase),
	// forming a conservative candidate superset for exact, prefix, word-start,
	// hump/abbreviation, and substring symbol matchers.
	Subseq string
	// FoldCase matches against fold_key (case-insensitive) instead of exact name bytes.
	FoldCase bool
	// Drafts overlays session-scoped unsaved document bytes without mutating shared storage.
	Drafts DeclarationDraftOverlay
	// Extractor parses source files when warming or analyzing drafts.
	// If nil, TreeStores' configured default extractor is used.
	Extractor DeclarationExtractor
	// Admits optionally filters admitted root-relative file paths before reading/returning.
	Admits func(relPath string) bool
	// AdmitsDir optionally filters admitted root-relative ancestor/directory paths
	// before traversing or reading descendants on the caller's behalf.
	AdmitsDir func(relPath string) bool
	// AdmitsCacheKey identifies the exact deterministic admission predicate
	// (Admits + AdmitsDir) so repeated warm summary queries on an unchanged
	// snapshot can reuse the verified aggregate without rescanning decl_files.
	// Leave empty when Admits/AdmitsDir have no stable cache identity.
	AdmitsCacheKey string
	// MaxFilesPerBatch bounds per-transaction work during cold/stale scanning.
	// Zero uses defaultDeclBatchSize.
	MaxFilesPerBatch int
	// MaxFileBytes bounds per-file read size during scanning; zero uses maxDeclarationFileBytes.
	MaxFileBytes int64
	// WarmOnly skips scanning missing/stale files and returns only already-persisted
	// rows (plus drafts), reporting Incomplete=true if any files were uncovered.
	WarmOnly bool
	// Limit optionally caps returned rows when positive; zero means complete
	// unbounded enumeration (used by readtags --project-tags).
	Limit int
	// RowBudget optionally charges caller memory (e.g. ProgramMemory) before
	// retaining each matched DeclarationRow (both persisted and draft-overlaid).
	RowBudget func(rowBytes int64) error
	// backgroundWarm paces background warming to avoid starving interactive queries.
	backgroundWarm bool
}

// DeclarationRowBytes estimates the working-memory footprint of one DeclarationRow.
func DeclarationRowBytes(r DeclarationRow) int64 {
	return 96 + int64(len(r.Name)+len(r.FoldKey)+len(r.Kind)+len(r.Path)+len(r.RevisionKey))
}

// DeclarationResult is the output of EnumerateDeclarations.
type DeclarationResult struct {
	Rows              []DeclarationRow
	Errors            []DeclarationFileError
	Incomplete        bool
	IncompleteReasons []string
	Limited           bool
	FilesScanned      int
	FilesReused       int
	FilesErrored      int
	TreeWalks         int
	RowsExamined      int64
	ParserVersion     string
	Revision          uint64
}

type declMetaRecord struct {
	parserVersion    string
	revision         uint64
	updatedAt        int64
	catalogInstance  uint64
	catalogRevision  uint64
	verifiedSeq      uint64
	verifiedScope    int
	completeSnapshot bool
	totalFiles       int
}

type declFileRecord struct {
	path          string
	revisionKey   string
	contentSHA256 string
	parserVersion string
	state         DeclarationState
	errorMsg      string
	verifiedSeq   uint64
	writeGen      uint64
}

type declFileUpdate struct {
	path          string
	revisionKey   string
	contentSHA256 string
	state         DeclarationState
	errorMsg      string
	verifiedSeq   uint64
	writeGen      uint64
	rows          []DeclarationRow
	// openedInfo and readBytes are held for pre-publish identity/revision recheck.
	openedInfo os.FileInfo
	readBytes  int64
}

// declarationStore owns one root's derived SQLite declaration inventory and
// coalesces background warming for that root.
type declarationStore struct {
	projectID string
	root      Root
	file      string

	// writeMu serializes SQLite write transactions and parser-version resets.
	writeMu sync.Mutex

	// dbMu guards the pooled *sql.DB handle, active user count, and parser-switch
	// or close exclusion. Parser switches and root-removal drains wait until
	// dbUsers == 0, !dbSwitching, and !dbClosing.
	dbMu            sync.Mutex
	db              *sql.DB
	dbUsers         int
	dbSwitching     bool
	dbClosing       bool
	dbIdle          chan struct{}
	dbParserVersion string

	// genSeq issues strictly monotonic write generations so an older scan
	// finishing last can never overwrite rows published by a newer scan.
	genSeq atomic.Uint64

	mu              sync.Mutex
	retired         bool
	retiring        bool
	retireUnlink    bool
	retireDone      chan struct{}
	invalidationSeq uint64
	dirtyAllSeq     uint64
	dirtyPathSeq    map[string]uint64
	warming         bool
	warmDone        chan struct{}
	warmCancel      context.CancelFunc

	// summaryMu guards cachedSummary for O(1) warm summary reuse on unchanged
	// complete snapshots.
	summaryMu     sync.Mutex
	cachedSummary *declWarmSummaryCache

	// test-only hook invoked right before pre-publish recheck & commit.
	beforePublish func(paths []string)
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
		if existing.isRetiring() {
			c.declMu.Unlock()
			return nil, pagedview.ErrExpired
		}
		if !existing.isRetired() {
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
		if existing.isRetiring() {
			return nil, pagedview.ErrExpired
		}
		if !existing.isRetired() {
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

func (s *declarationStore) isRetired() bool {
	s.mu.Lock()
	retired := s.retired
	s.mu.Unlock()
	return retired
}

func (s *declarationStore) isRetiring() bool {
	s.mu.Lock()
	retiring := s.retiring
	s.mu.Unlock()
	return retiring
}

func (s *declarationStore) isWarming() bool {
	s.mu.Lock()
	warming := s.warming
	s.mu.Unlock()
	return warming
}

func (s *declarationStore) nextGeneration() uint64 {
	return s.genSeq.Add(1)
}

func (s *declarationStore) syncGenFloor(floor uint64) {
	for {
		cur := s.genSeq.Load()
		if cur >= floor {
			return
		}
		if s.genSeq.CompareAndSwap(cur, floor) {
			return
		}
	}
}

func (s *declarationStore) markDirty(paths []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.invalidationSeq++
	seq := s.invalidationSeq
	if len(paths) == 0 {
		s.dirtyAllSeq = seq
		return
	}
	if s.dirtyPathSeq == nil {
		s.dirtyPathSeq = make(map[string]uint64, len(paths))
	}
	for _, p := range paths {
		if rel := normalizeDeclRelPath(p); rel != "" {
			s.dirtyPathSeq[rel] = seq
		} else {
			// Root-level invalidation (e.g. ".") dirties the whole root.
			s.dirtyAllSeq = seq
		}
	}
}

type dirtySnapshot struct {
	seq     uint64
	allSeq  uint64
	pathSeq map[string]uint64
}

func (d dirtySnapshot) requiredSeq(rel string) uint64 {
	req := d.allSeq
	if ps := d.pathSeq[rel]; ps > req {
		req = ps
	}
	return req
}

func (d dirtySnapshot) hasAnyAfter(verifiedSeq uint64) bool {
	if d.allSeq > verifiedSeq {
		return true
	}
	for _, s := range d.pathSeq {
		if s > verifiedSeq {
			return true
		}
	}
	return false
}

// snapshotDirty reads the current invalidation state WITHOUT consuming it.
// Consumption happens only after a successful commit for the verified paths/scope.
func (s *declarationStore) snapshotDirty() dirtySnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	var copyMap map[string]uint64
	if len(s.dirtyPathSeq) > 0 {
		copyMap = make(map[string]uint64, len(s.dirtyPathSeq))
		for k, v := range s.dirtyPathSeq {
			copyMap[k] = v
		}
	}
	return dirtySnapshot{
		seq:     s.invalidationSeq,
		allSeq:  s.dirtyAllSeq,
		pathSeq: copyMap,
	}
}

// markPathsCleaned prunes dirtyPathSeq entries ONLY for paths that were
// successfully published at or after their recorded invalidation sequence.
func (s *declarationStore) markPathsCleaned(paths []string, verifiedSeq uint64) {
	if len(paths) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range paths {
		if cur, ok := s.dirtyPathSeq[p]; ok && cur <= verifiedSeq {
			delete(s.dirtyPathSeq, p)
		}
	}
}

func (s *declarationStore) waitIdleLocked() <-chan struct{} {
	if s.dbIdle == nil {
		s.dbIdle = make(chan struct{})
	}
	return s.dbIdle
}

func (s *declarationStore) broadcastIdleLocked() {
	if s.dbIdle != nil {
		close(s.dbIdle)
		s.dbIdle = nil
	}
}

func (s *declarationStore) drainAndCloseDB() {
	for {
		s.dbMu.Lock()
		if s.dbUsers == 0 && !s.dbSwitching && !s.dbClosing {
			toClose := s.db
			s.db = nil
			s.dbParserVersion = ""
			if toClose != nil {
				s.dbClosing = true
				s.dbMu.Unlock()
				_ = toClose.Close()
				s.dbMu.Lock()
				s.dbClosing = false
				s.broadcastIdleLocked()
				s.dbMu.Unlock()
				return
			}
			s.broadcastIdleLocked()
			s.dbMu.Unlock()
			return
		}
		idle := s.waitIdleLocked()
		s.dbMu.Unlock()
		<-idle
	}
}

func (s *declarationStore) releaseDB() {
	s.dbMu.Lock()
	s.dbUsers--
	var toClose *sql.DB
	if s.dbUsers == 0 {
		if s.isRetired() && s.db != nil && !s.dbSwitching && !s.dbClosing {
			toClose = s.db
			s.db = nil
			s.dbParserVersion = ""
			s.dbClosing = true
		} else {
			s.broadcastIdleLocked()
		}
	}
	s.dbMu.Unlock()
	if toClose != nil {
		_ = toClose.Close()
		s.dbMu.Lock()
		s.dbClosing = false
		s.broadcastIdleLocked()
		s.dbMu.Unlock()
	}
}

func (s *declarationStore) acquireDB(ctx context.Context, parserVersion string) (*sql.DB, declMetaRecord, func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, declMetaRecord{}, nil, err
		}
		s.dbMu.Lock()
		if s.isRetired() {
			s.dbMu.Unlock()
			return nil, declMetaRecord{}, nil, pagedview.ErrExpired
		}
		if s.dbSwitching {
			idle := s.waitIdleLocked()
			s.dbMu.Unlock()
			select {
			case <-ctx.Done():
				return nil, declMetaRecord{}, nil, ctx.Err()
			case <-idle:
				continue
			}
		}
		if s.db != nil && s.dbParserVersion == parserVersion {
			db := s.db
			s.dbUsers++
			s.dbMu.Unlock()

			meta, err := readDeclMeta(ctx, db)
			if err != nil {
				s.releaseDB()
				return nil, declMetaRecord{}, nil, err
			}
			return db, meta, s.releaseDB, nil
		}
		if s.dbUsers > 0 {
			idle := s.waitIdleLocked()
			s.dbMu.Unlock()
			select {
			case <-ctx.Done():
				return nil, declMetaRecord{}, nil, ctx.Err()
			case <-idle:
				continue
			}
		}

		// Exclusive initialization or parser-version transition: dbUsers == 0.
		s.dbSwitching = true
		existingDB := s.db
		s.dbMu.Unlock()

		db := existingDB
		var openErr error
		if db == nil {
			db, openErr = openDeclarationDB(ctx, s.file)
		}
		var meta declMetaRecord
		var metaErr error
		if openErr == nil {
			s.writeMu.Lock()
			meta, _, metaErr = ensureDeclarationParserVersion(ctx, db, parserVersion)
			s.writeMu.Unlock()
		}

		s.dbMu.Lock()
		s.dbSwitching = false
		if openErr != nil || metaErr != nil {
			if existingDB == nil && db != nil {
				_ = db.Close()
			}
			s.broadcastIdleLocked()
			s.dbMu.Unlock()
			if openErr != nil {
				return nil, declMetaRecord{}, nil, openErr
			}
			return nil, declMetaRecord{}, nil, metaErr
		}
		s.db = db
		s.dbParserVersion = parserVersion
		if s.isRetired() {
			toClose := s.db
			s.db = nil
			s.dbParserVersion = ""
			if toClose != nil {
				s.dbClosing = true
				s.dbMu.Unlock()
				_ = toClose.Close()
				s.dbMu.Lock()
				s.dbClosing = false
				s.broadcastIdleLocked()
				s.dbMu.Unlock()
			} else {
				s.broadcastIdleLocked()
				s.dbMu.Unlock()
			}
			return nil, declMetaRecord{}, nil, pagedview.ErrExpired
		}
		s.dbUsers++
		s.broadcastIdleLocked()
		s.dbMu.Unlock()
		return db, meta, s.releaseDB, nil
	}
}

func readDeclMeta(ctx context.Context, db *sql.DB) (declMetaRecord, error) {
	var meta declMetaRecord
	var completeInt int
	err := db.QueryRowContext(ctx,
		"SELECT parser_version, revision, updated_at, catalog_instance, catalog_revision, verified_seq, verified_scope, complete_snapshot, total_files FROM decl_meta WHERE id=1",
	).Scan(&meta.parserVersion, &meta.revision, &meta.updatedAt, &meta.catalogInstance, &meta.catalogRevision, &meta.verifiedSeq, &meta.verifiedScope, &completeInt, &meta.totalFiles)
	if err != nil {
		return declMetaRecord{}, err
	}
	meta.completeSnapshot = completeInt != 0
	return meta, nil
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
	db.SetMaxOpenConns(4)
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

// ensureDeclarationParserVersion checks decl_meta.parser_version and atomically
// discards stale persisted rows if the parser version changed.
func ensureDeclarationParserVersion(ctx context.Context, db *sql.DB, parserVersion string) (declMetaRecord, bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return declMetaRecord{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var meta declMetaRecord
	var completeInt int
	err = tx.QueryRowContext(ctx,
		"SELECT parser_version, revision, updated_at, catalog_instance, catalog_revision, verified_seq, verified_scope, complete_snapshot, total_files FROM decl_meta WHERE id=1",
	).Scan(&meta.parserVersion, &meta.revision, &meta.updatedAt, &meta.catalogInstance, &meta.catalogRevision, &meta.verifiedSeq, &meta.verifiedScope, &completeInt, &meta.totalFiles)
	if errors.Is(err, sql.ErrNoRows) {
		now := time.Now().UnixNano()
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO decl_meta(id, parser_version, revision, updated_at, catalog_instance, catalog_revision, verified_seq, verified_scope, complete_snapshot, total_files) VALUES(1, ?, 1, ?, 0, 0, 0, 0, 0, 0)",
			parserVersion, now,
		); err != nil {
			return declMetaRecord{}, false, err
		}
		if err := tx.Commit(); err != nil {
			return declMetaRecord{}, false, err
		}
		return declMetaRecord{parserVersion: parserVersion, revision: 1, updatedAt: now}, false, nil
	}
	if err != nil {
		return declMetaRecord{}, false, err
	}
	meta.completeSnapshot = completeInt != 0
	if meta.parserVersion == parserVersion {
		return meta, false, nil
	}

	// Parser version changed: discard all stale rows and files transactionally.
	if _, err := tx.ExecContext(ctx, "DELETE FROM decl_rows"); err != nil {
		return declMetaRecord{}, false, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM decl_files"); err != nil {
		return declMetaRecord{}, false, err
	}
	now := time.Now().UnixNano()
	newRev := meta.revision + 1
	if _, err := tx.ExecContext(ctx,
		"UPDATE decl_meta SET parser_version=?, revision=?, updated_at=?, catalog_instance=0, catalog_revision=0, verified_seq=0, verified_scope=0, complete_snapshot=0, total_files=0 WHERE id=1",
		parserVersion, newRev, now,
	); err != nil {
		return declMetaRecord{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return declMetaRecord{}, false, err
	}
	return declMetaRecord{parserVersion: parserVersion, revision: newRev, updatedAt: now}, true, nil
}

func loadDeclFiles(ctx context.Context, db *sql.DB) (map[string]declFileRecord, uint64, error) {
	rows, err := db.QueryContext(ctx, "SELECT path, revision_key, content_sha256, parser_version, state, error_msg, verified_seq, write_gen FROM decl_files")
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]declFileRecord)
	var maxGen uint64
	for rows.Next() {
		var rec declFileRecord
		var state string
		if err := rows.Scan(&rec.path, &rec.revisionKey, &rec.contentSHA256, &rec.parserVersion, &state, &rec.errorMsg, &rec.verifiedSeq, &rec.writeGen); err != nil {
			return nil, maxGen, err
		}
		rec.state = DeclarationState(state)
		if rec.writeGen > maxGen {
			maxGen = rec.writeGen
		}
		out[rec.path] = rec
	}
	return out, maxGen, rows.Err()
}

func loadDeclFilesForPaths(ctx context.Context, db *sql.DB, paths []string) (map[string]declFileRecord, error) {
	out := make(map[string]declFileRecord, len(paths))
	if len(paths) == 0 {
		return out, nil
	}
	stmt, err := db.PrepareContext(ctx,
		"SELECT path, revision_key, content_sha256, parser_version, state, error_msg, verified_seq, write_gen FROM decl_files WHERE path = ?",
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stmt.Close() }()
	for _, p := range paths {
		var rec declFileRecord
		var state string
		err := stmt.QueryRowContext(ctx, p).Scan(
			&rec.path, &rec.revisionKey, &rec.contentSHA256, &rec.parserVersion,
			&state, &rec.errorMsg, &rec.verifiedSeq, &rec.writeGen,
		)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		rec.state = DeclarationState(state)
		out[rec.path] = rec
	}
	return out, nil
}

// applyDeclUpdates atomically replaces per-file declarations and removes
// tombstoned paths in a single SQLite transaction, enforcing monotonic write_gen
// so an older scan finishing last can never overwrite newer rows.
func applyDeclUpdates(ctx context.Context, db *sql.DB, parserVersion string, scanGen uint64, updates []declFileUpdate, tombstones []string) (uint64, []string, error) {
	if len(updates) == 0 && len(tombstones) == 0 {
		var rev uint64
		_ = db.QueryRowContext(ctx, "SELECT revision FROM decl_meta WHERE id=1").Scan(&rev)
		return rev, nil, nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	delRows, err := tx.PrepareContext(ctx, "DELETE FROM decl_rows WHERE path=?")
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = delRows.Close() }()

	delFileGuarded, err := tx.PrepareContext(ctx, "DELETE FROM decl_files WHERE path=? AND write_gen<=?")
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = delFileGuarded.Close() }()

	var publishedPaths []string
	for _, rel := range tombstones {
		res, err := delFileGuarded.ExecContext(ctx, rel, scanGen)
		if err != nil {
			return 0, nil, err
		}
		if affected, _ := res.RowsAffected(); affected > 0 {
			if _, err := delRows.ExecContext(ctx, rel); err != nil {
				return 0, nil, err
			}
			publishedPaths = append(publishedPaths, rel)
		}
	}

	if len(updates) > 0 {
		checkGen, err := tx.PrepareContext(ctx, "SELECT write_gen FROM decl_files WHERE path=?")
		if err != nil {
			return 0, nil, err
		}
		defer func() { _ = checkGen.Close() }()

		upsertFile, err := tx.PrepareContext(ctx,
			`INSERT INTO decl_files(path, revision_key, content_sha256, parser_version, state, error_msg, verified_seq, write_gen)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(path) DO UPDATE SET
			   revision_key=excluded.revision_key,
			   content_sha256=excluded.content_sha256,
			   parser_version=excluded.parser_version,
			   state=excluded.state,
			   error_msg=excluded.error_msg,
			   verified_seq=excluded.verified_seq,
			   write_gen=excluded.write_gen`)
		if err != nil {
			return 0, nil, err
		}
		defer func() { _ = upsertFile.Close() }()

		insRow, err := tx.PrepareContext(ctx,
			`INSERT INTO decl_rows(name, fold_key, kind, path, line, ordinal, revision_key)
			 VALUES(?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return 0, nil, err
		}
		defer func() { _ = insRow.Close() }()

		for _, u := range updates {
			var existingGen uint64
			err := checkGen.QueryRowContext(ctx, u.path).Scan(&existingGen)
			if err == nil && existingGen > u.writeGen {
				// Newer generation already published for this path: do not overwrite.
				continue
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return 0, nil, err
			}
			if _, err := delRows.ExecContext(ctx, u.path); err != nil {
				return 0, nil, err
			}
			if _, err := upsertFile.ExecContext(ctx, u.path, u.revisionKey, u.contentSHA256, parserVersion, string(u.state), u.errorMsg, u.verifiedSeq, u.writeGen); err != nil {
				return 0, nil, err
			}
			publishedPaths = append(publishedPaths, u.path)
			// Never persist declaration rows for errored/partial/oversized files.
			if u.state != DeclarationStateComplete {
				continue
			}
			for _, row := range u.rows {
				if _, err := insRow.ExecContext(ctx, row.Name, row.FoldKey, row.Kind, row.Path, row.Line, row.Ordinal, u.revisionKey); err != nil {
					return 0, nil, err
				}
			}
		}
	}

	var revision uint64
	now := time.Now().UnixNano()
	if err := tx.QueryRowContext(ctx,
		`UPDATE decl_meta SET revision=revision+1, updated_at=?, total_files=(SELECT COUNT(*) FROM decl_files) WHERE id=1 RETURNING revision`, now,
	).Scan(&revision); err != nil {
		return 0, nil, err
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, err
	}
	return revision, publishedPaths, nil
}

type declFileIssue struct {
	path     string
	state    DeclarationState
	errorMsg string
}

// loadDeclFileIssues scans ONLY errored or oversized files via the partial
// decl_files_issues index (0 rows on a healthy repository), avoiding an O(N)
// full decl_files load on the warm selective fast path.
func loadDeclFileIssues(ctx context.Context, db *sql.DB) ([]declFileIssue, error) {
	rows, err := db.QueryContext(ctx,
		"SELECT path, state, error_msg FROM decl_files INDEXED BY decl_files_issues WHERE state IN ('error','oversized') ORDER BY path")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []declFileIssue
	for rows.Next() {
		var item declFileIssue
		var state string
		if err := rows.Scan(&item.path, &state, &item.errorMsg); err != nil {
			return nil, err
		}
		item.state = DeclarationState(state)
		out = append(out, item)
	}
	return out, rows.Err()
}

func declScopeMask(scope FileScope) int {
	mask := 0
	if scope.Audience == HumanAudience {
		mask |= 1
	}
	if scope.IncludeHidden {
		mask |= 2
	}
	return mask
}

func recordDeclCatalogSnapshot(ctx context.Context, db *sql.DB, instance, catalogRev, verifiedSeq uint64, scopeMask int, complete bool) error {
	completeInt := 0
	if complete {
		completeInt = 1
	}
	_, err := db.ExecContext(ctx,
		`UPDATE decl_meta
		 SET catalog_instance=?,
		     catalog_revision=?,
		     verified_seq=MAX(verified_seq, ?),
		     verified_scope=CASE WHEN catalog_instance=? AND catalog_revision=? THEN (verified_scope | ?) ELSE ? END,
		     complete_snapshot=?,
		     updated_at=?
		 WHERE id=1 AND (catalog_instance<>? OR catalog_revision<=?)`,
		instance, catalogRev, verifiedSeq, instance, catalogRev, scopeMask, scopeMask, completeInt, time.Now().UnixNano(), instance, catalogRev,
	)
	return err
}

func distinctRunes(s string, maxCount int) []rune {
	var out []rune
	for _, r := range s {
		if !slices.Contains(out, r) {
			out = append(out, r)
			if len(out) >= maxCount {
				break
			}
		}
	}
	return out
}

func runeSubseqMatch(haystack, needle string) bool {
	if needle == "" {
		return true
	}
	nr := []rune(needle)
	ni := 0
	for _, hr := range haystack {
		if hr == nr[ni] {
			ni++
			if ni == len(nr) {
				return true
			}
		}
	}
	return false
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

func queryPersistedDeclarations(ctx context.Context, db *sql.DB, req DeclarationQuery, draftPaths map[string]struct{}, subtree string, policy walkPolicy) ([]DeclarationRow, int64, error) {
	var (
		query      string
		args       []any
		subseqNeed string
		subseqFold bool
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
	case req.Subseq != "":
		col := "name"
		needle := req.Subseq
		if req.FoldCase {
			col = "fold_key"
			needle = strings.ToLower(req.Subseq)
		}
		subseqNeed = needle
		subseqFold = req.FoldCase
		// Strictly linear O(N) SQLite prefilter using distinct runes (no GLOB
		// wildcard backtracking on repeated characters), followed by O(len)
		// ordered-rune subsequence verification in Go below.
		distinct := distinctRunes(needle, 4)
		var conds []string
		for _, r := range distinct {
			conds = append(conds, "instr("+col+", ?) > 0")
			args = append(args, string(r))
		}
		query = "SELECT name, fold_key, kind, path, line, ordinal, revision_key FROM decl_rows WHERE " + strings.Join(conds, " AND ") + " ORDER BY name, path, line, kind, ordinal"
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
		if subseqNeed != "" {
			hay := r.Name
			if subseqFold {
				hay = r.FoldKey
			}
			if !runeSubseqMatch(hay, subseqNeed) {
				continue
			}
		}
		if _, shadowed := draftPaths[r.Path]; shadowed {
			continue
		}
		if !pathInSubtree(r.Path, subtree) {
			continue
		}
		if !declarationCallerAdmitsFile(r.Path, req.Scope, policy, req.Admits, req.AdmitsDir) {
			continue
		}
		if req.RowBudget != nil {
			if err := req.RowBudget(DeclarationRowBytes(r)); err != nil {
				return nil, examined, err
			}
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
	if req.Subseq != "" {
		if req.FoldCase {
			return runeSubseqMatch(row.FoldKey, strings.ToLower(req.Subseq))
		}
		return runeSubseqMatch(row.Name, req.Subseq)
	}
	return true
}

func appendUniqueReason(reasons []string, reason string) []string {
	if reason == "" || slices.Contains(reasons, reason) {
		return reasons
	}
	return append(reasons, reason)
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

func (c *TreeStores) retireDeclarationStores(match func(*declarationStore) bool, unlinkFiles bool) {
	if c == nil {
		return
	}
	type retiringEntry struct {
		key   string
		store *declarationStore
	}
	c.declMu.Lock()
	var entries []retiringEntry
	var pending []<-chan struct{}
	var waitRetiring []<-chan struct{}
	for key, s := range c.declStores {
		if !match(s) {
			continue
		}
		s.mu.Lock()
		if s.retiring {
			if unlinkFiles {
				s.retireUnlink = true
			}
			if s.retireDone != nil {
				waitRetiring = append(waitRetiring, s.retireDone)
			}
			s.mu.Unlock()
			continue
		}
		s.retired = true
		s.retiring = true
		s.retireUnlink = unlinkFiles
		s.retireDone = make(chan struct{})
		if s.warming && s.warmCancel != nil {
			s.warmCancel()
			pending = append(pending, s.warmDone)
		}
		s.mu.Unlock()
		entries = append(entries, retiringEntry{key: key, store: s})
	}
	c.declMu.Unlock()

	for _, done := range pending {
		<-done
	}
	for _, e := range entries {
		e.store.drainAndCloseDB()
		unlinked := false
		for {
			e.store.mu.Lock()
			doUnlink := e.store.retireUnlink && !unlinked
			e.store.mu.Unlock()
			if doUnlink {
				_ = os.Remove(e.store.file)
				_ = os.Remove(e.store.file + "-wal")
				_ = os.Remove(e.store.file + "-shm")
				unlinked = true
			}

			c.declMu.Lock()
			e.store.mu.Lock()
			if e.store.retireUnlink && !unlinked {
				e.store.mu.Unlock()
				c.declMu.Unlock()
				continue
			}
			e.store.retiring = false
			e.store.retireUnlink = false
			done := e.store.retireDone
			e.store.retireDone = nil
			e.store.mu.Unlock()
			if c.declStores[e.key] == e.store {
				delete(c.declStores, e.key)
			}
			if done != nil {
				close(done)
			}
			c.declMu.Unlock()
			break
		}
	}
	for _, done := range waitRetiring {
		<-done
	}
}

func (c *TreeStores) clearDeclarationStores(_ context.Context) {
	c.retireDeclarationStores(func(*declarationStore) bool { return true }, false)
}

func (c *TreeStores) releaseDeclarationRoot(_ context.Context, rootPath string) {
	rootPath = filepath.Clean(strings.TrimSpace(rootPath))
	c.retireDeclarationStores(func(s *declarationStore) bool {
		return filepath.Clean(s.root.Path) == rootPath
	}, true)
}

func (c *TreeStores) suspendProjectDeclarations(projectID string) {
	c.retireDeclarationStores(func(s *declarationStore) bool {
		return s.projectID == projectID
	}, false)
}

// sortDeclarationRows sorts rows in canonical readtags order.
func sortDeclarationRows(rows []DeclarationRow) {
	slices.SortFunc(rows, CompareDeclarationOrder)
}
