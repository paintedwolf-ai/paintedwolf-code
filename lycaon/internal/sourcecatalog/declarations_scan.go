package sourcecatalog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/workcount"
)

// maxDeclarationFileBytes bounds single-file reads during declaration scanning.
const maxDeclarationFileBytes int64 = 4 << 20

type declDiscoveredFile struct {
	path        string
	revisionKey string
	// catalogMetaOnly is true when discovered from IndexReader (size:mtime:mode)
	// rather than live os.Lstat (size:mtime:ctime:mode).
	catalogMetaOnly bool
	size            int64
}

// FileRevisionKey returns the canonical revision key (size:mtime:ctime:mode)
// for a live os.FileInfo so callers can verify cached declaration freshness.
func FileRevisionKey(info os.FileInfo) string {
	return makeDeclRevisionKeyFromInfo(info)
}

func makeDeclRevisionKeyFromInfo(info os.FileInfo) string {
	stamp := directoryStampOf(info)
	return fmt.Sprintf("%d:%d:%d:%x", info.Size(), stamp.Modified, stamp.Changed, uint32(info.Mode()))
}

func makeDeclCatalogMetaPrefix(size int64, modTime time.Time, mode uint32) string {
	return fmt.Sprintf("%d:%d:", size, modTime.UnixNano())
}

// declRevisionMatches compares a stored revision_key (size:mtime:ctime:mode)
// against a discovered file's revisionKey.
func declRevisionMatches(stored string, f declDiscoveredFile) bool {
	if !f.catalogMetaOnly {
		return stored == f.revisionKey
	}
	// Catalog entries carry (size, mtime) without ctime; stored keys are size:mtime:ctime:mode.
	return strings.HasPrefix(stored, f.revisionKey)
}

func (c *TreeStores) isRootFenced(projectID, rootPath string) bool {
	if c == nil {
		return false
	}
	c.fencedMu.Lock()
	fenced := c.fenced[rootBinding{projectID, filepath.Clean(rootPath)}] > 0
	c.fencedMu.Unlock()
	return fenced
}

// WarmDeclarations starts or coalesces a lazy background declaration scan for
// the given root. It returns immediately and never blocks the caller.
func (c *TreeStores) WarmDeclarations(ctx context.Context, projectID string, root Root, scope FileScope, extractor DeclarationExtractor) {
	if c == nil {
		return
	}
	if extractor == nil {
		extractor = c.defaultDeclarationExtractor()
	}
	if extractor == nil {
		return
	}
	store, err := c.declarationStoreFor(projectID, root)
	if err != nil {
		return
	}
	store.mu.Lock()
	if store.retired || store.warming {
		store.mu.Unlock()
		return
	}
	warmCtx, cancel := context.WithCancel(workcount.Detached(context.WithoutCancel(ctx)))
	done := make(chan struct{})
	store.warming = true
	store.warmCancel = cancel
	store.warmDone = done
	store.mu.Unlock()

	go func() {
		defer func() {
			store.mu.Lock()
			store.warming = false
			if store.warmCancel != nil {
				store.warmCancel()
				store.warmCancel = nil
			}
			close(done)
			store.mu.Unlock()
		}()
		runCtx := warmCtx
		if c.broker != nil {
			var release func()
			var admitErr error
			runCtx, release, admitErr = admitMetadata(warmCtx, c.broker, backgroundwork.Request{
				Key:       projectID + ":" + store.root.ID + ":declarations",
				Epoch:     repochange.CurrentEpoch(store.root.Path).Value,
				Lane:      store.root.Path,
				Priority:  backgroundwork.PriorityProactive,
				Resources: []backgroundwork.Resource{backgroundwork.ResourceMetadata},
			})
			if admitErr != nil {
				return
			}
			defer release()
		}
		_, _ = c.EnumerateDeclarations(runCtx, DeclarationQuery{
			ProjectID:      projectID,
			Root:           store.root,
			Scope:          scope,
			Extractor:      extractor,
			backgroundWarm: true,
		})
	}()
}

func checkWarmOnlyEarly(store *declarationStore, req DeclarationQuery, parserVersion string) (DeclarationResult, bool) {
	if !req.WarmOnly {
		return DeclarationResult{}, false
	}
	if store.isWarming() {
		return DeclarationResult{
			Rows:              []DeclarationRow{},
			Incomplete:        true,
			IncompleteReasons: []string{"warm_only_warming"},
			ParserVersion:     parserVersion,
		}, true
	}
	if _, statErr := os.Stat(store.file); errors.Is(statErr, os.ErrNotExist) {
		return DeclarationResult{
			Rows:              []DeclarationRow{},
			Incomplete:        true,
			IncompleteReasons: []string{"warm_only_uncovered"},
			ParserVersion:     parserVersion,
		}, true
	}
	return DeclarationResult{}, false
}

