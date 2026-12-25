package declindex

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pagedview"
)

const (
	declarationFileSuffix = ".db"
	defaultMaxOpenStores  = 8
)

// Manager owns per-root declaration stores, default extractor registration, and
// coordinated lifecycle/invalidation operations.
type Manager struct {
	host        Host
	mu          sync.Mutex
	stores      map[string]*Store
	extractor   DeclarationExtractor
	openDBCount atomic.Int64
}

// NewManager constructs a declaration store manager bound to host callbacks.
func NewManager(host Host) *Manager {
	return &Manager{host: host}
}

// SetExtractor installs the default extractor used when a Query omits Extractor.
func (m *Manager) SetExtractor(extractor DeclarationExtractor) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.extractor = extractor
	m.mu.Unlock()
}

// DefaultExtractor returns the configured default extractor.
func (m *Manager) DefaultExtractor() DeclarationExtractor {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	ex := m.extractor
	m.mu.Unlock()
	return ex
}

func (m *Manager) isRootFenced(projectID, rootPath string) bool {
	if m == nil || m.host.IsRootFenced == nil {
		return false
	}
	return m.host.IsRootFenced(projectID, rootPath)
}

func (m *Manager) stampOf(info os.FileInfo) FileStamp {
	if m != nil && m.host.StampOf != nil {
		return m.host.StampOf(info)
	}
	return defaultFileStamp(info)
}

func (m *Manager) changeFloor(file *os.File) ChangeFloor {
	if m != nil && m.host.ChangeFloor != nil {
		return m.host.ChangeFloor(file)
	}
	return fspath.FileChangeFloor(file)
}

func (m *Manager) yieldBackground(ctx context.Context) error {
	if m.host.YieldBackground != nil {
		return m.host.YieldBackground(ctx)
	}
	return ctx.Err()
}

func (m *Manager) pathAllowed(rel string, scope Scope) bool {
	if m != nil && m.host.PathAllowed != nil {
		return m.host.PathAllowed(rel, scope)
	}
	return true
}

// AttachmentOf is the part of a store's file name that every store of one
// attached root shares, so a file still says whose it is after a restart.
func AttachmentOf(attachedRoot string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(attachedRoot)))
	return hex.EncodeToString(sum[:16])
}

// FileAttachment returns the AttachmentOf part of a store's file name.
func FileAttachment(name string) string {
	attachment, _, _ := strings.Cut(name, "-")
	return attachment
}

// Files returns the files of the registered stores, open or not.
func (m *Manager) Files() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	files := make([]string, 0, len(m.stores))
	for _, s := range m.stores {
		files = append(files, s.file)
	}
	return files
}

// StoreFor returns or creates the declaration Store of tree.
func (m *Manager) StoreFor(tree Tree) (*Store, error) {
	key := tree.Key
	m.mu.Lock()
	if m.stores == nil {
		m.stores = make(map[string]*Store)
	}
	if existing, ok := m.stores[key]; ok && existing != nil {
		if existing.isRetiring() {
			m.mu.Unlock()
			return nil, pagedview.ErrExpired
		}
		if !existing.IsRetired() {
			existing.lastUsedNano.Store(time.Now().UnixNano())
			m.mu.Unlock()
			return existing, nil
		}
	}
	m.mu.Unlock()

	dir, err := m.host.DirPath()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(schema + "\x00" + key))
	file := filepath.Join(dir, AttachmentOf(tree.attached())+"-"+hex.EncodeToString(sum[:])+declarationFileSuffix)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stores == nil {
		m.stores = make(map[string]*Store)
	}
	if existing, ok := m.stores[key]; ok && existing != nil {
		if existing.isRetiring() {
			return nil, pagedview.ErrExpired
		}
		if !existing.IsRetired() {
			existing.lastUsedNano.Store(time.Now().UnixNano())
			return existing, nil
		}
	}
	s := &Store{
		manager:   m,
		projectID: tree.ProjectID,
		rootID:    tree.RootID,
		rootPath:  tree.RootPath,
		attached:  tree.attached(),
		file:      file,
	}
	s.lastUsedNano.Store(time.Now().UnixNano())
	m.stores[key] = s
	return s, nil
}

