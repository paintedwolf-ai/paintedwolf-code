package declindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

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
	store, err := m.StoreFor(ctx, key, projectID, rootID, rootPath)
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
			IncompleteReasons: []IncompleteReason{ReasonWarming},
			ParserVersion:     parserVersion,
		}, true
	}
	if _, statErr := os.Stat(store.file); errors.Is(statErr, os.ErrNotExist) {
		return DeclarationResult{
			Rows:              []DeclarationRow{},
			Incomplete:        true,
			IncompleteReasons: []IncompleteReason{ReasonUncovered},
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
	store, err := m.StoreFor(ctx, key, req.ProjectID, req.RootID, req.RootPath)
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
	if maxBytes, _ := scanLimits(req); maxBytes != maxDeclarationFileBytes {
		parserVersion = fmt.Sprintf("%s|maxBytes=%d", parserVersion, maxBytes)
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

	// Record only the scalar invalidation sequence before opening a clean index;
	// copy the dirty/verified maps only if coverage does not answer this lookup.
	seqBeforeOpen := store.currentInvalidationSeq()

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
	if seq, snapshotID, owed, ok := store.matchesCoverage(proof, meta, req); ok {
		return m.enumerateCovered(ctx, db, store, req, extractor, parserVersion, cleanIdx, proof, meta, seq, snapshotID, owed, subtree, drafts, draftPaths)
	}
	// A warm-only caller asks only for what the store already proves; do not
	// run catalog discovery or stat files when coverage does not match.
	if req.WarmOnly {
		reason := ReasonUnproven
		if proof.valid() {
			reason = ReasonUncovered
		}
		return DeclarationResult{
			Rows:              []DeclarationRow{},
			Incomplete:        true,
			IncompleteReasons: []IncompleteReason{reason},
			ParserVersion:     parserVersion,
		}, nil
	}

	// Snapshot invalidation state WITHOUT consuming it; consumption occurs
	// only after successful publication of the affected paths/scope.
	dirty := store.snapshotDirty()
	settleSeq := dirty.seq
	if catalogClean && seqBeforeOpen < settleSeq {
		settleSeq = seqBeforeOpen
	}

	// Discover the broad authoritative file set (HumanAudience, IncludeHidden=true)
	// so narrower query scopes (e.g. AgentAudience or IncludeHidden=false) never
	// tombstone valid files in the shared store.
	var (
		broadFiles          []DiscoveredFile
		discoveryErrors     []DeclarationFileError
		discoveryIncomplete bool
		incompleteReasons   []IncompleteReason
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
	opener.beforeOpen = m.beforeOpen
	defer func() { _ = opener.Close() }()

	broadScope := Scope{HumanAudience: true, IncludeHidden: true}
	restrictedCaller := req.Admits != nil || req.AdmitsDir != nil || req.Boundary.Path != nil || req.Scope != broadScope
	resolvedSubtree := subtree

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
		skipRegularLstat := meta.totalFiles == 0
		broadFiles, discoveryErrors, discoveryIncomplete, incompleteReasons, skippedByAdmits, resolvedSubtree, err = discoverFilesFromRoot(
			ctx, osRoot, opener, req.Boundary.Path, subtree, req.Scope, req.Admits, req.AdmitsDir, m.pathAllowed, m.stampOf, skipRegularLstat,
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
			if !callerAdmitsFileWithBoundaryCache(f.Path, req.Scope, req.Boundary.Path, req.Admits, req.AdmitsDir, m.pathAllowed, boundaryCache) {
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

	priorDiscoveryIncomplete := discoveryIncomplete
	revision, filesScanned, reused, prePublishErrors, discoveryIncomplete, incompleteReasons, err := m.reconcileStore(
		ctx, db, store, osRoot, opener, req, extractor, parserVersion, meta.revision,
		dirty, settleSeq, restrictedCaller, subtree, resolvedSubtree,
		broadFiles, broadSet, admittedSet, draftPaths,
		discoveryErrors, discoveryIncomplete, incompleteReasons,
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

	wholeFolder := subtree == "." && resolvedSubtree == "." && (catalogClean || (!restrictedCaller && !skippedByAdmits))
	if wholeFolder && (!priorDiscoveryIncomplete || len(discoveryErrors) > 0) &&
		!store.IsRetired() && !m.isRootFenced(req.ProjectID, store.rootPath) {
		store.settleAbsentPaths(broadSet, allDiscErrors, settleSeq)
	}

	m.recordEnumerateCoverage(ctx, store, req, cleanIdx, proof, parserVersion, revision, settleSeq,
		subtree, priorDiscoveryIncomplete, catalogClean, skippedByAdmits, len(drafts) > 0,
		len(broadSet), len(admittedSet), incompleteReasons, prePublishErrors)

	res, err := finalizeResult(
		ctx, db, store, req, extractor, parserVersion, revision, len(broadFiles),
		resolvedSubtree, drafts, draftPaths, admittedSet, allDiscErrors,
		discoveryIncomplete, incompleteReasons, filesScanned, reused, false, m.pathAllowed,
	)
	res.TreeWalks = treeWalks
	return res, err
}

func (m *Manager) recordEnumerateCoverage(
	ctx context.Context,
	store *Store,
	req Query,
	cleanIdx CleanIndex,
	proof coverageProof,
	parserVersion string,
	revision uint64,
	settleSeq uint64,
	subtree string,
	priorDiscoveryIncomplete bool,
	catalogClean bool,
	skippedByAdmits bool,
	hasDrafts bool,
	broadCount int,
	admittedCount int,
	incompleteReasons []IncompleteReason,
	prePublishErrors []DeclarationFileError,
) {
	if !proof.valid() || priorDiscoveryIncomplete ||
		slices.Contains(incompleteReasons, ReasonAuthorityRevoked) ||
		subtree != "." || hasDrafts || m.isRootFenced(req.ProjectID, store.rootPath) {
		return
	}
	complete := !skippedByAdmits
	if catalogClean {
		complete = (req.Admits == nil && req.AdmitsDir == nil) || admittedCount == broadCount
	}
	if !complete || currentProof(ctx, req, cleanIdx) != proof {
		return
	}
	var owedReads []string
	if len(prePublishErrors) > 0 {
		owedReads = make([]string, 0, len(prePublishErrors))
		for _, pe := range prePublishErrors {
			owedReads = append(owedReads, pe.Path)
		}
	}
	store.recordCoverage(coverageSnapshot{
		proof: proof, parserVersion: parserVersion, revision: revision, verifiedSeq: settleSeq,
		verifiedScope: req.Scope.Mask(),
		owedReads:     owedReads,
	})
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
	settleSeq uint64,
	restrictedCaller bool,
	subtree string,
	resolvedSubtree string,
	broadFiles []DiscoveredFile,
	broadSet map[string]struct{},
	admittedSet map[string]struct{},
	draftPaths map[string]struct{},
	unsettled []DeclarationFileError,
	discoveryIncomplete bool,
	incompleteReasons []IncompleteReason,
) (uint64, int, int, []DeclarationFileError, bool, []IncompleteReason, error) {
	existing, maxGen, err := loadFiles(ctx, db)
	if err != nil {
		return revision, 0, 0, nil, discoveryIncomplete, incompleteReasons, err
	}
	store.syncGenFloor(maxGen)
	scanGen := store.nextGeneration()

	tombstones := computeTombstones(existing, broadSet, unsettled, subtree, resolvedSubtree, restrictedCaller, req, m.pathAllowed)
	if len(tombstones) > 0 {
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
		store.markPathsDeleted(published, settleSeq)
		for _, p := range published {
			delete(existing, p)
		}
	}

	stale, reused := partitionStaleFiles(osRoot, m.stampOf, broadFiles, admittedSet, draftPaths, existing, dirty, parserVersion)
	maxBytes, batchSize := scanLimits(req)

	filesScanned := 0
	var prePublishErrors []DeclarationFileError
	if len(stale) > 0 {
		scanned, rev, pubErrs, pubReasons, scanErr := scanBatches(
			ctx, m, store, osRoot, opener, db, parserVersion, scanGen, settleSeq, len(existing) == 0,
			req.Boundary.Path, req.Scope, req.Admits, req.AdmitsDir, extractor, stale, batchSize, maxBytes, req.BackgroundWarm,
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
	stampOf func(os.FileInfo) FileStamp,
	broadFiles []DiscoveredFile,
	admittedSet map[string]struct{},
	draftPaths map[string]struct{},
	existing map[string]fileRecord,
	dirty dirtySnapshot,
	parserVersion string,
) ([]DiscoveredFile, int) {
	var stale []DiscoveredFile
	reused := 0
	for _, f := range broadFiles {
		if _, inCallerScope := admittedSet[f.Path]; !inCallerScope {
			continue
		}
		if _, shadowed := draftPaths[f.Path]; shadowed {
			continue
		}
		rec, ok := existing[f.Path]
		if fileRecordFresh(rec, ok, parserVersion, dirty.verifiedSeq(f.Path), dirty.requiredSeq(f.Path), f, osRoot, stampOf) {
			reused++
			continue
		}
		stale = append(stale, f)
	}
	return stale, reused
}

func computeTombstones(
	existing map[string]fileRecord,
	broadSet map[string]struct{},
	unsettled []DeclarationFileError,
	subtree string,
	resolvedSubtree string,
	restrictedCaller bool,
	req Query,
	pathAllowed func(string, Scope) bool,
) []string {
	var tombstones []string
	for p := range existing {
		if !PathInSubtree(p, subtree) && !PathInSubtree(p, resolvedSubtree) {
			continue
		}
		if restrictedCaller && !callerAdmitsFile(p, req.Scope, req.Boundary.Path, req.Admits, req.AdmitsDir, pathAllowed) {
			continue
		}
		if _, ok := broadSet[p]; ok {
			continue
		}
		if pathUnsettled(p, unsettled) {
			continue
		}
		tombstones = append(tombstones, p)
	}
	return tombstones
}

func pathUnsettled(rel string, unsettled []DeclarationFileError) bool {
	for _, e := range unsettled {
		if PathInSubtree(rel, e.Path) {
			return true
		}
	}
	return false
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
	incompleteReasons []IncompleteReason,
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
		IncompleteReasons: slices.Clone(incompleteReasons),
		Errors:            append([]DeclarationFileError(nil), discoveryErrors...),
	}
	if len(discoveryErrors) > 0 {
		result.Incomplete = true
		result.FilesErrored += len(discoveryErrors)
	}

	if fastWarmPath {
		// O(1) file count from decl_meta + partial-index scan of ONLY errored/oversized
		// files (0 rows on a healthy repository). Never loads full decl_files map!
		if filesReused == 0 && filesScanned == 0 {
			result.FilesReused = max(0, metaTotalFiles-len(draftPaths))
		}
		issues, err := loadFileIssues(ctx, db)
		if err != nil {
			return DeclarationResult{}, err
		}
		for _, item := range issues {
			if _, shadowed := draftPaths[item.path]; shadowed {
				continue
			}
			if !PathInSubtree(item.path, subtree) || !callerAdmitsFile(item.path, req.Scope, req.Boundary.Path, req.Admits, req.AdmitsDir, pathAllowed) {
				continue
			}
			switch item.state {
			case DeclarationStateError:
				result.Incomplete = true
				result.FilesErrored++
				result.IncompleteReasons = appendUniqueReason(result.IncompleteReasons, ReasonParseOrReadError)
				result.Errors = append(result.Errors, DeclarationFileError{Path: item.path, Error: item.errorMsg})
			case DeclarationStateOversized:
				result.Incomplete = true
				result.FilesErrored++
				result.IncompleteReasons = appendUniqueReason(result.IncompleteReasons, ReasonFileOversized)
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
				result.IncompleteReasons = appendUniqueReason(result.IncompleteReasons, ReasonUncoveredFile)
				continue
			}
			switch rec.state {
			case DeclarationStateError:
				result.Incomplete = true
				result.FilesErrored++
				result.IncompleteReasons = appendUniqueReason(result.IncompleteReasons, ReasonParseOrReadError)
				result.Errors = append(result.Errors, DeclarationFileError{Path: p, Error: rec.errorMsg})
			case DeclarationStateOversized:
				result.Incomplete = true
				result.FilesErrored++
				result.IncompleteReasons = appendUniqueReason(result.IncompleteReasons, ReasonFileOversized)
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
	if req.BackgroundWarm {
		return result, nil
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
	if len(result.Errors) > 0 {
		failedPaths := make(map[string]struct{}, len(result.Errors))
		for _, fe := range result.Errors {
			failedPaths[fe.Path] = struct{}{}
		}
		filtered := rows[:0]
		for _, r := range rows {
			if _, failed := failedPaths[r.Path]; failed {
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
		if !callerAdmitsFile(relPath, req.Scope, req.Boundary.Path, req.Admits, req.AdmitsDir, pathAllowed) {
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
			result.IncompleteReasons = appendUniqueReason(result.IncompleteReasons, ReasonDraftParseError)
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

func scanLimits(req Query) (int64, int) {
	maxBytes := req.MaxFileBytes
	if maxBytes <= 0 {
		maxBytes = maxDeclarationFileBytes
	}
	batchSize := req.MaxFilesPerBatch
	if batchSize <= 0 {
		if req.BackgroundWarm {
			batchSize = 16
		} else {
			batchSize = defaultDeclForegroundBatchSize
		}
	}
	return maxBytes, batchSize
}

func (m *Manager) readMetaRecord(ctx context.Context, db *sql.DB) (metaRecord, error) {
	if m != nil && m.readMetaHook != nil {
		return m.readMetaHook(ctx, db)
	}
	return readMeta(ctx, db)
}

func (m *Manager) enumerateCovered(
	ctx context.Context,
	db *sql.DB,
	store *Store,
	req Query,
	extractor DeclarationExtractor,
	parserVersion string,
	cleanIdx CleanIndex,
	proof coverageProof,
	meta metaRecord,
	seq uint64,
	snapshotID uint64,
	owed []string,
	subtree string,
	drafts map[string][]byte,
	draftPaths map[string]struct{},
) (DeclarationResult, error) {
	var toScan []DiscoveredFile
	if len(owed) > 0 {
		toScan = make([]DiscoveredFile, 0, len(owed))
		for _, p := range owed {
			if _, shadowed := draftPaths[p]; shadowed {
				continue
			}
			if !PathInSubtree(p, subtree) || !callerAdmitsFile(p, req.Scope, req.Boundary.Path, req.Admits, req.AdmitsDir, m.pathAllowed) {
				continue
			}
			toScan = append(toScan, DiscoveredFile{Path: p})
		}
	}
	if len(toScan) == 0 {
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
	if req.WarmOnly {
		res, err := finalizeResult(ctx, db, store, req, extractor, parserVersion, meta.revision, meta.totalFiles, subtree, drafts, draftPaths, nil, nil, true, []IncompleteReason{ReasonUncovered}, 0, 0, true, m.pathAllowed)
		if err != nil {
			return res, err
		}
		if !m.revalidateCoverage(ctx, db, store, req, cleanIdx, proof, meta, seq) {
			if err := ctx.Err(); err != nil {
				return DeclarationResult{}, err
			}
			return DeclarationResult{}, pagedview.ErrExpired
		}
		return res, nil
	}

	osRoot, openRootErr := os.OpenRoot(store.rootPath)
	if openRootErr != nil {
		if errors.Is(openRootErr, os.ErrNotExist) {
			return DeclarationResult{}, pagedview.ErrExpired
		}
		return DeclarationResult{}, openRootErr
	}
	defer func() { _ = osRoot.Close() }()
	opener := newRootFileOpener(osRoot)
	opener.beforeOpen = m.beforeOpen
	defer func() { _ = opener.Close() }()

	maxBytes, batchSize := scanLimits(req)
	scanGen := store.nextGeneration()
	scanned, rev, pubErrs, pubReasons, scanErr := scanBatches(
		ctx, m, store, osRoot, opener, db, parserVersion, scanGen, seq, false,
		req.Boundary.Path, req.Scope, req.Admits, req.AdmitsDir, extractor, toScan, batchSize, maxBytes, req.BackgroundWarm,
	)
	revision := meta.revision
	totalFiles := meta.totalFiles
	if rev > 0 {
		revision = rev
	}
	if scanErr != nil {
		return DeclarationResult{
			FilesScanned:      scanned,
			ParserVersion:     parserVersion,
			Revision:          revision,
			Incomplete:        true,
			IncompleteReasons: pubReasons,
		}, scanErr
	}
	if rev > 0 {
		curMeta, metaErr := m.readMetaRecord(ctx, db)
		if metaErr != nil {
			return DeclarationResult{}, metaErr
		}
		totalFiles = curMeta.totalFiles
	}

	failed := make(map[string]struct{}, len(pubErrs))
	for _, pe := range pubErrs {
		failed[pe.Path] = struct{}{}
	}
	resolvedPaths := make([]string, 0, len(toScan))
	for _, f := range toScan {
		if _, ok := failed[f.Path]; !ok {
			resolvedPaths = append(resolvedPaths, f.Path)
		}
	}
	store.updateCoverageOwed(snapshotID, seq, revision, resolvedPaths)

	reused := max(0, totalFiles-len(draftPaths)-len(resolvedPaths))
	res, err := finalizeResult(
		ctx, db, store, req, extractor, parserVersion, revision, totalFiles,
		subtree, drafts, draftPaths, nil, pubErrs, len(pubErrs) > 0, pubReasons, scanned, reused, true, m.pathAllowed,
	)
	if err != nil {
		return res, err
	}
	updatedMeta := meta
	updatedMeta.revision = revision
	updatedMeta.totalFiles = totalFiles
	if !m.revalidateCoverage(ctx, db, store, req, cleanIdx, proof, updatedMeta, seq) {
		if err := ctx.Err(); err != nil {
			return DeclarationResult{}, err
		}
		return DeclarationResult{}, pagedview.ErrExpired
	}
	return res, nil
}

func (m *Manager) revalidateCoverage(ctx context.Context, db *sql.DB, store *Store, req Query, idx CleanIndex, proof coverageProof, meta metaRecord, seq uint64) bool {
	current, err := readMeta(ctx, db)
	if err != nil || current.parserVersion != meta.parserVersion || current.revision != meta.revision ||
		currentProof(ctx, req, idx) != proof || m.isRootFenced(req.ProjectID, store.rootPath) {
		return false
	}
	verified, _, _, ok := store.matchesCoverage(proof, current, req)
	return ok && verified == seq
}