// EnumerateDeclarations returns verified source declarations for req.Root,
// driving discovery from pinned catalog coverage when clean, warming missing
// or stale files in cancellable bounded batches using root-relative held reads,
// overlaying session-scoped unsaved drafts without writing them to shared
// storage, and returning rows in canonical readtags order without interactive caps.
func (c *TreeStores) EnumerateDeclarations(ctx context.Context, req DeclarationQuery) (DeclarationResult, error) {
	if err := ctx.Err(); err != nil {
		return DeclarationResult{}, err
	}
	if c == nil {
		return DeclarationResult{}, errors.New("sourcecatalog: tree stores unavailable")
	}
	extractor := req.Extractor
	if extractor == nil {
		extractor = c.defaultDeclarationExtractor()
	}
	if extractor == nil {
		return DeclarationResult{}, errors.New("sourcecatalog: declaration extractor is required")
	}
	store, err := c.declarationStoreFor(req.ProjectID, req.Root)
	if err != nil {
		return DeclarationResult{}, err
	}
	if store.isRetired() || c.isRootFenced(req.ProjectID, store.root.Path) {
		return DeclarationResult{}, pagedview.ErrExpired
	}

	parserVersion := extractor.ParserVersion()
	if parserVersion == "" {
		parserVersion = "v1"
	}
	if res, stop := checkWarmOnlyEarly(store, req, parserVersion); stop {
		return res, nil
	}

	subtree := normalizeDir(req.SubtreePrefix)
	policy := c.policyFor(ctx, store.root.Path).forRoot(store.root)
	drafts := normalizeDraftOverlay(req.Drafts)
	draftPaths := make(map[string]struct{}, len(drafts))
	for p := range drafts {
		draftPaths[p] = struct{}{}
	}

	db, meta, releaseDB, err := store.acquireDB(ctx, parserVersion)
	if err != nil {
		return DeclarationResult{}, err
	}
	defer releaseDB()

	// Snapshot invalidation sequence WITHOUT consuming it; consumption occurs
	// only after successful publication of the affected paths/scope.
	dirty := store.snapshotDirty()

	// Check pinned catalog coverage first to avoid whole-tree rediscovery on warm lookups.
	var (
		reader       *IndexReader
		proof        ScopeCoverageProof
		catalogClean bool
	)
	if r, _, rErr := c.OpenIndex(ctx, req.ProjectID, store.root, 0); rErr == nil && r != nil {
		reader = r
		defer func() { _ = reader.Close() }()
		if p, frontier, pErr := reader.ValidateScopeCoverage(ctx, "."); pErr == nil && p.Clean() && len(frontier) == 0 {
			proof = p
			catalogClean = true
		}
	}

	// Fast Warm Path: pinned catalog proves complete, fresh, watched coverage AND
	// our persisted snapshot already verified this exact catalog generation for a
	// superset of req.Scope with no newer invalidations -> ZERO tree walks, ZERO
	// file opens, ZERO stat calls, ZERO full decl_files loads!
	reqScopeMask := declScopeMask(req.Scope)
	if catalogClean && meta.completeSnapshot &&
		meta.catalogInstance == proof.Instance &&
		meta.catalogRevision == proof.Revision &&
		(reqScopeMask&^meta.verifiedScope) == 0 &&
		!dirty.hasAnyAfter(meta.verifiedSeq) {
		return finalizeDeclarationResult(ctx, db, store, req, extractor, parserVersion, meta.revision, meta.totalFiles, subtree, policy, drafts, draftPaths, nil, nil, false, nil, 0, 0, true)
	}

	// Discover the broad authoritative file set (HumanAudience, IncludeHidden=true)
	// so narrower query scopes (e.g. AgentAudience or IncludeHidden=false) never
	// tombstone valid files in the shared store.
	var (
		broadFiles          []declDiscoveredFile
		discoveryErrors     []DeclarationFileError
		discoveryIncomplete bool
		incompleteReasons   []string
		treeWalks           int
		osRoot              *os.Root
	)

	osRoot, openRootErr := os.OpenRoot(store.root.Path)
	if openRootErr != nil {
		if errors.Is(openRootErr, os.ErrNotExist) {
			return DeclarationResult{}, pagedview.ErrExpired
		}
		return DeclarationResult{}, openRootErr
	}
	defer func() { _ = osRoot.Close() }()

	broadScope := FileScope{Audience: HumanAudience, IncludeHidden: true}
	restrictedCaller := req.Admits != nil || req.AdmitsDir != nil || req.Scope != broadScope

	if catalogClean {
		// Pinned clean catalog supplies the complete regular-file population without a tree walk.
		broadFiles, err = discoverDeclarationFilesFromIndex(ctx, reader, subtree)
		if err != nil {
			return DeclarationResult{}, err
		}
	} else {
		treeWalks = 1
		broadFiles, discoveryErrors, discoveryIncomplete, incompleteReasons, err = discoverDeclarationFilesFromRoot(ctx, osRoot, policy, subtree, req.Scope, req.Admits, req.AdmitsDir)
		if err != nil {
			return DeclarationResult{}, err
		}
	}

	broadSet := make(map[string]struct{}, len(broadFiles))
	admittedSet := make(map[string]struct{}, len(broadFiles))
	for _, f := range broadFiles {
		broadSet[f.path] = struct{}{}
		if !declarationCallerAdmitsFile(f.path, req.Scope, policy, req.Admits, req.AdmitsDir) {
			continue
		}
		admittedSet[f.path] = struct{}{}
	}

	revision, filesScanned, reused, prePublishErrors, discoveryIncomplete, incompleteReasons, err := c.reconcileDeclarationStore(
		ctx, db, store, osRoot, req, extractor, parserVersion, meta.revision,
		dirty, proof, catalogClean, restrictedCaller, subtree, policy,
		broadFiles, broadSet, admittedSet, drafts, draftPaths,
		discoveryIncomplete, incompleteReasons, treeWalks,
	)
	if err != nil {
		return DeclarationResult{
			FilesScanned:      filesScanned,
			FilesReused:       reused,
			TreeWalks:         treeWalks,
			ParserVersion:     parserVersion,
			Revision:          revision,
			Incomplete:        true,
			IncompleteReasons: incompleteReasons,
		}, err
	}

	allDiscErrors := make([]DeclarationFileError, 0, len(discoveryErrors)+len(prePublishErrors))
	allDiscErrors = append(allDiscErrors, discoveryErrors...)
	allDiscErrors = append(allDiscErrors, prePublishErrors...)
	res, err := finalizeDeclarationResult(
		ctx, db, store, req, extractor, parserVersion, revision, len(broadFiles),
		subtree, policy, drafts, draftPaths, admittedSet, allDiscErrors,
		discoveryIncomplete, incompleteReasons, filesScanned, reused, false,
	)
	res.TreeWalks = treeWalks
	return res, err
}

