package declindex

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/workcount"
)

var (
	declRowsExamined = workcount.For("catalog_declaration_rows_examined")
	declTreeWalks    = workcount.For("catalog_declaration_tree_walks")
	declFilesScanned = workcount.For("catalog_declaration_files_scanned")
	declFilesReused  = workcount.For("catalog_declaration_files_reused")
	declFileOpens    = workcount.For("catalog_declaration_file_opens")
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
			Unscanned:         true,
			Incomplete:        true,
			IncompleteReasons: []string{"warm_only_warming"},
			ParserVersion:     parserVersion,
		}, true
	}
	if _, statErr := os.Stat(store.file); errors.Is(statErr, os.ErrNotExist) {
		return DeclarationResult{
			Rows:              []DeclarationRow{},
			Unscanned:         true,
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

	// An invalidation after this point leaves the answer without coverage.
	verifiedSeq := store.invalidations()
	admit := m.admission(req)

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
		return m.enumerateCovered(ctx, db, store, req, extractor, parserVersion, cleanIdx, proof, meta, seq, snapshotID, owed, subtree, drafts, draftPaths, admit)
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
	opener.rootID = store.rootID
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
			ctx, osRoot, admit, subtree, m.stampOf, skipRegularLstat,
		)
		if err != nil {
			return DeclarationResult{}, err
		}
	}

	broadSet := make(map[string]struct{}, len(broadFiles))
	admittedSet := make(map[string]struct{}, len(broadFiles))
	if catalogClean {
		for _, f := range broadFiles {
			broadSet[f.Path] = struct{}{}
			if !admit.file(f.Path) {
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
	state := reconciled{revision: meta.revision, incomplete: discoveryIncomplete, reasons: incompleteReasons}
	state, err = m.reconcileStore(
		ctx, db, store, osRoot, opener, req, extractor, parserVersion,
		admit, catalogClean, restrictedCaller, subtree,
		broadFiles, broadSet, admittedSet, draftPaths, state,
	)
	if err != nil {
		return DeclarationResult{
			FilesScanned:      state.scanned,
			FilesReused:       state.reused,
			TreeWalks:         treeWalks,
			ParserVersion:     parserVersion,
			Revision:          state.revision,
			Unscanned:         true,
			Incomplete:        true,
			IncompleteReasons: state.reasons,
		}, err
	}

	if proof.valid() && !req.WarmOnly && !priorDiscoveryIncomplete &&
		!slices.Contains(state.reasons, "authority_revoked") &&
		subtree == "." && len(drafts) == 0 && !m.isRootFenced(req.ProjectID, store.rootPath) {
		complete := !skippedByAdmits
		if catalogClean {
			complete = (req.Admits == nil && req.AdmitsDir == nil) || len(admittedSet) == len(broadSet)
		}
		if (complete || req.AdmitsCacheKey != "") && currentProof(ctx, req, cleanIdx) == proof {
			var owedReads []string
			if len(state.unpublished) > 0 {
				owedReads = make([]string, 0, len(state.unpublished))
				for _, pe := range state.unpublished {
					owedReads = append(owedReads, pe.Path)
				}
			}
			store.recordCoverage(coverageSnapshot{
				proof: proof, parserVersion: parserVersion, revision: state.revision, verifiedSeq: verifiedSeq,
				verifiedScope: req.Scope.Mask(), completeRoot: complete, admitsCacheKey: req.AdmitsCacheKey,
				owedReads: owedReads,
			})
		}
	}

	res, err := finalizeResult(
		ctx, db, store, req, extractor, parserVersion, state, len(broadFiles),
		subtree, drafts, draftPaths, admittedSet, discoveryErrors, false, admit,
	)
	res.TreeWalks = treeWalks
	return res, err
}

// reconciled is how far the stored rows match the files that were found.
type reconciled struct {
	revision        uint64
	scanned, reused int
	// unpublished names the files that changed while they were scanned.
	unpublished []DeclarationFileError
	// unscanned means that another scan would settle more files.
	unscanned  bool
	incomplete bool
	reasons    []string
}

func (r *reconciled) leaveUnscanned(reasons ...string) {
	r.unscanned, r.incomplete = true, true
	for _, reason := range reasons {
		r.reasons = appendUniqueReason(r.reasons, reason)
	}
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
	admit admission,
	catalogClean bool,
	restrictedCaller bool,
	subtree string,
	broadFiles []DiscoveredFile,
	broadSet map[string]struct{},
	admittedSet map[string]struct{},
	draftPaths map[string]struct{},
	state reconciled,
) (reconciled, error) {
	existing, maxGen, err := loadFiles(ctx, db)
	if err != nil {
		return state, err
	}
	store.syncGenFloor(maxGen)
	scanGen := store.nextGeneration()

	tombstones := computeTombstones(osRoot, existing, broadSet, subtree, restrictedCaller, catalogClean, admit)
	if len(tombstones) > 0 && !req.WarmOnly {
		if store.IsRetired() || m.isRootFenced(req.ProjectID, store.rootPath) {
			return state, pagedview.ErrExpired
		}
		store.writeMu.Lock()
		rev, published, tErr := applyUpdates(ctx, db, parserVersion, scanGen, nil, tombstones, false)
		store.writeMu.Unlock()
		if tErr != nil {
			return state, tErr
		}
		state.revision = rev
		for _, p := range published {
			delete(existing, p)
		}
	}

	maxBytes := req.MaxFileBytes
	if maxBytes <= 0 {
		maxBytes = maxDeclarationFileBytes
	}
	stored := persistedRows{osRoot: osRoot, opener: opener, stampOf: m.stampOf, floorOf: m.changeFloor, maxBytes: maxBytes}
	stale, reused, settled, err := partitionStaleFiles(ctx, stored, broadFiles, admittedSet, draftPaths, existing, parserVersion, boundedWorkers(req.BackgroundWarm))
	if err != nil {
		return state, err
	}
	state.reused = reused
	if len(settled) > 0 && !store.IsRetired() && !m.isRootFenced(req.ProjectID, store.rootPath) {
		store.writeMu.Lock()
		err := settleFiles(ctx, db, settled)
		store.writeMu.Unlock()
		// The rows are verified. Unmarked, they are compared again next time.
		if err != nil {
			slog.DebugContext(ctx, "Mark declaration rows settled", "root", store.rootID, "error", err)
		}
	}

	if req.WarmOnly {
		if len(stale) > 0 || len(tombstones) > 0 {
			state.leaveUnscanned("warm_only_uncovered")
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
			ctx, m, store, db, stored, admit, parserVersion, scanGen, len(existing) == 0,
			extractor, stale, batchSize, req.BackgroundWarm,
		)
		state.scanned, state.unpublished = scanned, pubErrs
		if rev > 0 {
			state.revision = rev
		}
		if len(pubErrs) > 0 {
			state.leaveUnscanned(pubReasons...)
		}
		if scanErr != nil {
			return state, scanErr
		}
	}
	return state, nil
}

// partitionStaleFiles splits the admitted files into those to scan again and a
// count of those whose stored rows still hold. It also returns the provisional
// rows that can now settle.
func partitionStaleFiles(
	ctx context.Context,
	stored persistedRows,
	broadFiles []DiscoveredFile,
	admittedSet map[string]struct{},
	draftPaths map[string]struct{},
	existing map[string]fileRecord,
	parserVersion string,
	workers int,
) ([]DiscoveredFile, int, []fileRecord, error) {
	files := make([]DiscoveredFile, 0, len(broadFiles))
	recs := make([]fileRecord, 0, len(broadFiles))
	for _, f := range broadFiles {
		if _, inCallerScope := admittedSet[f.Path]; !inCallerScope {
			continue
		}
		if _, shadowed := draftPaths[f.Path]; shadowed {
			continue
		}
		rec := existing[f.Path]
		if f.RevisionKey == "" || rec.parserVersion != parserVersion {
			rec = fileRecord{}
		}
		files = append(files, f)
		recs = append(recs, rec)
	}
	verdicts, err := stored.checkAll(ctx, files, recs, workers)
	if err != nil {
		return nil, 0, nil, err
	}
	var stale []DiscoveredFile
	var settled []fileRecord
	reused := 0
	for i, v := range verdicts {
		if !v.reuse {
			stale = append(stale, files[i])
			continue
		}
		reused++
		if v.settles {
			settled = append(settled, recs[i])
		}
	}
	return stale, reused, settled, nil
}

func computeTombstones(
	osRoot *os.Root,
	existing map[string]fileRecord,
	broadSet map[string]struct{},
	subtree string,
	restrictedCaller bool,
	catalogClean bool,
	admit admission,
) []string {
	var tombstones []string
	for p := range existing {
		if !PathInSubtree(p, subtree) {
			continue
		}
		if restrictedCaller && !admit.file(p) {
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

func (r *DeclarationResult) addFileIssue(relPath string, state DeclarationState, msg string) {
	reason := ""
	switch state {
	case DeclarationStateComplete, DeclarationStateEmpty:
		return
	case DeclarationStatePartial:
		reason = "syntax_error"
	case DeclarationStateError:
		reason = "parse_or_read_error"
	case DeclarationStateOversized:
		reason = "file_oversized"
	}
	r.addError(relPath, state, msg, reason)
}

func (r *DeclarationResult) addError(relPath string, state DeclarationState, msg, reason string) {
	r.Incomplete = true
	r.FilesErrored++
	r.IncompleteReasons = appendUniqueReason(r.IncompleteReasons, reason)
	r.Errors = append(r.Errors, DeclarationFileError{Path: relPath, State: state, Error: msg})
}

func finalizeResult(
	ctx context.Context,
	db *sql.DB,
	store *Store,
	req Query,
	extractor DeclarationExtractor,
	parserVersion string,
	state reconciled,
	metaTotalFiles int,
	subtree string,
	drafts map[string][]byte,
	draftPaths map[string]struct{},
	admittedSet map[string]struct{},
	discoveryErrors []DeclarationFileError,
	fastWarmPath bool,
	admit admission,
) (DeclarationResult, error) {
	result := DeclarationResult{
		FilesScanned:      state.scanned,
		FilesReused:       state.reused,
		ParserVersion:     parserVersion,
		Revision:          state.revision,
		Unscanned:         state.unscanned,
		Incomplete:        state.incomplete,
		IncompleteReasons: slices.Clone(state.reasons),
		Errors:            slices.Concat(discoveryErrors, state.unpublished),
	}
	// Stored rows of these files describe bytes that have since changed.
	outdated := make(map[string]struct{}, len(state.unpublished))
	for _, file := range state.unpublished {
		outdated[file.Path] = struct{}{}
	}
	result.FilesErrored = len(result.Errors)
	result.Incomplete = result.Incomplete || result.FilesErrored > 0

	if fastWarmPath {
		// O(1) file count from decl_meta + partial-index scan of ONLY errored/oversized
		// files, so the whole decl_files table is never read here.
		if state.reused == 0 && state.scanned == 0 {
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
			if _, reported := outdated[item.path]; reported {
				continue
			}
			if !PathInSubtree(item.path, subtree) || !admit.file(item.path) {
				continue
			}
			result.addFileIssue(item.path, item.state, item.errorMsg)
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
			if _, reported := outdated[p]; reported {
				continue
			}
			rec, ok := existing[p]
			if !ok {
				result.Unscanned = true
				if req.WarmOnly {
					continue
				}
				result.addError(p, DeclarationStateError, "not scanned", "uncovered_file")
				continue
			}
			result.addFileIssue(p, rec.state, rec.errorMsg)
		}
	}

	if result.FilesScanned > 0 {
		declFilesScanned.Add(store.rootID, int64(result.FilesScanned))
	}
	if result.FilesReused > 0 {
		declFilesReused.Add(store.rootID, int64(result.FilesReused))
	}

	persistedRows, examined, subseqSteps, err := queryPersisted(ctx, db, req, func(relPath string) bool {
		_, shadowed := draftPaths[relPath]
		_, old := outdated[relPath]
		return !shadowed && !old && PathInSubtree(relPath, subtree) && admit.file(relPath)
	})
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
		rows, draftErr = overlayDrafts(ctx, rows, &result, req, extractor, subtree, drafts, admit)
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
	admit admission,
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
		if !admit.file(relPath) {
			continue
		}
		ext := extractor.ExtractDeclarations(ctx, relPath, drafts[relPath])
		if err := ctx.Err(); err != nil {
			return rows, err
		}
		if state, failure := ext.outcome(); failure != "" {
			result.addError(relPath, state, failure, "draft_parse_error")
		}
		for _, row := range buildExtractedRows(relPath, "draft", ext.Declarations) {
			row.FromDraft = true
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
	admit admission,
) (DeclarationResult, error) {
	var toScan []DiscoveredFile
	if len(owed) > 0 {
		toScan = make([]DiscoveredFile, 0, len(owed))
		for _, p := range owed {
			if _, shadowed := draftPaths[p]; shadowed {
				continue
			}
			if !PathInSubtree(p, subtree) || !admit.file(p) {
				continue
			}
			toScan = append(toScan, DiscoveredFile{Path: p})
		}
	}
	if len(toScan) == 0 {
		res, err := finalizeResult(ctx, db, store, req, extractor, parserVersion, reconciled{revision: meta.revision}, meta.totalFiles, subtree, drafts, draftPaths, nil, nil, true, admit)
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
		state := reconciled{revision: meta.revision}
		state.leaveUnscanned("warm_only_uncovered")
		res, err := finalizeResult(ctx, db, store, req, extractor, parserVersion, state, meta.totalFiles, subtree, drafts, draftPaths, nil, nil, true, admit)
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
	opener.rootID = store.rootID
	defer func() { _ = opener.Close() }()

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
	stored := persistedRows{osRoot: osRoot, opener: opener, stampOf: m.stampOf, floorOf: m.changeFloor, maxBytes: maxBytes}
	scanGen := store.nextGeneration()
	scanned, rev, pubErrs, pubReasons, scanErr := scanBatches(
		ctx, m, store, db, stored, admit, parserVersion, scanGen, false,
		extractor, toScan, batchSize, req.BackgroundWarm,
	)
	revision := meta.revision
	totalFiles := meta.totalFiles
	if rev > 0 {
		revision = rev
		if curMeta, metaErr := readMeta(ctx, db); metaErr == nil {
			totalFiles = curMeta.totalFiles
		}
	}
	if scanErr != nil {
		return DeclarationResult{
			FilesScanned:      scanned,
			ParserVersion:     parserVersion,
			Revision:          revision,
			Unscanned:         true,
			Incomplete:        true,
			IncompleteReasons: pubReasons,
		}, scanErr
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

	state := reconciled{
		revision:    revision,
		scanned:     scanned,
		reused:      max(0, totalFiles-len(draftPaths)-len(resolvedPaths)),
		unpublished: pubErrs,
	}
	if len(pubErrs) > 0 {
		state.leaveUnscanned(pubReasons...)
	}
	res, err := finalizeResult(
		ctx, db, store, req, extractor, parserVersion, state, totalFiles,
		subtree, drafts, draftPaths, nil, nil, true, admit,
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
