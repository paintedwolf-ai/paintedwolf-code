package sourcecatalog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/workcount"
)

// indexSchema stores admitted paths for file queries. Secondary indexes use
// row IDs to avoid repeating paths; the unique path column serves lookups.
const indexSchema = `
CREATE TABLE IF NOT EXISTS meta (
 id INTEGER PRIMARY KEY CHECK(id=1), revision INTEGER NOT NULL, validated INTEGER NOT NULL, complete INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS nodes (
 path TEXT NOT NULL UNIQUE, search_path TEXT NOT NULL, search_name TEXT NOT NULL,
 parent TEXT NOT NULL, name TEXT NOT NULL, depth INTEGER NOT NULL,
 indexed INTEGER NOT NULL DEFAULT 1, agent_metadata INTEGER NOT NULL DEFAULT 0, first_listed INTEGER NOT NULL DEFAULT 0,
 is_dir INTEGER NOT NULL, symlink INTEGER NOT NULL, regular INTEGER NOT NULL, hidden INTEGER NOT NULL,
 size INTEGER NOT NULL, mode INTEGER NOT NULL, modified INTEGER NOT NULL,
 -- refused records indexing boundaries independently of partial observations.
 refused TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS node_children ON nodes(parent, path);
CREATE INDEX IF NOT EXISTS admitted_nodes ON nodes(path) WHERE indexed=1;
CREATE INDEX IF NOT EXISTS refused_dirs ON nodes(refused) WHERE refused<>'';

CREATE INDEX IF NOT EXISTS visible_files ON nodes(path, search_path) WHERE indexed=1 AND regular=1 AND hidden=0;
CREATE INDEX IF NOT EXISTS all_files ON nodes(path, search_path, search_name) WHERE indexed=1 AND regular=1;
CREATE INDEX IF NOT EXISTS file_address ON nodes(length(CAST(path AS BLOB)), path) WHERE indexed=1 AND regular=1;
CREATE INDEX IF NOT EXISTS file_name ON nodes(search_name, path) WHERE indexed=1 AND regular=1;
CREATE INDEX IF NOT EXISTS folded_path ON nodes(lower(path)) WHERE indexed=1 AND regular=1;

CREATE TABLE IF NOT EXISTS frontier (id INTEGER PRIMARY KEY, path TEXT NOT NULL UNIQUE, deferred INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS frontier_order ON frontier(deferred, id);
CREATE TABLE IF NOT EXISTS faults (path TEXT PRIMARY KEY) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS charges (path TEXT PRIMARY KEY, observed INTEGER NOT NULL) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS totals (
 id INTEGER PRIMARY KEY CHECK(id=1), files INTEGER NOT NULL, observed INTEGER NOT NULL,
 visible_files INTEGER NOT NULL, agent_files INTEGER NOT NULL, agent_visible_files INTEGER NOT NULL);
INSERT OR IGNORE INTO totals VALUES(1,0,0,0,0,0);
CREATE TRIGGER IF NOT EXISTS totals_insert AFTER INSERT ON nodes
 BEGIN UPDATE totals SET
 files=files+new.regular*new.indexed,
 visible_files=visible_files+new.regular*new.indexed*(1-new.hidden),
 agent_files=agent_files+new.regular*new.indexed*(1-new.agent_metadata),
 agent_visible_files=agent_visible_files+new.regular*new.indexed*(1-new.hidden)*(1-new.agent_metadata) WHERE id=1; END;
CREATE TRIGGER IF NOT EXISTS totals_delete AFTER DELETE ON nodes
 BEGIN UPDATE totals SET
 files=files-old.regular*old.indexed,
 visible_files=visible_files-old.regular*old.indexed*(1-old.hidden),
 agent_files=agent_files-old.regular*old.indexed*(1-old.agent_metadata),
 agent_visible_files=agent_visible_files-old.regular*old.indexed*(1-old.hidden)*(1-old.agent_metadata) WHERE id=1; END;
CREATE TRIGGER IF NOT EXISTS totals_update AFTER UPDATE OF regular,indexed,hidden,agent_metadata ON nodes
 BEGIN UPDATE totals SET
 files=files+new.regular*new.indexed-old.regular*old.indexed,
 visible_files=visible_files+new.regular*new.indexed*(1-new.hidden)-old.regular*old.indexed*(1-old.hidden),
 agent_files=agent_files+new.regular*new.indexed*(1-new.agent_metadata)-old.regular*old.indexed*(1-old.agent_metadata),
 agent_visible_files=agent_visible_files+new.regular*new.indexed*(1-new.hidden)*(1-new.agent_metadata)-old.regular*old.indexed*(1-old.hidden)*(1-old.agent_metadata) WHERE id=1; END;

`