func (c *TreeStores) reconcileDeclarationStore(
	ctx context.Context,
	db *sql.DB,
	store *declarationStore,
	osRoot *os.Root,
	req DeclarationQuery,
	extractor DeclarationExtractor,
	parserVersion string,
	revision uint64,
	dirty dirtySnapshot,
	proof ScopeCoverageProof,
	catalogClean bool,
	restrictedCaller bool,
	subtree string,
	policy walkPolicy,
	broadFiles []declDiscoveredFile,
	broadSet map[string]struct{},
	admittedSet map[string]struct{},
	drafts map[string][]byte,
	draftPaths map[string]struct{},
	discoveryIncomplete bool,
	incompleteReasons []string,
	treeWalks int,
) (uint64, int, int, []DeclarationFileError, bool, []string, error) {
	_ = treeWalks
	existing, maxGen, err := loadDeclFiles(ctx, db)
	if err != nil {
		return revision, 0, 0, nil, discoveryIncomplete, incompleteReasons, err
	}
	store.syncGenFloor(maxGen)
	scanGen := store.nextGeneration()

	tombstones := computeDeclTombstones(osRoot, existing, broadSet, subtree, restrictedCaller, catalogClean, req, policy)
	if len(tombstones) > 0 && !req.WarmOnly {
		if store.isRetired() || c.isRootFenced(req.ProjectID, store.root.Path) {
			return revision, 0, 0, nil, discoveryIncomplete, incompleteReasons, pagedview.ErrExpired
		}
		store.writeMu.Lock()
		rev, published, tErr := applyDeclUpdates(ctx, db, parserVersion, scanGen, nil, tombstones)
		store.writeMu.Unlock()
		if tErr != nil {
			return revision, 0, 0, nil, discoveryIncomplete, incompleteReasons, tErr
		}
		revision = rev
		store.markPathsCleaned(published, dirty.seq)
		for _, p := range published {
			delete(existing, p)
		}
	}

	stale, reused := partitionStaleDeclFiles(broadFiles, admittedSet, draftPaths, existing, dirty, parserVersion)
	maxBytes := req.MaxFileBytes
	if maxBytes <= 0 {
		maxBytes = maxDeclarationFileBytes
	}

	filesScanned := 0
	var prePublishErrors []DeclarationFileError
	if req.WarmOnly {
		if len(stale) > 0 || len(tombstones) > 0 {
			discoveryIncomplete = true
			incompleteReasons = appendUniqueReason(incompleteReasons, "warm_only_uncovered")
		}
	} else if len(stale) > 0 {
		batchSize := req.MaxFilesPerBatch
		if batchSize <= 0 {
			if req.backgroundWarm {
				batchSize = 16
			} else {
				batchSize = defaultDeclBatchSize
			}
		}
		scanned, rev, pubErrs, pubReasons, scanErr := scanDeclarationBatches(
			ctx, c, store, osRoot, db, parserVersion, scanGen, dirty.seq,
			policy, req.Scope, req.Admits, req.AdmitsDir, extractor, stale, batchSize, maxBytes, req.backgroundWarm,
		)
		filesScanned = scanned
		if rev > 0 {
			revision = rev
		}
		prePublishErrors = append(prePublishErrors, pubErrs...)
		if len(prePublishErrors) > 0 {
			discoveryIncomplete = true
			for _, r := range pubReasons {
				incompleteReasons = appendUniqueReason(incompleteReasons, r)
			}
		}
		if scanErr != nil {
			return revision, filesScanned, reused, prePublishErrors, true, incompleteReasons, scanErr
		}
	}

	if catalogClean && !req.WarmOnly && !discoveryIncomplete && len(prePublishErrors) == 0 &&
		subtree == "." && len(drafts) == 0 && ((req.Admits == nil && req.AdmitsDir == nil) || len(admittedSet) == len(broadSet)) {
		store.writeMu.Lock()
		_ = recordDeclCatalogSnapshot(ctx, db, proof.Instance, proof.Revision, dirty.seq, declScopeMask(req.Scope), true)
		store.writeMu.Unlock()
	}
	return revision, filesScanned, reused, prePublishErrors, discoveryIncomplete, incompleteReasons, nil
}

func partitionStaleDeclFiles(
	broadFiles []declDiscoveredFile,
	admittedSet map[string]struct{},
	draftPaths map[string]struct{},
	existing map[string]declFileRecord,
	dirty dirtySnapshot,
	parserVersion string,
) ([]declDiscoveredFile, int) {
	var stale []declDiscoveredFile
	reused := 0
	for _, f := range broadFiles {
		if _, inCallerScope := admittedSet[f.path]; !inCallerScope {
			continue
		}
		if _, shadowed := draftPaths[f.path]; shadowed {
			continue
		}
		rec, ok := existing[f.path]
		reqSeq := dirty.requiredSeq(f.path)
		if ok &&
			rec.parserVersion == parserVersion &&
			rec.verifiedSeq >= reqSeq &&
			declRevisionMatches(rec.revisionKey, f) {
			reused++
			continue
		}
		stale = append(stale, f)
	}
	return stale, reused
}