func (m *Manager) maxOpenStores() int {
	if m != nil && m.host.MaxOpenStores > 0 {
		return m.host.MaxOpenStores
	}
	return defaultMaxOpenStores
}

// evictIdleDBs closes least-recently-used idle SQLite DB handles above
// maxOpenStores while retaining Store lifecycle and invalidation metadata in
// m.stores. Never acquires Store.mu while holding dbMu or vice versa.
func (m *Manager) evictIdleDBs(keep *Store) {
	if m == nil {
		return
	}
	limit := int64(m.maxOpenStores())
	if m.openDBCount.Load() <= limit {
		return
	}
	type cand struct {
		store    *Store
		lastUsed int64
	}
	m.mu.Lock()
	cands := make([]cand, 0, len(m.stores))
	for _, s := range m.stores {
		if s != nil && s != keep {
			cands = append(cands, cand{store: s, lastUsed: s.lastUsedNano.Load()})
		}
	}
	m.mu.Unlock()
	sort.Slice(cands, func(i, j int) bool {
		return cands[i].lastUsed < cands[j].lastUsed
	})
	for _, c := range cands {
		if m.openDBCount.Load() <= limit {
			break
		}
		c.store.tryCloseIdleDB()
	}
}

// Invalidate ends the coverage of every store whose root affected accepts. The
// next lookup finds the changed files from their own metadata and bytes.
func (m *Manager) Invalidate(affected func(storeRootPath string) bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	stores := make([]*Store, 0, len(m.stores))
	for _, s := range m.stores {
		stores = append(stores, s)
	}
	m.mu.Unlock()

	for _, s := range stores {
		if affected(s.rootPath) {
			s.invalidate()
		}
	}
}

// Drain cancels and joins all active background warming goroutines.
func (m *Manager) Drain(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	var pending []<-chan struct{}
	for _, s := range m.stores {
		s.mu.Lock()
		if s.warming && s.warmCancel != nil {
			s.warmCancel()
			pending = append(pending, s.warmDone)
		}
		s.mu.Unlock()
	}
	m.mu.Unlock()

	for _, done := range pending {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
		}
	}
	m.closeIdleDBs()
	return nil
}

func (m *Manager) closeIdleDBs() {
	m.mu.Lock()
	stores := make([]*Store, 0, len(m.stores))
	for _, s := range m.stores {
		if s != nil {
			stores = append(stores, s)
		}
	}
	m.mu.Unlock()
	for _, s := range stores {
		s.tryCloseIdleDB()
	}
}

// retire stops warming, closes pooled DBs, optionally unlinks DB files, and
// removes matching stores from the registry. A file it could not unlink stays
// for the next maintenance pass.
func (m *Manager) retire(match func(*Store) bool, unlinkFiles bool) error {
	if m == nil {
		return nil
	}
	var errs []error
	type retiringEntry struct {
		key   string
		store *Store
	}
	m.mu.Lock()
	var entries []retiringEntry
	var pending []<-chan struct{}
	var waitRetiring []<-chan struct{}
	for key, s := range m.stores {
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
		s.coverage = nil
		s.retireUnlink = unlinkFiles
		s.retireDone = make(chan struct{})
		if s.warming && s.warmCancel != nil {
			s.warmCancel()
			pending = append(pending, s.warmDone)
		}
		s.mu.Unlock()
		entries = append(entries, retiringEntry{key: key, store: s})
	}
	m.mu.Unlock()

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
				for _, file := range enginepaths.SQLiteFiles(e.store.file) {
					if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
						errs = append(errs, err)
					}
				}
				unlinked = true
			}

			m.mu.Lock()
			e.store.mu.Lock()
			if e.store.retireUnlink && !unlinked {
				e.store.mu.Unlock()
				m.mu.Unlock()
				continue
			}
			e.store.retiring = false
			e.store.retireUnlink = false
			done := e.store.retireDone
			e.store.retireDone = nil
			e.store.mu.Unlock()
			if m.stores[e.key] == e.store {
				delete(m.stores, e.key)
			}
			if done != nil {
				close(done)
			}
			m.mu.Unlock()
			break
		}
	}
	for _, done := range waitRetiring {
		<-done
	}
	return errors.Join(errs...)
}

