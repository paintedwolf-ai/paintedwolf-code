package privategit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/fseffect"
)

type leaseRecord struct {
	id     string
	kind   LeaseKind
	holder string
	oids   map[string]struct{}
	packs  map[string]struct{}
}

type persistedLeaseRecord struct {
	FormatVersion int       `json:"format_version"`
	ID            string    `json:"id"`
	Kind          LeaseKind `json:"kind"`
	Holder        string    `json:"holder"`
	OIDs          []string  `json:"oids,omitempty"`
	Packs         []string  `json:"packs,omitempty"`
}

type storeStock struct {
	packOIDs              map[string]map[string]struct{}
	compactPacks          map[string]*compactPackIndex
	packSizes             map[string]int64
	looseSizes            map[string]int64
	logicalOIDRefs        map[string]int
	compactObjectsTotal   int64
	nonCompactOnlyObjects int64
	looseBytesTotal       int64
	packBytesTotal        int64
	startupDuration       time.Duration
}

// RetainedObjectStore manages the engine-retained content-addressed Git object store.
type RetainedObjectStore struct {
	rootDir    string
	objectsDir string
	importsDir string

	mu                  sync.Mutex
	nextLease           uint64
	leases              map[string]*leaseRecord
	releasedLeases      map[string]struct{}
	stock               storeStock
	removeLeaseRecordFn func(string) error

	objectsImported   atomic.Int64
	objectsReused     atomic.Int64
	bytesImported     atomic.Int64
	bytesReused       atomic.Int64
	bytesNewlyWritten atomic.Int64
}

// NewRetainedObjectStore initializes or opens an engine-retained Git object store at rootDir.
func NewRetainedObjectStore(rootDir string) (*RetainedObjectStore, error) {
	return NewRetainedObjectStoreContext(context.Background(), rootDir)
}

// NewRetainedObjectStoreContext initializes or opens an engine-retained Git object store at rootDir,
// honoring ctx cancellation while reconstructing preexisting stock on disk.
func NewRetainedObjectStoreContext(ctx context.Context, rootDir string) (*RetainedObjectStore, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(rootDir) == "" {
		return nil, fmt.Errorf("privategit: retained store rootDir is required")
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, err
	}
	objectsDir := filepath.Join(absRoot, "objects")
	importsDir := filepath.Join(absRoot, "imports")
	for _, d := range []string{
		absRoot,
		objectsDir,
		filepath.Join(objectsDir, "info"),
		filepath.Join(objectsDir, "pack"),
		filepath.Join(absRoot, "refs"),
		filepath.Join(absRoot, "leases"),
		importsDir,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("privategit: create store dir %s: %w", d, err)
		}
	}
	if err := removeAbandonedCheckRepos(absRoot); err != nil {
		return nil, fmt.Errorf("privategit: clear abandoned checks: %w", err)
	}
	headPath := filepath.Join(absRoot, "HEAD")
	if _, err := os.Stat(headPath); os.IsNotExist(err) {
		_ = os.WriteFile(headPath, []byte("ref: refs/heads/main\n"), 0o644)
	}
	s := &RetainedObjectStore{
		rootDir:        absRoot,
		objectsDir:     objectsDir,
		importsDir:     importsDir,
		leases:         make(map[string]*leaseRecord),
		releasedLeases: make(map[string]struct{}),
		stock: storeStock{
			packOIDs:       make(map[string]map[string]struct{}),
			compactPacks:   make(map[string]*compactPackIndex),
			packSizes:      make(map[string]int64),
			looseSizes:     make(map[string]int64),
			logicalOIDRefs: make(map[string]int),
		},
	}
	if err := initStockFromDiskLocked(ctx, s); err != nil {
		return nil, err
	}
	sweepAbandonedLeaseStagingAtStartup(ctx, s)
	problems, err := loadPersistedLeasesLocked(s, ctx.Err)
	if err != nil {
		return nil, err
	}
	for _, p := range problems {
		slog.WarnContext(ctx, "privategit: unreadable lease state at startup; retaining objects until repaired", "path", p.path, "err", p.err)
	}
	return s, nil
}