func computeDeclTombstones(
	osRoot *os.Root,
	existing map[string]declFileRecord,
	broadSet map[string]struct{},
	subtree string,
	restrictedCaller bool,
	catalogClean bool,
	req DeclarationQuery,
	policy walkPolicy,
) []string {
	var tombstones []string
	for p := range existing {
		if !pathInSubtree(p, subtree) {
			continue
		}
		if restrictedCaller && !declarationCallerAdmitsFile(p, req.Scope, policy, req.Admits, req.AdmitsDir) {
			continue
		}
		if _, ok := broadSet[p]; ok {
			continue
		}
		if catalogClean {
			tombstones = append(tombstones, p)
			continue
		}
		if _, lstatErr := osRoot.Lstat(filepath.FromSlash(p)); errors.Is(lstatErr, os.ErrNotExist) {
			tombstones = append(tombstones, p)
		}
	}
	return tombstones
}

func finalizeDeclarationResult(
	ctx context.Context,
	db *sql.DB,
	store *declarationStore,
	req DeclarationQuery,
	extractor DeclarationExtractor,
	parserVersion string,
	revision uint64,
	metaTotalFiles int,
	subtree string,
	policy walkPolicy,
	drafts map[string][]byte,
	draftPaths map[string]struct{},
	admittedSet map[string]struct{},
	discoveryErrors []DeclarationFileError,
	discoveryIncomplete bool,
	incompleteReasons []string,
	filesScanned int,
	filesReused int,
	fastWarmPath bool,
) (DeclarationResult, error) {
	result := DeclarationResult{
		FilesScanned:      filesScanned,
		FilesReused:       filesReused,
		ParserVersion:     parserVersion,
		Revision:          revision,
		Incomplete:        discoveryIncomplete,
		IncompleteReasons: append([]string(nil), incompleteReasons...),
		Errors:            append([]DeclarationFileError(nil), discoveryErrors...),
	}
	if len(discoveryErrors) > 0 {
		result.Incomplete = true
		result.FilesErrored += len(discoveryErrors)
	}

	if fastWarmPath {
		// O(1) file count from decl_meta + partial-index scan of ONLY errored/oversized
		// files (0 rows on a healthy repository). Never loads full decl_files map!
		result.FilesReused = max(0, metaTotalFiles-len(draftPaths))
		issues, err := loadDeclFileIssues(ctx, db)
		if err != nil {
			return DeclarationResult{}, err
		}
		for _, item := range issues {
			if _, shadowed := draftPaths[item.path]; shadowed {
				continue
			}
			if !pathInSubtree(item.path, subtree) || !declarationCallerAdmitsFile(item.path, req.Scope, policy, req.Admits, req.AdmitsDir) {
				continue
			}
			switch item.state {
			case DeclarationStateError:
				result.Incomplete = true
				result.FilesErrored++
				result.IncompleteReasons = appendUniqueReason(result.IncompleteReasons, "parse_or_read_error")
				result.Errors = append(result.Errors, DeclarationFileError{Path: item.path, Error: item.errorMsg})
			case DeclarationStateOversized:
				result.Incomplete = true
				result.FilesErrored++
				result.IncompleteReasons = appendUniqueReason(result.IncompleteReasons, "file_oversized")
				result.Errors = append(result.Errors, DeclarationFileError{Path: item.path, Error: item.errorMsg})
			case DeclarationStateComplete, DeclarationStateEmpty:
			}
		}
	} else {
		existing, _, err := loadDeclFiles(ctx, db)
		if err != nil {
			return DeclarationResult{}, err
		}
		for p := range admittedSet {
			if _, shadowed := draftPaths[p]; shadowed {
				continue
			}
			rec, ok := existing[p]
			if !ok {
				result.Incomplete = true
				result.IncompleteReasons = appendUniqueReason(result.IncompleteReasons, "uncovered_file")
				continue
			}
			switch rec.state {
			case DeclarationStateError:
				result.Incomplete = true
				result.FilesErrored++
				result.IncompleteReasons = appendUniqueReason(result.IncompleteReasons, "parse_or_read_error")
				result.Errors = append(result.Errors, DeclarationFileError{Path: p, Error: rec.errorMsg})
			case DeclarationStateOversized:
				result.Incomplete = true
				result.FilesErrored++
				result.IncompleteReasons = appendUniqueReason(result.IncompleteReasons, "file_oversized")
				result.Errors = append(result.Errors, DeclarationFileError{Path: p, Error: rec.errorMsg})
			case DeclarationStateComplete, DeclarationStateEmpty:
			}
		}
	}

	if result.FilesScanned > 0 {
		declFilesScanned.Add(store.root.ID, int64(result.FilesScanned))
	}
	if result.FilesReused > 0 {
		declFilesReused.Add(store.root.ID, int64(result.FilesReused))
	}

	persistedRows, examined, err := queryPersistedDeclarations(ctx, db, req, draftPaths, subtree, policy)
	if err != nil {
		return result, err
	}
	result.RowsExamined = examined
	if examined > 0 {
		declRowsExamined.Add(store.root.ID, examined)
	}

	rows := persistedRows
	if admittedSet != nil {
		filtered := persistedRows[:0]
		for _, r := range persistedRows {
			if _, ok := admittedSet[r.Path]; !ok {
				continue
			}
			filtered = append(filtered, r)
		}
		rows = filtered
	}

	if len(drafts) > 0 {
		var draftErr error
		rows, draftErr = overlayDeclarationDrafts(ctx, rows, &result, req, extractor, subtree, policy, drafts)
		if draftErr != nil {
			return result, draftErr
		}
	}

	sortDeclarationRows(rows)
	if req.Limit > 0 && len(rows) > req.Limit {
		rows = rows[:req.Limit]
		result.Limited = true
	}
	if rows == nil {
		rows = []DeclarationRow{}
	}
	result.Rows = rows
	return result, nil
}

