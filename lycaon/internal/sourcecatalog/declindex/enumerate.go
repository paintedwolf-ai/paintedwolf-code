package declindex

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/workcount"
)

var (
	declRowsExamined = workcount.For("catalog_declaration_rows_examined")
	declTreeWalks    = workcount.For("catalog_declaration_tree_walks")
	declFilesScanned = workcount.For("catalog_declaration_files_scanned")
	declFilesReused  = workcount.For("catalog_declaration_files_reused")
)

// Warm starts or coalesces a lazy background declaration scan for the given
// root. It returns immediately and never blocks the caller.
func (m *Manager) Warm(
	ctx context.Context,
	key, projectID, rootID, rootPath string,
	extractor DeclarationExtractor,
	run func(runCtx context.Context),
) {
	if m == nil || run == nil {
		return
	}
	if extractor == nil {
		extractor = m.DefaultExtractor()
	}
	if extractor == nil {
		return
	}
	store, err := m.StoreFor(key, projectID, rootID, rootPath)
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
		if m.host.AdmitBackground != nil {
			var release func()
			var admitErr error
			runCtx, release, admitErr = m.host.AdmitBackground(warmCtx, projectID, store.rootID, store.rootPath)
			if admitErr != nil {
				return
			}
			defer release()
		}
		run(runCtx)
	}()
}