// walkBookkeepingTables are the indexSchema tables keyed by path that record
// walk progress rather than physical facts. Removing a subtree drains each.
var walkBookkeepingTables = []string{"frontier", "faults", "charges"}

// The persistent frontier supports partial queries and resumes interrupted discovery.
type indexStore struct {
	writer             writeAdmission
	publicationGate    chan struct{}
	copyFreeze         chan struct{}
	pressureGeneration int64
	copySpace          scratch.CatalogReservation
	structureFile      string
	structure          *structuralGeneration
	completed          *structuralGeneration
	checkpoint         structuralCheckpoint
	compaction         sharedCompaction
	invalidation       observationInvalidation
	stores             *TreeStores
	// volumes are the mounts below the root as the last pass found them.
	volumes    rootVolumes
	inventory  inventoryWork
	navigation navigationResources
	pins       generationPins
	collapse   collapseCache
	storeCore
	updatedPolicy        atomic.Pointer[walkPolicy]
	observations         pagedview.Preparation[string, DirectoryObservation]
	observationInterests observationInterests
	// content holds the per-projection bloom builds this index feeds.
	content map[string]*contentBuild
	// overlays counts open tree overlays, whose rows live in this store's
	// presentation; guarded by mu. The store stays admitted while any is open.
	overlays int
	// holders counts open views that keep this root resident between reads;
	// guarded by mu. Eviction passes over a held store.
	holders                int
	work                   atomicWorkCounters
	diagCancel             context.CancelFunc
	diagDone               chan struct{}
	diagHook               func()
	diagBeforeAdmit        func()
	walkBeforePublishFinal func()
}

// walkPolicy snapshots the latest policy without taking the store's lifecycle lock.
func (s *indexStore) walkPolicy() walkPolicy {
	if policy := s.updatedPolicy.Load(); policy != nil {
		return *policy
	}
	return s.policy
}

func (s *indexStore) schema() string { return indexSchema }

// Frontier batches are readable before discovery completes.
func (s *indexStore) partial() bool { return true }

func (s *indexStore) workKey() string { return rootWorkKey(s.projectID, s.root, "index") }

func (s *indexStore) contentBuilds() []*contentBuild {
	out := make([]*contentBuild, 0, len(s.content))
	for _, build := range s.content {
		out = append(out, build)
	}
	return out
}

// Search enrichment excludes VCS metadata independently of structural discovery.
func (s *indexStore) scopeChanges(changed []string) ([]string, bool) {
	if len(changed) == 0 {
		return nil, true
	}
	paths, valid := reconciliationPaths(s.root, changed)
	if !valid {
		return nil, true
	}
	policy := s.walkPolicy()
	kept := paths[:0]
	for _, rel := range paths {
		if policy.boundaryPath(rel, true) == "" && !skippedIndexPath(rel) && validateObservationDirectory(s.root, rel) == nil {
			kept = append(kept, rel)
		}
	}
	return kept, len(kept) > 0
}

// Search enrichment does not traverse VCS metadata.
func skippedIndexPath(rel string) bool {
	for segment := range strings.SplitSeq(rel, "/") {
		if sandbox.IsVCSDirBaseName(segment) {
			return true
		}
	}
	return false
}