func overlayDeclarationDrafts(
	ctx context.Context,
	rows []DeclarationRow,
	result *DeclarationResult,
	req DeclarationQuery,
	extractor DeclarationExtractor,
	subtree string,
	policy walkPolicy,
	drafts map[string][]byte,
) ([]DeclarationRow, error) {
	draftKeys := make([]string, 0, len(drafts))
	for p := range drafts {
		draftKeys = append(draftKeys, p)
	}
	sort.Strings(draftKeys)
	for _, relPath := range draftKeys {
		if err := ctx.Err(); err != nil {
			return rows, err
		}
		if !pathInSubtree(relPath, subtree) {
			continue
		}
		if !declarationCallerAdmitsFile(relPath, req.Scope, policy, req.Admits, req.AdmitsDir) {
			continue
		}
		ext := extractor.ExtractDeclarations(ctx, relPath, drafts[relPath])
		if err := ctx.Err(); err != nil {
			return rows, err
		}
		if ext.Err != nil || ext.Partial {
			msg := "partial or failed parse"
			if ext.Err != nil {
				msg = ext.Err.Error()
			}
			result.Incomplete = true
			result.FilesErrored++
			result.IncompleteReasons = appendUniqueReason(result.IncompleteReasons, "draft_parse_error")
			result.Errors = append(result.Errors, DeclarationFileError{
				Path:  relPath,
				Error: msg,
			})
			continue
		}
		for i, d := range ext.Declarations {
			if d.Name == "" || d.Line < 1 || d.Kind == "heading" {
				continue
			}
			ord := d.Ordinal
			if ord == 0 {
				ord = i
			}
			row := DeclarationRow{
				Name:        d.Name,
				FoldKey:     strings.ToLower(d.Name),
				Kind:        d.Kind,
				Path:        relPath,
				Line:        d.Line,
				Ordinal:     ord,
				RevisionKey: "draft",
				FromDraft:   true,
			}
			if declarationMatchesFilter(row, req) {
				if req.RowBudget != nil {
					if err := req.RowBudget(DeclarationRowBytes(row)); err != nil {
						return nil, err
					}
				}
				rows = append(rows, row)
			}
		}
	}
	return rows, nil
}

// scanDeclarationBatches scans stale files in bounded batches using root-relative
// held reads, enforcing the read-time byte ceiling, pre-publish identity/revision/authority
// rechecks, and monotonic write_gen commits so completed per-file work survives cancellation.
func scanDeclarationBatches(
	ctx context.Context,
	trees *TreeStores,
	store *declarationStore,
	osRoot *os.Root,
	db *sql.DB,
	parserVersion string,
	scanGen uint64,
	verifiedSeq uint64,
	policy walkPolicy,
	scope FileScope,
	admits func(string) bool,
	admitsDir func(string) bool,
	extractor DeclarationExtractor,
	stale []declDiscoveredFile,
	batchSize int,
	maxBytes int64,
	backgroundWarm bool,
) (int, uint64, []DeclarationFileError, []string, error) {
	scanned := 0
	var lastRev uint64
	var pubErrors []DeclarationFileError
	var pubReasons []string

	for start := 0; start < len(stale); start += batchSize {
		if err := ctx.Err(); err != nil {
			return scanned, lastRev, pubErrors, pubReasons, err
		}
		end := min(start+batchSize, len(stale))
		chunk := stale[start:end]

		chunkPaths := make([]string, len(chunk))
		for i, f := range chunk {
			chunkPaths[i] = f.path
		}
		currentFiles, err := loadDeclFilesForPaths(ctx, db, chunkPaths)
		if err != nil {
			return scanned, lastRev, pubErrors, pubReasons, err
		}

		updates := make([]declFileUpdate, 0, len(chunk))
		var cancelErr error
		for _, f := range chunk {
			if err := ctx.Err(); err != nil {
				cancelErr = err
				break
			}
			if rec, ok := currentFiles[f.path]; ok &&
				rec.parserVersion == parserVersion &&
				rec.verifiedSeq >= verifiedSeq &&
				declRevisionMatches(rec.revisionKey, f) {
				continue
			}
			u := scanOneDeclarationFile(ctx, osRoot, f, extractor, verifiedSeq, scanGen, maxBytes)
			if err := ctx.Err(); err != nil {
				cancelErr = err
				break
			}
			updates = append(updates, u)
			scanned++
		}

		if len(updates) > 0 {
			if hook := store.beforePublish; hook != nil {
				paths := make([]string, len(updates))
				for i, u := range updates {
					paths[i] = u.path
				}
				hook(paths)
			}

			// Pre-publish retirement/detach check.
			if store.isRetired() || trees.isRootFenced(store.projectID, store.root.Path) {
				return scanned, lastRev, pubErrors, pubReasons, pagedview.ErrExpired
			}

			// Pre-publish identity, revision, and authority recheck for each completed file.
			verified := make([]declFileUpdate, 0, len(updates))
			for _, u := range updates {
				if u.openedInfo != nil && (u.state == DeclarationStateComplete || u.state == DeclarationStateEmpty) {
					if reason, recheckErr := recheckBeforePublish(osRoot, u, policy, scope, admits, admitsDir); recheckErr != nil {
						pubErrors = append(pubErrors, DeclarationFileError{Path: u.path, Error: recheckErr.Error()})
						pubReasons = appendUniqueReason(pubReasons, reason)
						continue
					}
				}
				verified = append(verified, u)
			}

			if len(verified) > 0 {
				commitCtx := context.WithoutCancel(ctx)
				store.writeMu.Lock()
				if store.isRetired() || trees.isRootFenced(store.projectID, store.root.Path) {
					store.writeMu.Unlock()
					return scanned, lastRev, pubErrors, pubReasons, pagedview.ErrExpired
				}
				rev, published, commitErr := applyDeclUpdates(commitCtx, db, parserVersion, scanGen, verified, nil)
				store.writeMu.Unlock()
				if commitErr != nil {
					return scanned, lastRev, pubErrors, pubReasons, commitErr
				}
				lastRev = rev
				store.markPathsCleaned(published, verifiedSeq)
			}
		}
		if cancelErr != nil {
			return scanned, lastRev, pubErrors, pubReasons, cancelErr
		}
		if backgroundWarm && end < len(stale) {
			timer := time.NewTimer(2 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return scanned, lastRev, pubErrors, pubReasons, ctx.Err()
			case <-timer.C:
			}
		}
	}
	return scanned, lastRev, pubErrors, pubReasons, nil
}