func checkWarmOnlyEarly(store *Store, req Query, parserVersion string) (DeclarationResult, bool) {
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

// Enumerate returns verified source declarations for key/req, driving discovery
// from pinned catalog coverage when clean, warming missing or stale files in
// cancellable bounded batches using root-relative held reads, overlaying
// session-scoped unsaved drafts without writing them to shared storage, and
// returning rows in canonical readtags order without interactive caps.
func (m *Manager) Enumerate(ctx context.Context, key string, req Query) (DeclarationResult, error) {
	if err := ctx.Err(); err != nil {
		return DeclarationResult{}, err
	}
	if m == nil {
		return DeclarationResult{}, errors.New("sourcecatalog: tree stores unavailable")
	}
	extractor := req.Extractor
	if extractor == nil {
		extractor = m.DefaultExtractor()
	}
	if extractor == nil {
		return DeclarationResult{}, errors.New("sourcecatalog: declaration extractor is required")
	}
	store, err := m.StoreFor(key, req.ProjectID, req.RootID, req.RootPath)
	if err != nil {
		return DeclarationResult{}, err
	}
	if store.IsRetired() || m.isRootFenced(req.ProjectID, store.rootPath) {
		return DeclarationResult{}, pagedview.ErrExpired
	}

	parserVersion := extractor.ParserVersion()
	if parserVersion == "" {
		parserVersion = "v1"
	}
	if res, stop := checkWarmOnlyEarly(store, req, parserVersion); stop {
		return res, nil
	}

	return m.enumerateStore(ctx, store, req, extractor, parserVersion)
}

func (m *Manager) enumerateStore(ctx context.Context, store *Store, req Query, extractor DeclarationExtractor, parserVersion string) (DeclarationResult, error) {
	subtree := normalizeDir(req.SubtreePrefix)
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
		cleanIdx     CleanIndex
		catalogClean bool
	)
	if req.OpenCleanIndex != nil {
		if idx, ok := req.OpenCleanIndex(ctx); ok && idx != nil {
			cleanIdx = idx
			catalogClean = true
			defer func() { _ = cleanIdx.Close() }()
		}
	}

	proof := currentProof(ctx, req, cleanIdx)
	if seq, ok := store.matchesCoverage(proof, meta, req); ok {
		res, err := finalizeResult(ctx, db, store, req, extractor, parserVersion, meta.revision, meta.totalFiles, subtree, drafts, draftPaths, nil, nil, false, nil, 0, 0, true, m.pathAllowed)
		if err != nil {
			return res, err
		}
		// Never replay after reserving rows. On expiry, discard the whole
		// answer without charging the caller's row budget a second time.
		if !m.revalidateCoverage(ctx, db, store, req, cleanIdx, proof, meta, seq) {
			if err := ctx.Err(); err != nil {
				return DeclarationResult{}, err
			}
			return DeclarationResult{}, pagedview.ErrExpired
		}
		return res, nil
	}

	// Discover the broad authoritative file set (HumanAudience, IncludeHidden=true)
	// so narrower query scopes (e.g. AgentAudience or IncludeHidden=false) never
	// tombstone valid files in the shared store.
	var (
		broadFiles          []DiscoveredFile
		discoveryErrors     []DeclarationFileError
		discoveryIncomplete bool
		incompleteReasons   []string
		skippedByAdmits     bool
		treeWalks           int
		osRoot              *os.Root
	)

	osRoot, openRootErr := os.OpenRoot(store.rootPath)
	if openRootErr != nil {
		if errors.Is(openRootErr, os.ErrNotExist) {
			return DeclarationResult{}, pagedview.ErrExpired
		}
		return DeclarationResult{}, openRootErr
	}
	defer func() { _ = osRoot.Close() }()
	opener := newRootFileOpener(osRoot)
	defer func() { _ = opener.Close() }()

	broadScope := Scope{HumanAudience: true, IncludeHidden: true}
	restrictedCaller := req.Admits != nil || req.AdmitsDir != nil || req.Scope != broadScope

	if catalogClean {
		// Pinned clean catalog supplies the complete regular-file population without a tree walk.
		workcount.For("catalog_declaration_catalog_discoveries").Add(store.rootID, 1)
		broadFiles, err = cleanIdx.DiscoverFiles(ctx, subtree)
		if err != nil {
			return DeclarationResult{}, err
		}
	} else {
		treeWalks = 1
		declTreeWalks.Add(store.rootID, 1)
		skipRegularLstat := meta.totalFiles == 0 && !req.WarmOnly
		broadFiles, discoveryErrors, discoveryIncomplete, incompleteReasons, skippedByAdmits, err = discoverFilesFromRoot(
			ctx, osRoot, req.Boundary, subtree, req.Scope, req.Admits, req.AdmitsDir, m.pathAllowed, m.stampOf, skipRegularLstat,
		)
		if err != nil {
			return DeclarationResult{}, err
		}
	}

	broadSet := make(map[string]struct{}, len(broadFiles))
	admittedSet := make(map[string]struct{}, len(broadFiles))
	if catalogClean {
		boundaryCache := make(map[string]bool)
		for _, f := range broadFiles {
			broadSet[f.Path] = struct{}{}
			if !callerAdmitsFileWithBoundaryCache(f.Path, req.Scope, req.Boundary, req.Admits, req.AdmitsDir, m.pathAllowed, boundaryCache) {
				continue
			}
			admittedSet[f.Path] = struct{}{}
		}
	} else {
		// DiscoverFilesFromRoot already enforced req.Scope, boundary,
		// req.Admits, and req.AdmitsDir for every returned file.
		for _, f := range broadFiles {
			broadSet[f.Path] = struct{}{}
			admittedSet[f.Path] = struct{}{}
		}
	}

	revision, filesScanned, reused, prePublishErrors, discoveryIncomplete, incompleteReasons, err := m.reconcileStore(
		ctx, db, store, osRoot, opener, req, extractor, parserVersion, meta.revision,
		dirty, catalogClean, restrictedCaller, subtree,
		broadFiles, broadSet, admittedSet, draftPaths,
		discoveryIncomplete, incompleteReasons,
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

	if proof.valid() && !req.WarmOnly && !discoveryIncomplete && len(prePublishErrors) == 0 &&
		subtree == "." && len(drafts) == 0 && !m.isRootFenced(req.ProjectID, store.rootPath) {
		complete := !skippedByAdmits
		if catalogClean {
			complete = (req.Admits == nil && req.AdmitsDir == nil) || len(admittedSet) == len(broadSet)
		}
		if (complete || req.AdmitsCacheKey != "") && currentProof(ctx, req, cleanIdx) == proof {
			store.recordCoverage(coverageSnapshot{
				proof: proof, parserVersion: parserVersion, revision: revision, verifiedSeq: dirty.seq,
				verifiedScope: req.Scope.Mask(), completeRoot: complete, admitsCacheKey: req.AdmitsCacheKey,
			})
		}
	}

	allDiscErrors := make([]DeclarationFileError, 0, len(discoveryErrors)+len(prePublishErrors))
	allDiscErrors = append(allDiscErrors, discoveryErrors...)
	allDiscErrors = append(allDiscErrors, prePublishErrors...)
	res, err := finalizeResult(
		ctx, db, store, req, extractor, parserVersion, revision, len(broadFiles),
		subtree, drafts, draftPaths, admittedSet, allDiscErrors,
		discoveryIncomplete, incompleteReasons, filesScanned, reused, false, m.pathAllowed,
	)
	res.TreeWalks = treeWalks
	return res, err
}

func (m *Manager) reconcileStore(
	ctx context.Context,
	db *sql.DB,
	store *Store,
	osRoot *os.Root,
	opener *rootFileOpener,
	req Query,
	extractor DeclarationExtractor,
	parserVersion string,
	revision uint64,
	dirty dirtySnapshot,
	catalogClean bool,
	restrictedCaller bool,
	subtree string,
	broadFiles []DiscoveredFile,
	broadSet map[string]struct{},
	admittedSet map[string]struct{},
	draftPaths map[string]struct{},
	discoveryIncomplete bool,
	incompleteReasons []string,
) (uint64, int, int, []DeclarationFileError, bool, []string, error) {
	existing, maxGen, err := loadFiles(ctx, db)
	if err != nil {
		return revision, 0, 0, nil, discoveryIncomplete, incompleteReasons, err
	}
	store.syncGenFloor(maxGen)
	scanGen := store.nextGeneration()

	tombstones := computeTombstones(osRoot, existing, broadSet, subtree, restrictedCaller, catalogClean, req, m.pathAllowed)
	if len(tombstones) > 0 && !req.WarmOnly {
		if store.IsRetired() || m.isRootFenced(req.ProjectID, store.rootPath) {
			return revision, 0, 0, nil, discoveryIncomplete, incompleteReasons, pagedview.ErrExpired
		}
		store.writeMu.Lock()
		rev, published, tErr := applyUpdates(ctx, db, parserVersion, scanGen, nil, tombstones, false)
		store.writeMu.Unlock()
		if tErr != nil {
			return revision, 0, 0, nil, discoveryIncomplete, incompleteReasons, tErr
		}
		revision = rev
		m.racy.deletePaths(store.file, published)
		store.markPathsCleaned(published, dirty.seq)
		for _, p := range published {
			delete(existing, p)
		}
	}

	maxBytes := req.MaxFileBytes
	if maxBytes <= 0 {
		maxBytes = maxDeclarationFileBytes
	}
	stale, reused := partitionStaleFiles(
		osRoot, opener, broadFiles, admittedSet, draftPaths, existing, dirty, parserVersion,
		m.stampOf, &m.racy, store.file, maxBytes,
	)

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
			if req.BackgroundWarm {
				batchSize = 16
			} else {
				batchSize = defaultDeclForegroundBatchSize
			}
		}
		scanned, rev, pubErrs, pubReasons, scanErr := scanBatches(
			ctx, m, store, osRoot, opener, db, parserVersion, scanGen, dirty.seq, len(existing) == 0,
			req.Boundary, req.Scope, req.Admits, req.AdmitsDir, extractor, stale, batchSize, maxBytes, req.BackgroundWarm,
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

	return revision, filesScanned, reused, prePublishErrors, discoveryIncomplete, incompleteReasons, nil
}

func partitionStaleFiles(
	osRoot *os.Root,
	opener *rootFileOpener,
	broadFiles []DiscoveredFile,
	admittedSet map[string]struct{},
	draftPaths map[string]struct{},
	existing map[string]fileRecord,
	dirty dirtySnapshot,
	parserVersion string,
	stampOf func(os.FileInfo) FileStamp,
	racy *racyDigestCache,
	storeFile string,
	maxBytes int64,
) ([]DiscoveredFile, int) {
	var stale []DiscoveredFile
	reused := 0
	nowNano := time.Now().UnixNano()
	for _, f := range broadFiles {
		if _, inCallerScope := admittedSet[f.Path]; !inCallerScope {
			continue
		}
		if _, shadowed := draftPaths[f.Path]; shadowed {
			continue
		}
		rec, ok := existing[f.Path]
		reqSeq := dirty.requiredSeq(f.Path)
		if ok &&
			f.RevisionKey != "" &&
			rec.parserVersion == parserVersion &&
			rec.verifiedSeq >= reqSeq &&
			canReuseFileRecord(osRoot, opener, f, rec, stampOf, racy, storeFile, maxBytes, nowNano) {
			reused++
			continue
		}
		stale = append(stale, f)
	}
	return stale, reused
}

func canReuseFileRecord(
	osRoot *os.Root,
	opener *rootFileOpener,
	f DiscoveredFile,
	rec fileRecord,
	stampOf func(os.FileInfo) FileStamp,
	racy *racyDigestCache,
	storeFile string,
	maxBytes int64,
	nowNano int64,
) bool {
	var liveStamp FileStamp
	hasLiveStamp := false
	if f.CatalogMetaOnly {
		if !strings.HasPrefix(rec.revisionKey, f.RevisionKey) {
			return false
		}
		fi, err := lstatInRoot(osRoot, opener, filepath.FromSlash(f.Path))
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return false
		}
		liveStamp = stampOf(fi)
		hasLiveStamp = true
		if rec.revisionKey != FormatRevisionKey(fi, liveStamp) {
			return false
		}
	} else if rec.revisionKey != f.RevisionKey {
		return false
	}

	expected, isRacy := racy.lookup(storeFile, f.Path, rec.revisionKey)
	if !isRacy {
		return true
	}
	if !fileMatchesRacyDigest(osRoot, opener, f.Path, expected, maxBytes) {
		return false
	}
	if !hasLiveStamp {
		if fi, err := lstatInRoot(osRoot, opener, filepath.FromSlash(f.Path)); err == nil {
			liveStamp = stampOf(fi)
			hasLiveStamp = true
		}
	}
	if hasLiveStamp && !isRacyStamp(liveStamp, nowNano) {
		racy.clearPath(storeFile, f.Path, rec.revisionKey)
	}
	return true
}