// Clear retires all registered stores without deleting DB files.
func (m *Manager) Clear(_ context.Context) {
	_ = m.retire(func(*Store) bool { return true }, false)
}

// ReleaseRoot retires and unlinks all stores of the attached root rootPath.
func (m *Manager) ReleaseRoot(_ context.Context, rootPath string) error {
	rootPath = filepath.Clean(strings.TrimSpace(rootPath))
	return m.retire(func(s *Store) bool {
		return s.attached == rootPath
	}, true)
}

// SuspendProject retires all stores belonging to projectID without unlinking DB files.
func (m *Manager) SuspendProject(projectID string) {
	_ = m.retire(func(s *Store) bool {
		return s.projectID == projectID
	}, false)
}

// Store owns one root's derived SQLite declaration inventory and coalesces
// background warming for that root.
type Store struct {
	manager      *Manager
	projectID    string
	rootID       string
	rootPath     string
	attached     string
	file         string
	lastUsedNano atomic.Int64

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
	dbIdentity      os.FileInfo
	dbIncarnation   string

	// genSeq issues strictly monotonic write generations so an older scan
	// finishing last can never overwrite rows published by a newer scan.
	genSeq atomic.Uint64

	mu           sync.Mutex
	retired      bool
	retiring     bool
	retireUnlink bool
	retireDone   chan struct{}
	// invalidationSeq counts from zero in each Store, so it is never stored.
	invalidationSeq uint64
	warming         bool
	warmDone        chan struct{}
	warmCancel      context.CancelFunc
	// coverage holds one snapshot for each set of callers, by its admission key.
	coverage map[string]coverageSnapshot
}

// File returns the SQLite file path for this store.
func (s *Store) File() string { return s.file }

// IsRetired reports whether the store has been retired.
func (s *Store) IsRetired() bool {
	s.mu.Lock()
	retired := s.retired
	s.mu.Unlock()
	return retired
}

func (s *Store) isRetiring() bool {
	s.mu.Lock()
	retiring := s.retiring
	s.mu.Unlock()
	return retiring
}

func (s *Store) isWarming() bool {
	s.mu.Lock()
	warming := s.warming
	s.mu.Unlock()
	return warming
}

func (s *Store) nextGeneration() uint64 {
	return s.genSeq.Add(1)
}

func (s *Store) syncGenFloor(floor uint64) {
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

func (s *Store) invalidate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.invalidationSeq++
	s.coverage = nil
}

func (s *Store) invalidations() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.invalidationSeq
}

// A catalog instance or watch generation is meaningful only to the owner
// of the live reader. A persisted declaration revision alone is not proof.
type coverageProof struct {
	watch              WatchProof
	catalog            bool
	instance, revision uint64
}

func currentProof(ctx context.Context, req Query, idx CleanIndex) coverageProof {
	if idx != nil {
		instance, revision, ok := idx.ValidateCoverage(ctx)
		if ok && instance == idx.Instance() && revision == idx.Revision() {
			return coverageProof{catalog: true, instance: instance, revision: revision}
		}
	} else if req.WatchState != nil {
		return coverageProof{watch: req.WatchState(ctx)}
	}
	return coverageProof{}
}

func (p coverageProof) valid() bool { return p.catalog || p.watch.Valid }

type coverageSnapshot struct {
	proof         coverageProof
	parserVersion string
	revision      uint64
	// verifiedSeq is the invalidationSeq from before the files were checked.
	verifiedSeq   uint64
	verifiedScope int
	admitsKey     string
	// complete means that no file was left out for the caller's sake.
	complete bool
	// bounded marks a lookup that left out the lazy directories.
	bounded bool
	// retry says that a file failed for a reason that may pass. Its failure is
	// not settled, so only a query that keeps failures may answer from here.
	retry bool
}

