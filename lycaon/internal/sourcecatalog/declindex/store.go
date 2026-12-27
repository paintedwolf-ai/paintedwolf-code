package declindex

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/pagedview"
)

const (
	declarationFileSuffix = ".db"
	defaultMaxOpenStores  = 8
	// DefaultTouchInterval bounds how often an open stamps last use on a store file.
	DefaultTouchInterval = 24 * time.Hour
)

// Manager owns per-root declaration stores, default extractor registration, and
// coordinated lifecycle/invalidation operations.
type Manager struct {
	host         Host
	mu           sync.Mutex
	stores       map[string]*Store
	extractor    DeclarationExtractor
	openDBCount  atomic.Int64
	beforeOpen   func(fsPath string) error
	readMetaHook func(context.Context, *sql.DB) (metaRecord, error)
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
	return FileStamp{Modified: info.ModTime().UnixNano(), Changed: info.ModTime().UnixNano()}
}

func (m *Manager) pathAllowed(rel string, scope Scope) bool {
	if m != nil && m.host.PathAllowed != nil {
		return m.host.PathAllowed(rel, scope)
	}
	return true
}

// StoreFor returns or creates the declaration Store for a canonical root key.
func (m *Manager) StoreFor(ctx context.Context, key, projectID, rootID, rootPath string) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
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
	file := filepath.Join(dir, hex.EncodeToString(sum[:])+declarationFileSuffix)

	var admitted *Store
	insert := func() error {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.stores == nil {
			m.stores = make(map[string]*Store)
		}
		if existing, ok := m.stores[key]; ok && existing != nil {
			if existing.isRetiring() {
				return pagedview.ErrExpired
			}
			if !existing.IsRetired() {
				existing.lastUsedNano.Store(time.Now().UnixNano())
				admitted = existing
				return nil
			}
		}
		s := &Store{
			manager:   m,
			projectID: projectID,
			rootID:    rootID,
			rootPath:  rootPath,
			file:      file,
		}
		s.lastUsedNano.Store(time.Now().UnixNano())
		m.stores[key] = s
		admitted = s
		return nil
	}
	if m.host.AdmitStore != nil {
		if err := m.host.AdmitStore(ctx, rootPath, file, insert); err != nil {
			return nil, err
		}
		return admitted, nil
	}
	if err := insert(); err != nil {
		return nil, err
	}
	return admitted, nil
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

// Invalidate marks affected stores dirty using a caller-supplied root matcher.
func (m *Manager) Invalidate(match func(storeRootPath string) ([]string, bool)) {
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
		changed, relevant := match(s.rootPath)
		if !relevant {
			continue
		}
		s.markDirty(changed)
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

// RetentionSource describes the declaration store directory and file suffix
// for unified rebuildable-store retention.
type RetentionSource struct {
	Dir    string
	Suffix string
}

// RetentionSource returns the declaration store directory and file suffix.
func (m *Manager) RetentionSource() (RetentionSource, error) {
	if m == nil || m.host.DirPath == nil {
		return RetentionSource{}, nil
	}
	dir, err := m.host.DirPath()
	if err != nil {
		return RetentionSource{}, err
	}
	return RetentionSource{
		Dir:    dir,
		Suffix: declarationFileSuffix,
	}, nil
}

// OpenFiles returns the set of declaration DB file paths currently registered in memory.
func (m *Manager) OpenFiles() map[string]struct{} {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.stores) == 0 {
		return nil
	}
	open := make(map[string]struct{}, len(m.stores))
	for _, s := range m.stores {
		if s != nil {
			open[s.file] = struct{}{}
		}
	}
	return open
}