func agentMetadataPath(rel string) bool {
	for ancestor := rel; ancestor != "."; ancestor = path.Dir(ancestor) {
		if sandbox.ShouldSkipDir(ancestor, path.Base(ancestor)) {
			return true
		}
	}
	return false
}

// hiddenIndexPath reports whether any segment of rel is a hidden name.
func hiddenIndexPath(rel string) bool {
	for segment := range strings.SplitSeq(rel, "/") {
		if sandbox.IsHiddenName(segment) {
			return true
		}
	}
	return false
}

func indexStoreKey(projectID string, root Root) string {
	return "index\x00" + rootKey(projectID, root)
}

func (c *TreeStores) indexStore(ctx context.Context, projectID string, root Root) (*indexStore, error) {
	cleaned, err := cleanRoots([]Root{root})
	if err != nil {
		return nil, err
	}
	root = cleaned[0]
	policy := c.policyFor(ctx, root.Path).forRoot(root)
	if err := policy.scope.Err(); err != nil {
		return nil, err
	}
	key := indexStoreKey(projectID, root)
	if c.watch != nil && !root.OnDemand {
		if err := c.watchNewIndexRoot(ctx, projectID, root, key); err != nil {
			return nil, err
		}
	}
	return admitStore(ctx, c, func(createdDir string) (*indexStore, storeAdmission, error) {
		return c.admitIndexStoreLocked(ctx, projectID, root, policy, key, createdDir)
	})
}

// admitIndexStoreLocked runs with treeLifecycle read-locked.
func (c *TreeStores) admitIndexStoreLocked(ctx context.Context, projectID string, root Root, policy walkPolicy, key, createdDir string) (*indexStore, storeAdmission, error) {
	if c.fenced[rootBinding{projectID, root.Path}] > 0 {
		return nil, storeAdmission{}, pagedview.ErrExpired
	}
	workcount.LockCounted(ctx, &c.mu)
	defer c.mu.Unlock()
	if c.trees == nil {
		c.trees = make(map[string]projectionStore)
	}
	if found, ok := c.trees[key].(*indexStore); ok && found != nil {
		found.mu.Lock()
		retired := found.retired
		retireGate := found.retireGate
		found.mu.Unlock()
		if retired {
			if retireGate == nil {
				return nil, storeAdmission{}, pagedview.ErrExpired
			}
			return nil, storeAdmission{gate: retireGate}, nil
		}
		found.lastUsed = time.Now()
		return found, storeAdmission{}, nil
	}
	dir, err := c.treeDirPath()
	if err != nil {
		return nil, storeAdmission{}, err
	}
	if dir != createdDir {
		return nil, storeAdmission{dir: dir}, nil
	}
	policyIdentity := policy.identity(root)
	sum := sha256.Sum256([]byte(indexSchema + "\x00" + key + "\x00" + policyIdentity))
	// Projects attached to the same filesystem root share its structural checkpoint.
	structureSum := sha256.Sum256([]byte(structuralFormat + "\x00" + rangePageFormat + "\x00" + root.Path + "\x00" + policyIdentity))
	file := filepath.Join(dir, hex.EncodeToString(sum[:])+treeFileSuffix)
	structureFile := filepath.Join(dir, hex.EncodeToString(structureSum[:])+structuralFileSuffix)
	if gate := c.gates.covering(root.Path, file, structureFile); gate != nil {
		return nil, storeAdmission{gate: gate}, nil
	}
	s := &indexStore{stores: c, structureFile: structureFile, storeCore: storeCore{
		instance: pageCacheSerial.Add(1), projectID: projectID, root: root, file: file,
		full: true, lastUsed: time.Now(), policy: policy,
	}}
	s.invalidateObservationsLocked(nil)
	s.invalidation.initial = s.invalidation.full
	s.pollWatchLocked()
	s.invalidateListingsOnGap = func() { s.invalidateObservationsLocked(nil) }
	c.trees[key] = s
	return s, storeAdmission{release: c.evictTreeStores(key)}, nil
}