// recheckBeforePublish validates that the file still has the exact same
// filesystem identity (no symlink replacement), unchanged revision (size, mtime,
// ctime), and remains readable and admitted right before SQLite publication.
func recheckBeforePublish(osRoot *os.Root, u declFileUpdate, policy walkPolicy, scope FileScope, admits func(string) bool, admitsDir func(string) bool) (string, error) {
	if !declarationCallerAdmitsFile(u.path, scope, policy, admits, admitsDir) {
		return "authority_revoked", errors.New("path no longer admitted before publication")
	}
	fsPath := filepath.FromSlash(u.path)
	lstatInfo, err := osRoot.Lstat(fsPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return "permission_denied", err
		}
		return "concurrent_modification", err
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return "symlink_or_nonregular", fmt.Errorf("file replaced by symlink or non-regular entry before publication: %s", u.path)
	}
	if !os.SameFile(u.openedInfo, lstatInfo) {
		return "concurrent_modification", fmt.Errorf("file identity changed before publication: %s", u.path)
	}
	// Re-open briefly to verify read permission has not been revoked before
	// checking ctime/mtime (chmod advances ctime as well as revoking access).
	f, err := osRoot.Open(fsPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return "permission_denied", err
		}
		return "concurrent_modification", err
	}
	fInfo, statErr := f.Stat()
	_ = f.Close()
	if statErr != nil {
		return "concurrent_modification", statErr
	}
	if !os.SameFile(u.openedInfo, fInfo) {
		return "concurrent_modification", fmt.Errorf("opened identity changed before publication: %s", u.path)
	}
	if lstatInfo.Size() != u.readBytes || directoryStampOf(lstatInfo) != directoryStampOf(u.openedInfo) {
		return "concurrent_modification", fmt.Errorf("file modified before publication: %s", u.path)
	}
	return "", nil
}