// RootDir returns the store's top-level directory.
func (s *RetainedObjectStore) RootDir() string {
	return s.rootDir
}

// ObjectsDir returns the read-only content-addressed objects directory used for alternates.
func (s *RetainedObjectStore) ObjectsDir() string {
	return s.objectsDir
}

// Metrics returns an O(1) snapshot of the store's cumulative and retained stock counters.
func (s *RetainedObjectStore) Metrics() StoreMetrics {
	s.mu.Lock()
	retainedObjects := s.stock.compactObjectsTotal + s.stock.nonCompactOnlyObjects
	retainedBytes := s.stock.looseBytesTotal + s.stock.packBytesTotal
	startupDur := s.stock.startupDuration
	s.mu.Unlock()
	return StoreMetrics{
		ObjectsImported:     s.objectsImported.Load(),
		ObjectsReused:       s.objectsReused.Load(),
		BytesImported:       s.bytesImported.Load(),
		BytesReused:         s.bytesReused.Load(),
		BytesNewlyWritten:   s.bytesNewlyWritten.Load(),
		RetainedObjects:     retainedObjects,
		RetainedBytes:       retainedBytes,
		StartupInitDuration: startupDur,
	}
}

// RecordPrivateWriteBytes adds newly written private object bytes to the store metrics.
func (s *RetainedObjectStore) RecordPrivateWriteBytes(n int64) {
	if n > 0 {
		s.bytesNewlyWritten.Add(n)
	}
}

// RetainForView creates an active object retention lease for a mounted or materialized view.
func (s *RetainedObjectStore) RetainForView(viewID string, oids []string) (string, error) {
	return createStoreLease(s, LeaseView, viewID, oids)
}

// RetainForCheckpoint creates or extends the single checkpoint retention lease for checkpointID.
func (s *RetainedObjectStore) RetainForCheckpoint(checkpointID string, oids []string) (string, error) {
	return retainCheckpointLease(s, checkpointID, oids)
}

// RetainForStackedChild creates an active lease for a stacked child workspace over a checkpoint.
func (s *RetainedObjectStore) RetainForStackedChild(childViewID, parentCheckpointID string, oids []string) (string, error) {
	return createStoreLease(s, LeaseStackedChild, childViewID+":"+parentCheckpointID, oids)
}

// resolveLeaseTargetsLocked names what retains oids: the packs, and the objects no leased pack holds.
// A large history is almost all packed, so a lease does not repeat what its packs already say.
func resolveLeaseTargetsLocked(s *RetainedObjectStore, oids []string) (map[string]struct{}, map[string]struct{}) {
	packSet := make(map[string]struct{})
	var objects []string
	for _, raw := range oids {
		oid := strings.ToLower(strings.TrimSpace(raw))
		if oid == "" {
			continue
		}
		if base, isPack := strings.CutPrefix(oid, "pack:"); isPack {
			base = strings.TrimSuffix(strings.TrimSuffix(base, ".pack"), ".idx")
			if base != "" {
				packSet[base] = struct{}{}
			}
			continue
		}
		objects = append(objects, oid)
	}
	for packName := range s.stock.packOIDs {
		if len(s.stock.packOIDs[packName]) == 0 {
			packSet[packName] = struct{}{}
		}
	}
	for packName, comp := range s.stock.compactPacks {
		if comp.count() == 0 {
			packSet[packName] = struct{}{}
		}
	}
	var leased []string
	for name := range packSet {
		leased = append(leased, name)
	}
	oidSet := make(map[string]struct{})
	for _, oid := range objects {
		if slices.ContainsFunc(leased, func(name string) bool { return s.stock.packHolds(name, oid) }) {
			continue
		}
		pack, found := s.stock.packHolding(oid)
		if !found {
			oidSet[oid] = struct{}{}
			continue
		}
		packSet[pack] = struct{}{}
		leased = append(leased, pack)
	}
	return oidSet, packSet
}