func computeTombstones(
	osRoot *os.Root,
	existing map[string]fileRecord,
	broadSet map[string]struct{},
	subtree string,
	restrictedCaller bool,
	catalogClean bool,
	req Query,
	pathAllowed func(string, Scope) bool,
) []string {
	var tombstones []string
	for p := range existing {
		if !PathInSubtree(p, subtree) {
			continue
		}
		if restrictedCaller && !callerAdmitsFile(p, req.Scope, req.Boundary, req.Admits, req.AdmitsDir, pathAllowed) {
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

func finalizeResult(
	ctx context.Context,
	db *sql.DB,
	store *Store,
	req Query,
	extractor DeclarationExtractor,
	parserVersion string,
	revision uint64,
	metaTotalFiles int,
	subtree string,
	drafts map[string][]byte,
	draftPaths map[string]struct{},
	admittedSet map[string]struct{},
	discoveryErrors []DeclarationFileError,
	discoveryIncomplete bool,
	incompleteReasons []string,
	filesScanned int,
	filesReused int,
	fastWarmPath bool,
	pathAllowed func(string, Scope) bool,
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
		issues, err := loadFileIssues(ctx, db)
		if err != nil {
			return DeclarationResult{}, err
		}
		for _, item := range issues {
			if _, shadowed := draftPaths[item.path]; shadowed {
				continue
			}
			if !PathInSubtree(item.path, subtree) || !callerAdmitsFile(item.path, req.Scope, req.Boundary, req.Admits, req.AdmitsDir, pathAllowed) {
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
		existing, _, err := loadFiles(ctx, db)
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
		declFilesScanned.Add(store.rootID, int64(result.FilesScanned))
	}
	if result.FilesReused > 0 {
		declFilesReused.Add(store.rootID, int64(result.FilesReused))
	}

	persistedRows, examined, subseqSteps, err := queryPersisted(ctx, db, req, draftPaths, subtree, pathAllowed)
	if err != nil {
		return result, err
	}
	result.RowsExamined = examined
	result.SubseqSteps = subseqSteps
	if examined > 0 {
		declRowsExamined.Add(store.rootID, examined)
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
		rows, draftErr = overlayDrafts(ctx, rows, &result, req, extractor, subtree, drafts, pathAllowed)
		if draftErr != nil {
			return result, draftErr
		}
	}

	sortRows(rows)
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

func overlayDrafts(
	ctx context.Context,
	rows []DeclarationRow,
	result *DeclarationResult,
	req Query,
	extractor DeclarationExtractor,
	subtree string,
	drafts map[string][]byte,
	pathAllowed func(string, Scope) bool,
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
		if !PathInSubtree(relPath, subtree) {
			continue
		}
		if !callerAdmitsFile(relPath, req.Scope, req.Boundary, req.Admits, req.AdmitsDir, pathAllowed) {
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
			if matchesFilter(row, req) {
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

func (m *Manager) revalidateCoverage(ctx context.Context, db *sql.DB, store *Store, req Query, idx CleanIndex, proof coverageProof, meta metaRecord, seq uint64) bool {
	current, err := readMeta(ctx, db)
	if err != nil || current.parserVersion != meta.parserVersion || current.revision != meta.revision ||
		currentProof(ctx, req, idx) != proof || m.isRootFenced(req.ProjectID, store.rootPath) {
		return false
	}
	verified, ok := store.matchesCoverage(proof, current, req)
	return ok && verified == seq
}