// scanOneDeclarationFile performs a root-relative held read bounded by maxBytes,
// verifying non-symlink regular file identity and never certifying oversized or
// errored files as empty/complete.
func scanOneDeclarationFile(
	ctx context.Context,
	osRoot *os.Root,
	f declDiscoveredFile,
	extractor DeclarationExtractor,
	verifiedSeq uint64,
	writeGen uint64,
	maxBytes int64,
) declFileUpdate {
	fsPath := filepath.FromSlash(f.path)
	lstatInfo, err := osRoot.Lstat(fsPath)
	if err != nil {
		return declFileUpdate{
			path:        f.path,
			revisionKey: f.revisionKey,
			state:       DeclarationStateError,
			errorMsg:    err.Error(),
			verifiedSeq: verifiedSeq,
			writeGen:    writeGen,
		}
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return declFileUpdate{
			path:        f.path,
			revisionKey: makeDeclRevisionKeyFromInfo(lstatInfo),
			state:       DeclarationStateError,
			errorMsg:    "symlink or non-regular file refused",
			verifiedSeq: verifiedSeq,
			writeGen:    writeGen,
		}
	}
	file, err := osRoot.Open(fsPath)
	if err != nil {
		return declFileUpdate{
			path:        f.path,
			revisionKey: makeDeclRevisionKeyFromInfo(lstatInfo),
			state:       DeclarationStateError,
			errorMsg:    err.Error(),
			verifiedSeq: verifiedSeq,
			writeGen:    writeGen,
		}
	}
	defer func() { _ = file.Close() }()

	openedInfo, err := file.Stat()
	if err != nil {
		return declFileUpdate{
			path:        f.path,
			revisionKey: makeDeclRevisionKeyFromInfo(lstatInfo),
			state:       DeclarationStateError,
			errorMsg:    err.Error(),
			verifiedSeq: verifiedSeq,
			writeGen:    writeGen,
		}
	}
	revKey := makeDeclRevisionKeyFromInfo(openedInfo)
	if !openedInfo.Mode().IsRegular() || !os.SameFile(lstatInfo, openedInfo) {
		return declFileUpdate{
			path:        f.path,
			revisionKey: revKey,
			state:       DeclarationStateError,
			errorMsg:    "file identity changed during open",
			verifiedSeq: verifiedSeq,
			writeGen:    writeGen,
		}
	}

	// Enforce read-time byte ceiling strictly on actual bytes read (guards against
	// files growing after stat).
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return declFileUpdate{
			path:        f.path,
			revisionKey: revKey,
			state:       DeclarationStateError,
			errorMsg:    err.Error(),
			verifiedSeq: verifiedSeq,
			writeGen:    writeGen,
		}
	}
	if int64(len(data)) > maxBytes {
		return declFileUpdate{
			path:        f.path,
			revisionKey: revKey,
			state:       DeclarationStateOversized,
			errorMsg:    fmt.Sprintf("file exceeds declaration byte ceiling (%d bytes)", maxBytes),
			verifiedSeq: verifiedSeq,
			writeGen:    writeGen,
		}
	}

	sum := sha256.Sum256(data)
	contentSHA := hex.EncodeToString(sum[:])

	ext := extractor.ExtractDeclarations(ctx, f.path, data)
	if ctx.Err() != nil {
		return declFileUpdate{}
	}
	if ext.Err != nil || ext.Partial {
		msg := "partial or failed parse"
		if ext.Err != nil {
			msg = ext.Err.Error()
		}
		return declFileUpdate{
			path:          f.path,
			revisionKey:   revKey,
			contentSHA256: contentSHA,
			state:         DeclarationStateError,
			errorMsg:      msg,
			verifiedSeq:   verifiedSeq,
			writeGen:      writeGen,
		}
	}
	if !ext.Supported || len(ext.Declarations) == 0 {
		return declFileUpdate{
			path:          f.path,
			revisionKey:   revKey,
			contentSHA256: contentSHA,
			state:         DeclarationStateEmpty,
			verifiedSeq:   verifiedSeq,
			writeGen:      writeGen,
			openedInfo:    openedInfo,
			readBytes:     int64(len(data)),
		}
	}
	rows := buildExtractedDeclRows(f.path, revKey, ext.Declarations)
	if len(rows) == 0 {
		return declFileUpdate{
			path:          f.path,
			revisionKey:   revKey,
			contentSHA256: contentSHA,
			state:         DeclarationStateEmpty,
			verifiedSeq:   verifiedSeq,
			writeGen:      writeGen,
			openedInfo:    openedInfo,
			readBytes:     int64(len(data)),
		}
	}
	return declFileUpdate{
		path:          f.path,
		revisionKey:   revKey,
		contentSHA256: contentSHA,
		state:         DeclarationStateComplete,
		verifiedSeq:   verifiedSeq,
		writeGen:      writeGen,
		rows:          rows,
		openedInfo:    openedInfo,
		readBytes:     int64(len(data)),
	}
}

func buildExtractedDeclRows(relPath, revKey string, decls []ExtractedDeclaration) []DeclarationRow {
	rows := make([]DeclarationRow, 0, len(decls))
	for i, d := range decls {
		if d.Name == "" || d.Line < 1 || d.Kind == "heading" {
			continue
		}
		ord := d.Ordinal
		if ord == 0 {
			ord = i
		}
		rows = append(rows, DeclarationRow{
			Name:        d.Name,
			FoldKey:     strings.ToLower(d.Name),
			Kind:        d.Kind,
			Path:        relPath,
			Line:        d.Line,
			Ordinal:     ord,
			RevisionKey: revKey,
		})
	}
	return rows
}