func retainCheckpointLease(s *RetainedObjectStore, checkpointID string, oids []string) (string, error) {
	if strings.TrimSpace(checkpointID) == "" {
		return "", fmt.Errorf("privategit: lease holder is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	oidSet, packSet := resolveLeaseTargetsLocked(s, oids)
	return consolidateCheckpointLeasesLocked(s, checkpointID, oidSet, packSet, true)
}

// consolidateCheckpointLeasesLocked merges every existing checkpoint lease for
// checkpointID together with extraOIDs/extraPacks into the canonical lowest-ID
// surviving lease, persists the surviving lease first, and only then releases
// any extra leases for checkpointID. If persisting fails, nothing is released.
func consolidateCheckpointLeasesLocked(
	s *RetainedObjectStore,
	checkpointID string,
	extraOIDs, extraPacks map[string]struct{},
	createIfMissing bool,
) (string, error) {
	var ids []string
	for id, rec := range s.leases {
		if rec != nil && rec.kind == LeaseCheckpoint && rec.holder == checkpointID {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	if len(ids) == 0 {
		if !createIfMissing {
			return "", nil
		}
		return createStoreLeaseLocked(s, LeaseCheckpoint, checkpointID, extraOIDs, extraPacks)
	}
	surviving := s.leases[ids[0]]
	mergedOIDs := maps.Clone(surviving.oids)
	if mergedOIDs == nil {
		mergedOIDs = make(map[string]struct{}, len(extraOIDs))
	}
	mergedPacks := maps.Clone(surviving.packs)
	if mergedPacks == nil {
		mergedPacks = make(map[string]struct{}, len(extraPacks))
	}
	for _, extraID := range ids[1:] {
		extra := s.leases[extraID]
		if extra == nil {
			continue
		}
		maps.Copy(mergedOIDs, extra.oids)
		maps.Copy(mergedPacks, extra.packs)
	}
	maps.Copy(mergedOIDs, extraOIDs)
	maps.Copy(mergedPacks, extraPacks)

	needsWrite := len(ids) > 1 || len(mergedOIDs) != len(surviving.oids) || len(mergedPacks) != len(surviving.packs)
	if needsWrite {
		updated := &leaseRecord{
			id:     surviving.id,
			kind:   surviving.kind,
			holder: surviving.holder,
			oids:   mergedOIDs,
			packs:  mergedPacks,
		}
		if err := persistStoreLeaseRecordLocked(s, updated); err != nil {
			return "", err
		}
		s.leases[surviving.id] = updated
		delete(s.releasedLeases, surviving.id)
	}
	var errs []error
	for _, extraID := range ids[1:] {
		if err := releaseLeaseLocked(s, extraID); err != nil && !errors.Is(err, ErrLeaseNotFound) {
			errs = append(errs, err)
		}
	}
	return surviving.id, errors.Join(errs...)
}

func createStoreLease(s *RetainedObjectStore, kind LeaseKind, holder string, oids []string) (string, error) {
	if strings.TrimSpace(holder) == "" {
		return "", fmt.Errorf("privategit: lease holder is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	oidSet, packSet := resolveLeaseTargetsLocked(s, oids)
	return createStoreLeaseLocked(s, kind, holder, oidSet, packSet)
}

func createStoreLeaseLocked(s *RetainedObjectStore, kind LeaseKind, holder string, oidSet, packSet map[string]struct{}) (string, error) {
	for {
		s.nextLease++
		id := fmt.Sprintf("lease-%s-%06d", kind, s.nextLease)
		rec := &leaseRecord{
			id:     id,
			kind:   kind,
			holder: holder,
			oids:   oidSet,
			packs:  packSet,
		}
		err := createStoreLeaseRecordExclusiveLocked(s, rec)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		s.leases[id] = rec
		delete(s.releasedLeases, id)
		return id, nil
	}
}

// ReleaseLease releases an active retention lease so unreferenced objects may be collected.
func (s *RetainedObjectStore) ReleaseLease(leaseID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return releaseLeaseLocked(s, leaseID)
}

// ReleaseStackedChildLease releases every stacked-child retention lease held by childViewID over parentCheckpointID.
func (s *RetainedObjectStore) ReleaseStackedChildLease(childViewID, parentCheckpointID string) error {
	childViewID = strings.TrimSpace(childViewID)
	parentCheckpointID = strings.TrimSpace(parentCheckpointID)
	if childViewID == "" || parentCheckpointID == "" {
		return nil
	}
	return releaseLeasesByHolder(s, LeaseStackedChild, childViewID+":"+parentCheckpointID)
}

func releaseLeasesByHolder(s *RetainedObjectStore, kind LeaseKind, holder string) error {
	holder = strings.TrimSpace(holder)
	if holder == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := loadPersistedLeasesStrictLocked(s, nil); err != nil {
		return err
	}
	var ids []string
	for id, rec := range s.leases {
		if rec != nil && rec.kind == kind && rec.holder == holder {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	var errs []error
	for _, id := range ids {
		if err := releaseLeaseLocked(s, id); err != nil && !errors.Is(err, ErrLeaseNotFound) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func releaseLeaseLocked(s *RetainedObjectStore, leaseID string) error {
	if _, ok := parseValidLeaseID(leaseID, ""); !ok {
		return fmt.Errorf("%w: unknown or already released lease %q", ErrLeaseNotFound, leaseID)
	}
	_, inMem := s.leases[leaseID]
	if _, wasReleased := s.releasedLeases[leaseID]; wasReleased && !inMem {
		return fmt.Errorf("%w: unknown or already released lease %q", ErrLeaseNotFound, leaseID)
	}
	removeFn := s.removeLeaseRecordFn
	if removeFn == nil {
		removeFn = os.Remove
	}
	diskErr := removeFn(storeLeaseRecordPath(s, leaseID))
	if diskErr != nil {
		if !errors.Is(diskErr, fs.ErrNotExist) {
			return fmt.Errorf("privategit: remove persisted lease %q: %w", leaseID, diskErr)
		}
		if !inMem {
			return fmt.Errorf("%w: unknown or already released lease %q", ErrLeaseNotFound, leaseID)
		}
	}
	delete(s.leases, leaseID)
	s.releasedLeases[leaseID] = struct{}{}
	return nil
}

func storeLeaseRecordPath(s *RetainedObjectStore, leaseID string) string {
	return filepath.Join(s.rootDir, "leases", filepath.Base(leaseID)+".json")
}

func isValidLeaseKind(kind LeaseKind) bool {
	switch kind {
	case LeaseView, LeaseCheckpoint, LeaseStackedChild:
		return true
	default:
		return false
	}
}

func parseValidLeaseID(id string, expectedKind LeaseKind) (uint64, bool) {
	if id == "" || filepath.Base(id) != id || strings.ContainsAny(id, `/\`) {
		return 0, false
	}
	for _, kind := range []LeaseKind{LeaseView, LeaseCheckpoint, LeaseStackedChild} {
		if expectedKind != "" && kind != expectedKind {
			continue
		}
		prefix := "lease-" + string(kind) + "-"
		if !strings.HasPrefix(id, prefix) {
			continue
		}
		seqStr := strings.TrimPrefix(id, prefix)
		if len(seqStr) < 6 {
			return 0, false
		}
		for i := 0; i < len(seqStr); i++ {
			if seqStr[i] < '0' || seqStr[i] > '9' {
				return 0, false
			}
		}
		seq, err := strconv.ParseUint(seqStr, 10, 64)
		if err != nil || seq == 0 {
			return 0, false
		}
		return seq, true
	}
	return 0, false
}

func isValidPackBaseName(name string) bool {
	if !strings.HasPrefix(name, "pack-") || filepath.Base(name) != name || strings.ContainsAny(name, `/\`) {
		return false
	}
	hexPart := strings.TrimPrefix(name, "pack-")
	return (len(hexPart) == 40 || len(hexPart) == 64) && isHexString(hexPart) && hexPart == strings.ToLower(hexPart)
}

func decodeAndValidatePersistedLeaseFile(path, expectedID string) (*leaseRecord, uint64, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: lstat lease record %s: %w", ErrCorruptObjectStore, path, err)
	}
	// A record names every object it retains, so the repository alone decides its size.
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return nil, 0, fmt.Errorf("%w: invalid lease record mode or size for %s", ErrCorruptObjectStore, path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: read lease record %s: %w", ErrCorruptObjectStore, path, err)
	}
	var p persistedLeaseRecord
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, 0, fmt.Errorf("%w: decode lease record %s: %w", ErrCorruptObjectStore, path, err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, 0, fmt.Errorf("%w: trailing data in lease record %s", ErrCorruptObjectStore, path)
	}
	if p.FormatVersion != 1 {
		return nil, 0, fmt.Errorf("%w: unsupported lease format_version %d in %s", ErrCorruptObjectStore, p.FormatVersion, path)
	}
	if !isValidLeaseKind(p.Kind) {
		return nil, 0, fmt.Errorf("%w: invalid lease kind %q in %s", ErrCorruptObjectStore, p.Kind, path)
	}
	seq, ok := parseValidLeaseID(p.ID, p.Kind)
	if !ok || (expectedID != "" && p.ID != expectedID) {
		return nil, 0, fmt.Errorf("%w: invalid lease id %q in %s", ErrCorruptObjectStore, p.ID, path)
	}
	if strings.TrimSpace(p.Holder) == "" {
		return nil, 0, fmt.Errorf("%w: empty lease holder in %s", ErrCorruptObjectStore, path)
	}
	oidSet := make(map[string]struct{}, len(p.OIDs))
	for _, oid := range p.OIDs {
		if len(oid) != 40 || !isHexString(oid) || oid != strings.ToLower(oid) {
			return nil, 0, fmt.Errorf("%w: invalid lease oid %q in %s", ErrCorruptObjectStore, oid, path)
		}
		oidSet[oid] = struct{}{}
	}
	packSet := make(map[string]struct{}, len(p.Packs))
	for _, pk := range p.Packs {
		if !isValidPackBaseName(pk) {
			return nil, 0, fmt.Errorf("%w: invalid lease pack %q in %s", ErrCorruptObjectStore, pk, path)
		}
		packSet[pk] = struct{}{}
	}
	return &leaseRecord{
		id:     p.ID,
		kind:   p.Kind,
		holder: p.Holder,
		oids:   oidSet,
		packs:  packSet,
	}, seq, nil
}

func bindLeaseRecordPacksToStockLocked(s *RetainedObjectStore, rec *leaseRecord) {
	if s == nil || rec == nil {
		return
	}
	for oid := range rec.oids {
		for packName, members := range s.stock.packOIDs {
			if _, ok := members[oid]; ok {
				rec.packs[packName] = struct{}{}
			}
		}
		for packName, comp := range s.stock.compactPacks {
			if comp.containsHex(oid) {
				rec.packs[packName] = struct{}{}
			}
		}
	}
}

type unreadableLeaseEntry struct {
	path string
	err  error
}

// loadPersistedLeasesLocked loads valid persisted leases from disk into s.leases,
// advances s.nextLease past every recognized lease sequence number, and returns
// any unreadable directory or entry problems it encountered.
func loadPersistedLeasesLocked(s *RetainedObjectStore, checkCancel func() error) ([]unreadableLeaseEntry, error) {
	if s == nil || s.rootDir == "" {
		return nil, nil
	}
	leasesDir := filepath.Join(s.rootDir, "leases")
	entries, err := os.ReadDir(leasesDir)
	if err != nil {
		return []unreadableLeaseEntry{{
			path: leasesDir,
			err:  fmt.Errorf("%w: read store leases dir %s: %w", ErrCorruptObjectStore, leasesDir, err),
		}}, nil
	}
	var problems []unreadableLeaseEntry
	for _, entry := range entries {
		if checkCancel != nil {
			if err := checkCancel(); err != nil {
				return nil, err
			}
		}
		name := entry.Name()
		if fseffect.IsStaging(leasesDir, name) {
			continue
		}
		entryPath := filepath.Join(leasesDir, name)
		if entry.IsDir() || !strings.HasSuffix(name, ".json") {
			problems = append(problems, unreadableLeaseEntry{
				path: entryPath,
				err:  fmt.Errorf("%w: invalid entry %q in store leases dir %s", ErrCorruptObjectStore, name, leasesDir),
			})
			continue
		}
		leaseID := strings.TrimSuffix(name, ".json")
		if seq, ok := parseValidLeaseID(leaseID, ""); ok && seq > s.nextLease {
			s.nextLease = seq
		}
		rec, seq, err := decodeAndValidatePersistedLeaseFile(entryPath, leaseID)
		if err != nil {
			problems = append(problems, unreadableLeaseEntry{path: entryPath, err: err})
			continue
		}
		if seq > s.nextLease {
			s.nextLease = seq
		}
		if _, released := s.releasedLeases[leaseID]; released {
			continue
		}
		bindLeaseRecordPacksToStockLocked(s, rec)
		s.leases[leaseID] = rec
	}
	return problems, nil
}

func loadPersistedLeasesStrictLocked(s *RetainedObjectStore, checkCancel func() error) error {
	problems, err := loadPersistedLeasesLocked(s, checkCancel)
	if err != nil {
		return err
	}
	if len(problems) > 0 {
		return problems[0].err
	}
	return nil
}

func marshalStoreLeaseRecord(rec *leaseRecord) ([]byte, error) {
	oids := make([]string, 0, len(rec.oids))
	for oid := range rec.oids {
		oids = append(oids, oid)
	}
	sort.Strings(oids)
	packs := make([]string, 0, len(rec.packs))
	for p := range rec.packs {
		packs = append(packs, p)
	}
	sort.Strings(packs)
	return json.Marshal(persistedLeaseRecord{
		FormatVersion: 1,
		ID:            rec.id,
		Kind:          rec.kind,
		Holder:        rec.holder,
		OIDs:          oids,
		Packs:         packs,
	})
}

// sweepAbandonedLeaseStagingAtStartup removes leftover fseffect staging temp
// files from an interrupted lease write in a prior process so strict GC and
// orphan reconciliation are not blocked after a crash.
func sweepAbandonedLeaseStagingAtStartup(ctx context.Context, s *RetainedObjectStore) {
	if s == nil || s.rootDir == "" {
		return
	}
	leasesDir := filepath.Join(s.rootDir, "leases")
	entries, err := os.ReadDir(leasesDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		name := entry.Name()
		if entry.IsDir() || fseffect.IsStaging(leasesDir, name) || fseffect.StagingTarget(name) == "" {
			continue
		}
		entryPath := filepath.Join(leasesDir, name)
		if rmErr := os.Remove(entryPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			slog.WarnContext(ctx, "privategit: failed to remove abandoned lease staging file at startup", "path", entryPath, "err", rmErr)
		}
	}
}

func createStoreLeaseRecordExclusiveLocked(s *RetainedObjectStore, rec *leaseRecord) error {
	if s == nil || rec == nil {
		return nil
	}
	if s.rootDir == "" {
		if _, exists := s.leases[rec.id]; exists {
			return os.ErrExist
		}
		return nil
	}
	payload, err := marshalStoreLeaseRecord(rec)
	if err != nil {
		return err
	}
	_, err = fseffect.CreateExclusive(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(storeLeaseRecordPath(s, rec.id)),
		Source:   bytes.NewReader(payload),
		Mode:     0o600,
		DirMode:  0o755,
	})
	return err
}

func persistStoreLeaseRecordLocked(s *RetainedObjectStore, rec *leaseRecord) error {
	if s == nil || s.rootDir == "" || rec == nil {
		return nil
	}
	payload, err := marshalStoreLeaseRecord(rec)
	if err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(storeLeaseRecordPath(s, rec.id)),
		Source:   bytes.NewReader(payload),
		Mode:     0o600,
		DirMode:  0o755,
	})
	return err
}

func reacquirePersistedStoreLease(s *RetainedObjectStore, holder, leaseID string) error {
	if s == nil || s.rootDir == "" || strings.TrimSpace(leaseID) == "" {
		return fmt.Errorf("privategit: lease id is required")
	}
	if _, ok := parseValidLeaseID(leaseID, ""); !ok {
		return fmt.Errorf("privategit: invalid lease id %q", leaseID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, released := s.releasedLeases[leaseID]; released {
		return fmt.Errorf("privategit: lease %q was released", leaseID)
	}
	rec, seq, err := decodeAndValidatePersistedLeaseFile(storeLeaseRecordPath(s, leaseID), leaseID)
	if err != nil {
		return err
	}
	if holder != "" && rec.holder != holder {
		return fmt.Errorf("privategit: lease %q holder mismatch (%q != %q)", leaseID, rec.holder, holder)
	}
	if seq > s.nextLease {
		s.nextLease = seq
	}
	bindLeaseRecordPacksToStockLocked(s, rec)
	s.leases[leaseID] = rec
	return nil
}

// ActiveLeases returns the count of currently active retention leases.
func (s *RetainedObjectStore) ActiveLeases() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.leases)
}

func storeLeaseBoundAndIntactOnDisk(s *RetainedObjectStore, holder, leaseID string) bool {
	if s == nil || s.objectsDir == "" || strings.TrimSpace(leaseID) == "" {
		return false
	}
	if _, err := os.Stat(s.objectsDir); err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.leases[leaseID]
	if !ok || l == nil {
		return false
	}
	if holder != "" && l.holder != holder {
		return false
	}
	if len(l.oids) == 0 && len(l.packs) == 0 {
		return false
	}
	for p := range l.packs {
		if _, err := os.Stat(filepath.Join(s.objectsDir, "pack", p+".pack")); err != nil {
			return false
		}
		if _, err := os.Stat(filepath.Join(s.objectsDir, "pack", p+".idx")); err != nil {
			return false
		}
	}
	for oid := range l.oids {
		if !storeHasObjectLockedOnDisk(s, oid) {
			return false
		}
	}
	return true
}

func storeHasObjectOnDisk(s *RetainedObjectStore, oid string) bool {
	if s == nil || s.objectsDir == "" || len(oid) != 40 || !isHexString(oid) {
		return false
	}
	if _, err := os.Stat(s.objectsDir); err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return storeHasObjectLockedOnDisk(s, oid)
}

func storeHasObjectLockedOnDisk(s *RetainedObjectStore, oid string) bool {
	if len(oid) != 40 || !isHexString(oid) {
		return false
	}
	if _, err := os.Stat(filepath.Join(s.objectsDir, oid[:2], oid[2:])); err == nil {
		return true
	}
	for base, members := range s.stock.packOIDs {
		if _, ok := members[oid]; ok {
			if _, err := os.Stat(filepath.Join(s.objectsDir, "pack", base+".pack")); err == nil {
				if _, err := os.Stat(filepath.Join(s.objectsDir, "pack", base+".idx")); err == nil {
					return true
				}
			}
		}
	}
	for base, comp := range s.stock.compactPacks {
		if comp.containsHex(oid) {
			if _, err := os.Stat(filepath.Join(s.objectsDir, "pack", base+".pack")); err == nil {
				if _, err := os.Stat(filepath.Join(s.objectsDir, "pack", base+".idx")); err == nil {
					return true
				}
			}
		}
	}
	return false
}