func (s *Store) recordCoverage(ws coverageSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retired || s.invalidationSeq != ws.verifiedSeq {
		return
	}
	maps.DeleteFunc(s.coverage, func(_ string, old coverageSnapshot) bool {
		return old.proof != ws.proof || old.parserVersion != ws.parserVersion || old.revision != ws.revision
	})
	if s.coverage == nil {
		s.coverage = map[string]coverageSnapshot{}
	}
	// Independent scopes do not prove their union.
	s.coverage[ws.admitsKey] = ws
}

func (s *Store) matchesCoverage(proof coverageProof, meta metaRecord, req Query) (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retired || !proof.valid() {
		return 0, false
	}
	for _, ws := range s.coverage {
		if ws.proof != proof || ws.parserVersion != meta.parserVersion || ws.revision != meta.revision ||
			req.Scope.Mask()&^ws.verifiedScope != 0 || ws.bounded && req.Boundary == nil || ws.retry && !req.keepsFailures() {
			continue
		}
		if ws.complete || ws.admitsKey != "" && ws.admitsKey == req.facts.AdmitsKey {
			return ws.verifiedSeq, true
		}
	}
	return 0, false
}

func (s *Store) waitIdleLocked() <-chan struct{} {
	if s.dbIdle == nil {
		s.dbIdle = make(chan struct{})
	}
	return s.dbIdle
}

func (s *Store) broadcastIdleLocked() {
	if s.dbIdle != nil {
		close(s.dbIdle)
		s.dbIdle = nil
	}
}

func (s *Store) noteDBOpenedLocked() {
	if s.manager != nil {
		s.manager.openDBCount.Add(1)
	}
}

func (s *Store) noteDBClosedLocked() {
	if s.manager != nil {
		s.manager.openDBCount.Add(-1)
	}
}

func (s *Store) tryCloseIdleDB() {
	s.dbMu.Lock()
	if s.dbUsers > 0 || s.dbSwitching || s.dbClosing || s.db == nil {
		s.dbMu.Unlock()
		return
	}
	toClose := s.db
	s.db = nil
	s.dbParserVersion = ""
	s.dbClosing = true
	s.noteDBClosedLocked()
	s.dbMu.Unlock()
	_ = toClose.Close()
	s.dbMu.Lock()
	s.dbClosing = false
	s.broadcastIdleLocked()
	s.dbMu.Unlock()
}