// storeAdmission is what admitting a new store needs first: lifecycle work
// to wait behind, or a tree directory to create, with the evicted stores'
// structures to close once the tree locks are released.
type storeAdmission struct {
	gate    *treeGate
	dir     string
	release func()
}

// admitStore admits a store under the tree locks and does every file call
// and wait the admission needs with them released.
func admitStore[S any](ctx context.Context, c *TreeStores, admit func(createdDir string) (*S, storeAdmission, error)) (*S, error) {
	createdDir := ""
	for {
		workcount.RLockCounted(ctx, &c.treeLifecycle)
		store, admission, err := admit(createdDir)
		c.treeLifecycle.RUnlock()
		if admission.release != nil {
			admission.release()
		}
		switch {
		case err != nil || store != nil:
			return store, err
		case admission.gate != nil:
			if err := waitGate(ctx, admission.gate); err != nil {
				return nil, err
			}
		default:
			holds.filesystemCall()
			if err := os.MkdirAll(admission.dir, 0o700); err != nil {
				return nil, err
			}
			createdDir = admission.dir
		}
	}
}

// IndexReader pins one read transaction over a published file index generation.
type IndexReader struct {
	db       *sql.DB
	tx       *sql.Tx
	Status   TreeStatus
	rowsRead atomic.Int64
	cleanup  func() error
	store    *indexStore
}

// RowsRead counts rows read across all queries sharing this pinned generation.
func (r *IndexReader) RowsRead() int {
	return int(r.rowsRead.Load())
}

// Close releases the pinned generation.
func (r *IndexReader) Close() error {
	if r == nil {
		return nil
	}
	_ = r.tx.Rollback()
	err := r.db.Close()
	if r.cleanup != nil {
		err = errors.Join(err, r.cleanup())
	}
	return err
}

// IndexStatus reads publication metadata without opening a reader.
func (c *TreeStores) IndexStatus(ctx context.Context, projectID string, root Root) (TreeStatus, error) {
	s, err := c.indexStore(ctx, projectID, root)
	if err != nil {
		return TreeStatus{}, err
	}
	return openStore(ctx, s, 0, c)
}

// PeekIndexStatus observes the current in-memory generation without admitting
// a store, joining a gate, or waiting for a publisher. An empty status with ok
// means there is no store. A busy or fenced catalog cannot certify a generation.
func (c *TreeStores) PeekIndexStatus(ctx context.Context, projectID string, root Root) (TreeStatus, bool) {
	roots, err := cleanRoots([]Root{root})
	if err != nil || ctx.Err() != nil || !c.treeLifecycle.TryRLock() {
		return TreeStatus{}, false
	}
	defer c.treeLifecycle.RUnlock()
	root = roots[0]
	if c.fenced[rootBinding{projectID, root.Path}] > 0 || !c.mu.TryLock() {
		return TreeStatus{}, false
	}
	s, _ := c.trees["index\x00"+rootKey(projectID, root)].(*indexStore)
	c.mu.Unlock()
	if s == nil {
		return TreeStatus{}, true
	}
	if !s.mu.TryLock() {
		return TreeStatus{}, false
	}
	defer s.mu.Unlock()
	if s.retired || s.pins.drained || s.root.watchRoot() != root.watchRoot() {
		return TreeStatus{}, false
	}
	return s.peekBoardLocked(root)
}

// RootFiles is what a root's index knows about its file population.
type RootFiles struct {
	// Count is the regular files the published generation holds.
	Count int
	// Measured makes Count a complete tree count. Otherwise the population is unknown.
	Measured bool
}