// discoverDeclarationFilesFromIndex pages the pinned clean catalog index for
// the broadest regular-file population without touching the filesystem.
func discoverDeclarationFilesFromIndex(ctx context.Context, reader *IndexReader, subtree string) ([]declDiscoveredFile, error) {
	broadScope := FileScope{Audience: HumanAudience, IncludeHidden: true}
	var out []declDiscoveredFile
	after := ""
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries, err := reader.FilePage(ctx, broadScope, after, TreeFilePageLimit)
		if err != nil {
			return nil, err
		}
		if len(entries) == 0 {
			break
		}
		for _, e := range entries {
			after = e.Path
			if e.IsDir || e.IsSymlink {
				continue
			}
			if !pathInSubtree(e.Path, subtree) {
				continue
			}
			out = append(out, declDiscoveredFile{
				path:            e.Path,
				revisionKey:     makeDeclCatalogMetaPrefix(e.Size, e.Modified, e.Mode),
				catalogMetaOnly: true,
				size:            e.Size,
			})
		}
		if len(entries) < TreeFilePageLimit {
			break
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out, nil
}

// discoverDeclarationFilesFromRoot walks the held os.Root within the caller's
// admitted scope, ancestor, and file filters, skipping denied directories and
// files before Lstat/Open while preserving admitted directory/stat/permission
// errors in coverage rather than dropping them.
func discoverDeclarationFilesFromRoot(
	ctx context.Context,
	osRoot *os.Root,
	policy walkPolicy,
	subtree string,
	scope FileScope,
	admits func(string) bool,
	admitsDir func(string) bool,
) ([]declDiscoveredFile, []DeclarationFileError, bool, []string, error) {
	startRel := "."
	if subtree != "" && subtree != "." {
		startRel = subtree
		if !declarationCallerAdmitsDir(startRel, scope, policy, admitsDir) &&
			!declarationCallerAdmitsFile(startRel, scope, policy, admits, admitsDir) {
			return nil, nil, false, nil, nil
		}
	}
	info, err := osRoot.Lstat(filepath.FromSlash(startRel))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, false, nil, nil
		}
		reason := "discovery_error"
		if errors.Is(err, os.ErrPermission) {
			reason = "permission_denied"
		}
		return nil, []DeclarationFileError{{Path: startRel, Error: err.Error()}}, true, []string{reason}, nil
	}
	if !info.IsDir() {
		if info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
			rel := normalizeDeclRelPath(startRel)
			if rel != "" && declarationCallerAdmitsFile(rel, scope, policy, admits, admitsDir) {
				return []declDiscoveredFile{{
					path:        rel,
					revisionKey: makeDeclRevisionKeyFromInfo(info),
					size:        info.Size(),
				}}, nil, false, nil, nil
			}
		}
		return nil, nil, false, nil, nil
	}
	if startRel != "." && !declarationCallerAdmitsDir(startRel, scope, policy, admitsDir) {
		return nil, nil, false, nil, nil
	}

	var (
		out        []declDiscoveredFile
		discErrors []DeclarationFileError
		incomplete bool
		reasons    []string
		stack      = []string{startRel}
	)
	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, false, nil, err
		}
		dirRel := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		dirFile, openErr := osRoot.Open(filepath.FromSlash(dirRel))
		if openErr != nil {
			incomplete = true
			reason := "discovery_error"
			if errors.Is(openErr, os.ErrPermission) {
				reason = "permission_denied"
			}
			reasons = appendUniqueReason(reasons, reason)
			discErrors = append(discErrors, DeclarationFileError{Path: dirRel, Error: openErr.Error()})
			continue
		}
		entries, readErr := dirFile.ReadDir(-1)
		_ = dirFile.Close()
		if readErr != nil {
			incomplete = true
			reason := "discovery_error"
			if errors.Is(readErr, os.ErrPermission) {
				reason = "permission_denied"
			}
			reasons = appendUniqueReason(reasons, reason)
			discErrors = append(discErrors, DeclarationFileError{Path: dirRel, Error: readErr.Error()})
			continue
		}

		for _, d := range entries {
			if err := ctx.Err(); err != nil {
				return nil, nil, false, nil, err
			}
			name := d.Name()
			childRel := name
			if dirRel != "." {
				childRel = path.Join(dirRel, name)
			}
			// Never follow symlinks in the shared declaration inventory.
			if d.Type()&os.ModeSymlink != 0 {
				continue
			}
			if d.IsDir() {
				if !declarationCallerAdmitsDir(childRel, scope, policy, admitsDir) {
					continue
				}
				stack = append(stack, childRel)
				continue
			}
			if !declarationCallerAdmitsFile(childRel, scope, policy, admits, admitsDir) {
				continue
			}
			fi, infoErr := osRoot.Lstat(filepath.FromSlash(childRel))
			if infoErr != nil {
				if errors.Is(infoErr, os.ErrNotExist) {
					continue
				}
				incomplete = true
				reason := "discovery_error"
				if errors.Is(infoErr, os.ErrPermission) {
					reason = "permission_denied"
				}
				reasons = appendUniqueReason(reasons, reason)
				discErrors = append(discErrors, DeclarationFileError{Path: childRel, Error: infoErr.Error()})
				continue
			}
			if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
				continue
			}
			out = append(out, declDiscoveredFile{
				path:        childRel,
				revisionKey: makeDeclRevisionKeyFromInfo(fi),
				size:        fi.Size(),
			})
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out, discErrors, incomplete, reasons, nil
}

func declarationPathAdmitted(rel string, scope FileScope, policy walkPolicy) bool {
	if skippedIndexPath(rel) || policy.boundaryPath(rel, false) != "" {
		return false
	}
	if scope.Audience != HumanAudience && agentMetadataPath(rel) {
		return false
	}
	if !scope.IncludeHidden && hiddenIndexPath(rel) {
		return false
	}
	return true
}

func declarationAncestorsAdmitted(rel string, scope FileScope, policy walkPolicy, admitsDir func(string) bool) bool {
	dir := path.Dir(rel)
	for dir != "." && dir != "/" && dir != "" {
		if skippedIndexPath(dir) || policy.boundaryPath(dir, true) != "" {
			return false
		}
		if scope.Audience != HumanAudience && agentMetadataPath(dir) {
			return false
		}
		if !scope.IncludeHidden && hiddenIndexPath(dir) {
			return false
		}
		if admitsDir != nil && !admitsDir(dir) {
			return false
		}
		dir = path.Dir(dir)
	}
	return true
}

func declarationCallerAdmitsDir(dirRel string, scope FileScope, policy walkPolicy, admitsDir func(string) bool) bool {
	if dirRel == "" || dirRel == "." {
		return true
	}
	if !declarationAncestorsAdmitted(dirRel, scope, policy, admitsDir) {
		return false
	}
	if skippedIndexPath(dirRel) || policy.boundaryPath(dirRel, true) != "" {
		return false
	}
	if scope.Audience != HumanAudience && agentMetadataPath(dirRel) {
		return false
	}
	if !scope.IncludeHidden && hiddenIndexPath(dirRel) {
		return false
	}
	if admitsDir != nil && !admitsDir(dirRel) {
		return false
	}
	return true
}

func declarationCallerAdmitsFile(rel string, scope FileScope, policy walkPolicy, admits func(string) bool, admitsDir func(string) bool) bool {
	if !declarationPathAdmitted(rel, scope, policy) {
		return false
	}
	if !declarationAncestorsAdmitted(rel, scope, policy, admitsDir) {
		return false
	}
	if admits != nil && !admits(rel) {
		return false
	}
	return true
}