// retire stops warming, closes pooled DBs, optionally unlinks DB files, and
// removes matching stores from the registry.
func (m *Manager) retire(match func(*Store) bool, unlinkFiles bool) error {
	if m == nil {
		return nil
	}
	type retiringEntry struct {
		key   string
		store *Store
	}
	type waitingEntry struct {
		done  <-chan struct{}
		store *Store
	}
	m.mu.Lock()
	var entries []retiringEntry
	var pending []<-chan struct{}
	var waitRetiring []waitingEntry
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
				waitRetiring = append(waitRetiring, waitingEntry{done: s.retireDone, store: s})
			}
			s.mu.Unlock()
			continue
		}
		s.retired = true
		s.retiring = true
		s.coverage = nil
		s.retireUnlink = unlinkFiles
		s.retireErr = nil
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
	var errs []error
	for _, e := range entries {
		e.store.drainAndCloseDB()
		unlinked := false
		var storeErr error
		for {
			e.store.mu.Lock()
			doUnlink := e.store.retireUnlink && !unlinked
			e.store.mu.Unlock()
			if doUnlink {
				var unlinkErrs []error
				for _, candidate := range enginepaths.SQLiteFiles(e.store.file) {
					if err := os.Remove(candidate); err != nil && !errors.Is(err, os.ErrNotExist) {
						unlinkErrs = append(unlinkErrs, err)
					}
				}
				storeErr = errors.Join(unlinkErrs...)
				unlinked = true
			}

			m.mu.Lock()
			e.store.mu.Lock()
			if e.store.retireUnlink && !unlinked {
				e.store.mu.Unlock()
				m.mu.Unlock()
				continue
			}
			e.store.retireErr = storeErr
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
		if storeErr != nil {
			errs = append(errs, storeErr)
		}
	}
	for _, w := range waitRetiring {
		<-w.done
		if unlinkFiles {
			w.store.mu.Lock()
			err := w.store.retireErr
			w.store.mu.Unlock()
			if err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// Clear retires all registered stores without deleting DB files.
func (m *Manager) Clear(_ context.Context) {
	_ = m.retire(func(*Store) bool { return true }, false)
}

// ReleaseRoot retires and unlinks all stores for rootPath.
func (m *Manager) ReleaseRoot(_ context.Context, rootPath string) error {
	rootPath = filepath.Clean(strings.TrimSpace(rootPath))
	return m.retire(func(s *Store) bool {
		return filepath.Clean(s.rootPath) == rootPath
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
	genSeq         atomic.Uint64
	dirtySnapshots atomic.Int64

	mu              sync.Mutex
	retired         bool
	retiring        bool
	retireUnlink    bool
	retireErr       error
	retireDone      chan struct{}
	touched         time.Time
	invalidationSeq uint64
	dirtyAllSeq     uint64
	dirtyPathSeq    map[string]uint64
	verifiedPathSeq map[string]uint64
	warming         bool
	warmDone        chan struct{}
	warmCancel      context.CancelFunc
	coverageID      uint64
	coverage        *coverageSnapshot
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

func (s *Store) markDirty(paths []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.invalidationSeq++
	s.coverage = nil
	seq := s.invalidationSeq
	if len(paths) == 0 {
		s.dirtyAllSeq = seq
		return
	}
	if s.dirtyPathSeq == nil {
		s.dirtyPathSeq = make(map[string]uint64, len(paths))
	}
	for _, p := range paths {
		if p != "." && fs.ValidPath(p) {
			s.dirtyPathSeq[p] = seq
		} else {
			// Root-level invalidation (e.g. ".") dirties the whole root.
			s.dirtyAllSeq = seq
		}
	}
}

type dirtySnapshot struct {
	seq             uint64
	allSeq          uint64
	pathSeq         map[string]uint64
	verifiedPathSeq map[string]uint64
}

func (d dirtySnapshot) requiredSeq(rel string) uint64 {
	req := d.allSeq
	if ps := d.pathSeq[rel]; ps > req {
		req = ps
	}
	return req
}

func (d dirtySnapshot) verifiedSeq(rel string) uint64 {
	return d.verifiedPathSeq[rel]
}

func (s *Store) currentInvalidationSeq() uint64 {
	s.mu.Lock()
	seq := s.invalidationSeq
	s.mu.Unlock()
	return seq
}

// snapshotDirty reads the current invalidation state WITHOUT consuming it.
// Consumption happens only after a successful commit for the verified paths/scope.
func (s *Store) snapshotDirty() dirtySnapshot {
	s.dirtySnapshots.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	var copyMap map[string]uint64
	if len(s.dirtyPathSeq) > 0 {
		copyMap = make(map[string]uint64, len(s.dirtyPathSeq))
		for k, v := range s.dirtyPathSeq {
			copyMap[k] = v
		}
	}
	var copyVerified map[string]uint64
	if len(s.verifiedPathSeq) > 0 {
		copyVerified = make(map[string]uint64, len(s.verifiedPathSeq))
		for k, v := range s.verifiedPathSeq {
			copyVerified[k] = v
		}
	}
	return dirtySnapshot{
		seq:             s.invalidationSeq,
		allSeq:          s.dirtyAllSeq,
		pathSeq:         copyMap,
		verifiedPathSeq: copyVerified,
	}
}

func (s *Store) snapshotVerifiedPaths(paths []string) map[string]uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.verifiedPathSeq) == 0 || len(paths) == 0 {
		return nil
	}
	out := make(map[string]uint64, len(paths))
	for _, p := range paths {
		if v, ok := s.verifiedPathSeq[p]; ok {
			out[p] = v
		}
	}
	return out
}

// markPathsCleaned records this process's verified sequence for published paths
// and prunes dirtyPathSeq entries satisfied by verifiedSeq.
func (s *Store) markPathsCleaned(paths []string, verifiedSeq uint64) {
	if len(paths) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.verifiedPathSeq == nil {
		s.verifiedPathSeq = make(map[string]uint64, len(paths))
	}
	for _, p := range paths {
		if verifiedSeq > s.verifiedPathSeq[p] {
			s.verifiedPathSeq[p] = verifiedSeq
		}
		if cur, ok := s.dirtyPathSeq[p]; ok && cur <= verifiedSeq {
			delete(s.dirtyPathSeq, p)
		}
	}
}

// markPathsDeleted drops verifiedPathSeq entries for deleted files and prunes
// dirtyPathSeq entries satisfied by verifiedSeq.
func (s *Store) markPathsDeleted(paths []string, verifiedSeq uint64) {
	if len(paths) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range paths {
		delete(s.verifiedPathSeq, p)
		if cur, ok := s.dirtyPathSeq[p]; ok && cur <= verifiedSeq {
			delete(s.dirtyPathSeq, p)
		}
	}
}

// settleAbsentPaths prunes dirtyPathSeq and verifiedPathSeq entries for paths
// absent from a complete whole-folder scan up to verifiedSeq, preserving newer
// invalidations (> verifiedSeq) and unsettled/unreadable paths.
func (s *Store) settleAbsentPaths(present map[string]struct{}, unsettled []DeclarationFileError, verifiedSeq uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for p, seq := range s.dirtyPathSeq {
		if seq > verifiedSeq {
			continue
		}
		if _, found := present[p]; found {
			continue
		}
		if pathUnsettled(p, unsettled) {
			continue
		}
		delete(s.dirtyPathSeq, p)
		delete(s.verifiedPathSeq, p)
	}
	for p := range s.verifiedPathSeq {
		if _, found := present[p]; found {
			continue
		}
		if pathUnsettled(p, unsettled) {
			continue
		}
		if cur, ok := s.dirtyPathSeq[p]; ok && cur > verifiedSeq {
			continue
		}
		delete(s.verifiedPathSeq, p)
	}
}

// A catalog instance or watch generation is meaningful only to the owner
// of the live reader. A persisted declaration revision alone is not proof.
type coverageProof struct {
	boundary           string
	watch              WatchProof
	catalog            bool
	instance, revision uint64
}

func currentProof(ctx context.Context, req Query, idx CleanIndex) coverageProof {
	if idx != nil {
		instance, revision, ok := idx.ValidateCoverage(ctx)
		if ok && instance == idx.Instance() && revision == idx.Revision() {
			return coverageProof{boundary: req.Boundary.Identity, catalog: true, instance: instance, revision: revision}
		}
	} else if req.WatchState != nil {
		return coverageProof{boundary: req.Boundary.Identity, watch: req.WatchState(ctx)}
	}
	return coverageProof{}
}

func (p coverageProof) valid() bool { return p.catalog || p.watch.Valid }

type coverageSnapshot struct {
	id            uint64
	proof         coverageProof
	parserVersion string
	revision      uint64
	verifiedSeq   uint64
	verifiedScope int
	owedReads     []string
}

func (s *Store) hasDirtyAfterLocked(verifiedSeq uint64) bool {
	if s.invalidationSeq > verifiedSeq || s.dirtyAllSeq > verifiedSeq {
		return true
	}
	for _, seq := range s.dirtyPathSeq {
		if seq > verifiedSeq {
			return true
		}
	}
	return false
}

func (s *Store) recordCoverage(ws coverageSnapshot) {
	if len(ws.owedReads) > 0 {
		owed := slices.Clone(ws.owedReads)
		slices.Sort(owed)
		ws.owedReads = slices.Compact(owed)
	} else {
		ws.owedReads = nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retired || s.hasDirtyAfterLocked(ws.verifiedSeq) {
		return
	}
	s.coverageID++
	ws.id = s.coverageID
	// Independent scopes do not prove their union.
	s.coverage = &ws
}

func (s *Store) matchesCoverage(proof coverageProof, meta metaRecord, req Query) (uint64, uint64, []string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ws := s.coverage
	if s.retired || ws == nil || !proof.valid() || ws.proof != proof ||
		ws.parserVersion != meta.parserVersion || ws.revision != meta.revision ||
		req.Scope.Mask()&^ws.verifiedScope != 0 || s.hasDirtyAfterLocked(ws.verifiedSeq) {
		return 0, 0, nil, false
	}
	return ws.verifiedSeq, ws.id, slices.Clone(ws.owedReads), true
}

func (s *Store) updateCoverageOwed(snapshotID, verifiedSeq, newRevision uint64, resolvedPaths []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ws := s.coverage
	if s.retired || ws == nil || ws.id != snapshotID || ws.verifiedSeq != verifiedSeq || s.hasDirtyAfterLocked(verifiedSeq) {
		return
	}
	if newRevision > ws.revision {
		ws.revision = newRevision
	}
	if len(resolvedPaths) == 0 || len(ws.owedReads) == 0 {
		return
	}
	resolved := make(map[string]struct{}, len(resolvedPaths))
	for _, p := range resolvedPaths {
		resolved[p] = struct{}{}
	}
	remaining := ws.owedReads[:0]
	for _, p := range ws.owedReads {
		if _, ok := resolved[p]; !ok {
			remaining = append(remaining, p)
		}
	}
	if len(remaining) == 0 {
		ws.owedReads = nil
	} else {
		ws.owedReads = slices.Clone(remaining)
	}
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
			s.touchIfDue()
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
			db, openErr = openDB(ctx, s.file)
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
		s.touchIfDue()
		return db, meta, s.releaseDB, nil
	}
}

func (s *Store) touchIfDue() {
	now := time.Now()
	s.mu.Lock()
	if !s.touched.IsZero() && now.Sub(s.touched) < DefaultTouchInterval {
		s.mu.Unlock()
		return
	}
	s.touched = now
	file := s.file
	s.mu.Unlock()
	_ = os.Chtimes(file, now, now)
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
	s.verifiedPathSeq = nil
	s.mu.Unlock()
}