// RootFileCount counts files through the shared index, starting discovery if needed.
// Wait limits the caller's wait without canceling discovery.
func (c *TreeStores) RootFileCount(ctx context.Context, projectID string, root Root, scope FileScope, wait time.Duration) (RootFiles, error) {
	reader, _, err := c.OpenIndex(ctx, projectID, root, wait)
	if err != nil || reader == nil {
		return RootFiles{}, err
	}
	defer func() { _ = reader.Close() }()
	count, err := reader.FileCount(ctx, scope)
	if err != nil {
		return RootFiles{}, err
	}
	coverage, err := reader.Coverage(ctx)
	if err != nil {
		return RootFiles{}, err
	}
	return RootFiles{Count: count, Measured: coverage.Exhaustive()}, nil
}

// openReadyIndex passively opens a read transaction on an already-admitted,
// complete, non-retired indexStore for (projectID, root). It never creates a
// store, attaches a watch, or starts background discovery.
func (c *TreeStores) openReadyIndex(ctx context.Context, projectID string, root Root) (*IndexReader, bool) {
	if c == nil || ctx.Err() != nil {
		return nil, false
	}
	cleaned, err := cleanRoots([]Root{root})
	if err != nil {
		return nil, false
	}
	root = cleaned[0]
	if c.isRootFenced(projectID, root.Path) {
		return nil, false
	}
	key := indexStoreKey(projectID, root)
	workcount.LockCounted(ctx, &c.mu)
	s, ok := c.trees[key].(*indexStore)
	if ok && s != nil {
		s.lastUsed = time.Now()
	}
	c.mu.Unlock()
	if !ok || s == nil {
		return nil, false
	}

	workcount.LockCounted(ctx, &s.mu)
	// The store key omits Within. Never borrow a different attachment's watcher.
	sameWatch := s.root.watchRoot() == root.watchRoot()
	retired := s.retired || s.pins.drained
	status := s.coverageLocked().Status
	s.mu.Unlock()
	if !sameWatch || retired || status.State != StateReady || !status.Complete || c.isRootFenced(projectID, root.Path) {
		return nil, false
	}

	db, tx, status, err := s.readTx(ctx, status)
	if err != nil {
		return nil, false
	}
	if status.State != StateReady || !status.Complete || c.isRootFenced(projectID, root.Path) {
		_ = tx.Rollback()
		_ = db.Close()
		return nil, false
	}
	s.mu.Lock()
	retired = s.retired || s.pins.drained
	s.mu.Unlock()
	if retired {
		_ = tx.Rollback()
		_ = db.Close()
		return nil, false
	}
	return &IndexReader{db: db, tx: tx, Status: status, store: s}, true
}

// OpenIndex returns the latest generation, or nil before the first batch.
// Status.Complete marks discovery completion; Coverage reports omissions.
// Wait limits waiting without canceling discovery.
func (c *TreeStores) OpenIndex(ctx context.Context, projectID string, root Root, wait time.Duration) (*IndexReader, TreeStatus, error) {
	s, err := c.indexStore(ctx, projectID, root)
	if err != nil {
		return nil, TreeStatus{}, err
	}
	status, err := openStore(ctx, s, wait, c)
	if err != nil || status.State != StateReady {
		return nil, status, err
	}
	db, tx, status, err := s.readTx(ctx, status)
	if err != nil {
		return nil, status, err
	}
	return &IndexReader{db: db, tx: tx, Status: status, store: s}, status, nil
}

// TreeFilePageLimit bounds one page of file rows.
const TreeFilePageLimit = 512

// Audience comes from the host entry point.
type Audience uint8

const (
	AgentAudience Audience = iota
	HumanAudience
)

// FileScope separates agent metadata exclusion from human hidden-file filters.
// Capture and tool admission apply their own current source policies as well.
type FileScope struct {
	Audience      Audience
	IncludeHidden bool
}

func (s FileScope) clause() string {
	clause := "indexed=1 AND regular=1"
	if s.Audience != HumanAudience {
		clause += " AND agent_metadata=0"
	}
	if !s.IncludeHidden {
		clause += " AND hidden=0"
	}
	return clause
}