func (s *Store) drainAndCloseDB() {
	for {
		s.dbMu.Lock()
		if s.dbUsers == 0 && !s.dbSwitching && !s.dbClosing {
			toClose := s.db
			s.db = nil
			s.dbParserVersion = ""
			if toClose != nil {
				s.dbClosing = true
				s.noteDBClosedLocked()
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

func (s *Store) releaseDB() {
	s.dbMu.Lock()
	s.dbUsers--
	var toClose *sql.DB
	idleNow := s.dbUsers == 0
	if idleNow {
		if s.IsRetired() && s.db != nil && !s.dbSwitching && !s.dbClosing {
			toClose = s.db
			s.db = nil
			s.dbParserVersion = ""
			s.dbClosing = true
			s.noteDBClosedLocked()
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
		return
	}
	if idleNow && s.manager != nil && s.manager.openDBCount.Load() > int64(s.manager.maxOpenStores()) {
		s.manager.evictIdleDBs(nil)
	}
}

// openFile opens the store's file and stamps its use for retention.
func (s *Store) openFile(ctx context.Context) (*sql.DB, error) {
	if s.manager != nil && s.manager.host.AwaitFile != nil {
		if err := s.manager.host.AwaitFile(ctx, s.file); err != nil {
			return nil, err
		}
	}
	db, err := openDB(ctx, s.file)
	if err == nil {
		now := time.Now()
		_ = os.Chtimes(s.file, now, now)
	}
	return db, err
}

// acquireDB acquires a leased *sql.DB handle verified for parserVersion.
func (s *Store) acquireDB(ctx context.Context, parserVersion string) (*sql.DB, metaRecord, func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, metaRecord{}, nil, err
		}
		s.dbMu.Lock()
		if s.IsRetired() {
			s.dbMu.Unlock()
			return nil, metaRecord{}, nil, pagedview.ErrExpired
		}
		if s.dbSwitching || s.dbClosing {
			idle := s.waitIdleLocked()
			s.dbMu.Unlock()
			select {
			case <-ctx.Done():
				return nil, metaRecord{}, nil, ctx.Err()
			case <-idle:
				continue
			}
		}
		if s.db != nil && s.dbParserVersion == parserVersion {
			db := s.db
			s.dbUsers++
			s.lastUsedNano.Store(time.Now().UnixNano())
			s.dbMu.Unlock()

			meta, err := readMeta(ctx, db)
			if err != nil {
				s.releaseDB()
				return nil, metaRecord{}, nil, err
			}
			// A different owner can switch the persisted parser without
			// consulting this process's lease. Re-enter exclusive setup.
			if meta.parserVersion != parserVersion {
				s.dbMu.Lock()
				s.dbParserVersion = ""
				s.dbMu.Unlock()
				s.releaseDB()
				continue
			}
			return db, meta, s.releaseDB, nil
		}
		if s.dbUsers > 0 {
			idle := s.waitIdleLocked()
			s.dbMu.Unlock()
			select {
			case <-ctx.Done():
				return nil, metaRecord{}, nil, ctx.Err()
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
			db, openErr = s.openFile(ctx)
			if openErr == nil {
				s.bindDatabaseFile(ctx, db)
			}
		}
		var meta metaRecord
		var metaErr error
		if openErr == nil {
			s.writeMu.Lock()
			meta, _, metaErr = ensureParserVersion(ctx, db, parserVersion)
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
				return nil, metaRecord{}, nil, openErr
			}
			return nil, metaRecord{}, nil, metaErr
		}
		s.db = db
		s.dbParserVersion = parserVersion
		openedNew := existingDB == nil
		if openedNew {
			s.noteDBOpenedLocked()
		}
		if s.IsRetired() {
			toClose := s.db
			s.db = nil
			s.dbParserVersion = ""
			if toClose != nil {
				s.dbClosing = true
				s.noteDBClosedLocked()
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
			return nil, metaRecord{}, nil, pagedview.ErrExpired
		}
		s.dbUsers++
		s.lastUsedNano.Store(time.Now().UnixNano())
		s.broadcastIdleLocked()
		s.dbMu.Unlock()
		if openedNew && s.manager != nil {
			s.manager.evictIdleDBs(s)
		}
		return db, meta, s.releaseDB, nil
	}
}

func (s *Store) hasCoverage(parser string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retired {
		return false
	}
	for _, ws := range s.coverage {
		if ws.parserVersion == parser {
			return true
		}
	}
	return false
}

// bindDatabaseFile runs during an exclusive switch with no live DB leases.
// Idle handle eviction preserves the same owner's proof. Replacing the file
// discards it, even when parser and revision numbers coincide.
func (s *Store) bindDatabaseFile(ctx context.Context, db *sql.DB) {
	info, err := os.Stat(s.file)
	var incarnation string
	if err == nil {
		err = db.QueryRowContext(ctx, "SELECT token FROM decl_incarnation WHERE id=1").Scan(&incarnation)
	}
	same := err == nil && len(incarnation) == 16 && s.dbIdentity != nil && os.SameFile(info, s.dbIdentity) && incarnation == s.dbIncarnation
	s.dbIdentity = info
	s.dbIncarnation = incarnation
	if same {
		return
	}
	s.mu.Lock()
	s.coverage = nil
	s.mu.Unlock()
}