func (s FileScope) countColumn() string {
	if s.Audience == HumanAudience {
		if s.IncludeHidden {
			return "files"
		}
		return "visible_files"
	}
	if s.IncludeHidden {
		return "agent_files"
	}
	return "agent_visible_files"
}

// pathIndex names the partial index holding exactly this scope's files in path
// order. Left to choose, the planner picks admitted_nodes and reads every
// hidden row, which sorts ahead of visible paths, before the first match.
func (s FileScope) pathIndex() string {
	if s.IncludeHidden {
		return "all_files"
	}
	return "visible_files"
}

const indexFileColumns = "path,parent,name,depth,is_dir,symlink,size,mode,modified"

// FilePage visits regular files in path order within the reader's generation.
func (r *IndexReader) FilePage(ctx context.Context, scope FileScope, after string, limit int) ([]Entry, error) {
	if limit <= 0 || limit > TreeFilePageLimit {
		return nil, errors.New("catalog file page limit is outside its bounds")
	}
	// #nosec G202 -- Scope selects fixed SQL predicates and indexes; values are bound.
	rows, err := r.tx.QueryContext(ctx,
		"SELECT "+indexFileColumns+" FROM nodes INDEXED BY "+scope.pathIndex()+" WHERE "+scope.clause()+" AND path>? ORDER BY path LIMIT ?", after, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	entries := make([]Entry, 0, limit)
	rowsRead := 0
	defer func() {
		if rowsRead > 0 {
			r.rowsRead.Add(int64(rowsRead))
			if r.store != nil {
				r.store.work.rowsRead.Add(int64(rowsRead))
			}
		}
	}()
	for rows.Next() {
		var e Entry
		var modified int64
		if err := rows.Scan(&e.Path, &e.Parent, &e.Name, &e.Depth, &e.IsDir, &e.IsSymlink, &e.Size, &e.Mode, &modified); err != nil {
			return nil, err
		}
		e.Modified = time.Unix(0, modified).UTC()
		e.RootID = r.store.root.ID
		entries = append(entries, e)
		rowsRead++
	}
	return entries, rows.Err()
}

// FilePathsPage omits the metadata that path ranking does not consume.
func (r *IndexReader) FilePathsPage(ctx context.Context, scope FileScope, after string, limit int) ([]string, error) {
	if limit <= 0 || limit > TreeFilePageLimit {
		return nil, errors.New("catalog file page limit is outside its bounds")
	}
	return r.filePaths(ctx, scope, scope.pathIndex(), "path>? ORDER BY path LIMIT ?", after, limit)
}

// LiteralFilePathsPage narrows path candidates with required substrings. The
// caller still verifies its full query, including flags and path predicates.
func (r *IndexReader) LiteralFilePathsPage(ctx context.Context, scope FileScope, literals []string, caseSensitive bool, after string, limit int) ([]string, error) {
	if limit <= 0 || limit > TreeFilePageLimit {
		return nil, errors.New("catalog file page limit is outside its bounds")
	}
	column := "path"
	if !caseSensitive {
		column = "search_path"
	}
	clause := "path>?"
	args := []any{after}
	for _, literal := range literals {
		if !caseSensitive {
			literal = strings.ToLower(literal)
		}
		clause += " AND instr(" + column + ",?)>0"
		args = append(args, literal)
	}
	args = append(args, limit)
	return r.filePaths(ctx, scope, scope.pathIndex(), clause+" ORDER BY path LIMIT ?", args...)
}

// FileAddressPage serves the empty file-picker query in its ranking order.
func (r *IndexReader) FileAddressPage(ctx context.Context, scope FileScope, afterLength int, afterPath string, limit int) ([]string, error) {
	if limit <= 0 || limit > TreeFilePageLimit {
		return nil, errors.New("catalog file page limit is outside its bounds")
	}
	return r.filePaths(ctx, scope, "",
		"(length(CAST(path AS BLOB)),path)>(?,?) ORDER BY length(CAST(path AS BLOB)),path LIMIT ?", afterLength, afterPath, limit)
}

type FilePathMatch int

const (
	FileBasenamePrefix FilePathMatch = iota
	FileBasenameContains
	FilePathSubsequence
)

// MatchingFilePathsPage filters one ranking tier before paths cross the
// database boundary.
func (r *IndexReader) MatchingFilePathsPage(ctx context.Context, scope FileScope, query string, match FilePathMatch, after string, limit int) ([]string, error) {
	if limit <= 0 || limit > TreeFilePageLimit {
		return nil, errors.New("catalog file page limit is outside its bounds")
	}
	query = strings.ToLower(query)
	switch match {
	case FileBasenamePrefix:
		return r.filePaths(ctx, scope, "file_name", "path>? AND search_name GLOB ? ORDER BY path LIMIT ?", after, pathGlobLiteral(query)+"*", limit)
	case FileBasenameContains:
		return r.filePaths(ctx, scope, scope.pathIndex(), "path>? AND instr(search_name,?)>1 ORDER BY path LIMIT ?", after, query, limit)
	case FilePathSubsequence:
		var pattern strings.Builder
		pattern.WriteByte('*')
		for _, char := range query {
			pattern.WriteString(pathGlobLiteral(string(char)))
			pattern.WriteByte('*')
		}
		return r.filePaths(ctx, scope, scope.pathIndex(), "path>? AND instr(search_name,?)=0 AND search_path GLOB ? ORDER BY path LIMIT ?", after, query, pattern.String(), limit)
	default:
		return nil, errors.New("unknown path match tier")
	}
}

func pathGlobLiteral(query string) string {
	var literal strings.Builder
	for _, char := range query {
		switch char {
		case '*', '?', '[':
			literal.WriteByte('[')
			literal.WriteRune(char)
			literal.WriteByte(']')
		default:
			literal.WriteRune(char)
		}
	}
	return literal.String()
}

// NamedFiles resolves a bounded set of case-insensitive repository resources.
func (r *IndexReader) NamedFiles(ctx context.Context, scope FileScope, names []string) ([]string, error) {
	if len(names) == 0 || len(names) > TreeFilePageLimit {
		return nil, errors.New("catalog named file query is outside its bounds")
	}
	args := make([]any, len(names))
	for i, name := range names {
		args[i] = strings.ToLower(name)
	}
	return r.filePaths(ctx, scope, "",
		"lower(path) IN ("+strings.TrimSuffix(strings.Repeat("?,", len(names)), ",")+") ORDER BY path", args...)
}

func (r *IndexReader) filePaths(ctx context.Context, scope FileScope, index, clause string, args ...any) ([]string, error) {
	from := "nodes"
	if index != "" {
		from += " INDEXED BY " + index
	}
	// #nosec G202 -- index, scope and clause are internal SQL templates; query values are bound parameters.
	rows, err := r.tx.QueryContext(ctx, "SELECT path FROM "+from+" WHERE "+scope.clause()+" AND "+clause, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var paths []string
	rowsRead := 0
	defer func() {
		if rowsRead > 0 {
			r.rowsRead.Add(int64(rowsRead))
			if r.store != nil {
				r.store.work.rowsRead.Add(int64(rowsRead))
			}
		}
	}()
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		paths = append(paths, path)
		rowsRead++
	}
	return paths, rows.Err()
}

// FileCount is the regular files the published generation holds, which is
// fewer than the tree holds when directories were refused.
func (r *IndexReader) FileCount(ctx context.Context, scope FileScope) (int, error) {
	var count int
	err := r.tx.QueryRowContext(ctx, "SELECT "+scope.countColumn()+" FROM totals WHERE id=1").Scan(&count)
	r.rowsRead.Add(1)
	if r.store != nil {
		r.store.work.rowsRead.Add(1)
	}
	return count, err
}
