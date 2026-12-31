package declindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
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
	tree Tree,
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
	store, err := m.StoreFor(ctx, tree)
	if err != nil {
		return
	}
	store.mu.Lock()
	if store.retire.retired || store.warming {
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
			runCtx, release, admitErr = m.host.AdmitBackground(warmCtx, store.projectID, store.rootID, store.rootPath)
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
	// A scan that only tries failed files again leaves the covered rows in use.
	if store.isWarming() && !store.hasCoverage(parserVersion) {
		return leftUnscanned(ReasonWarming, parserVersion), true
	}
	if _, statErr := os.Stat(store.file); errors.Is(statErr, os.ErrNotExist) {
		return leftUnscanned(ReasonUncovered, parserVersion), true
	}
	return DeclarationResult{}, false
}

func leftUnscanned(reason IncompleteReason, parserVersion string) DeclarationResult {
	return DeclarationResult{
		Rows:              []DeclarationRow{},
		Unscanned:         true,
		Incomplete:        true,
		IncompleteReasons: []IncompleteReason{reason},
		ParserVersion:     parserVersion,
	}
}

// Enumerate returns verified source declarations for key/req, driving discovery
// from pinned catalog coverage when clean, warming missing or stale files in
// cancellable bounded batches using root-relative held reads, and returning
// rows in canonical readtags order without interactive caps.
func (m *Manager) Enumerate(ctx context.Context, key string, req Query) (DeclarationResult, error) {
	if err := ctx.Err(); err != nil {
		return DeclarationResult{}, err
	}
	if m == nil {
		return DeclarationResult{}, errors.New("sourcecatalog: tree stores unavailable")
	}
	if req.Extractor == nil {
		req.Extractor = m.DefaultExtractor()
	}
	if req.Extractor == nil {
		return DeclarationResult{}, errors.New("sourcecatalog: declaration extractor is required")
	}
	store, err := m.StoreFor(ctx, Tree{Key: key, ProjectID: req.ProjectID, RootID: req.RootID, RootPath: req.RootPath, Within: req.Within})
	if err != nil {
		return DeclarationResult{}, err
	}
	if store.IsRetired() || m.isRootFenced(req.ProjectID, store.rootPath) {
		return DeclarationResult{}, pagedview.ErrExpired
	}

	parserVersion := req.Extractor.ParserVersion()
	if parserVersion == "" {
		parserVersion = "v1"
	}
	if req.MaxFileBytes > 0 && req.MaxFileBytes != MaxFileBytes {
		parserVersion = fmt.Sprintf("%s|maxBytes=%d", parserVersion, req.MaxFileBytes)
	}
	if res, stop := checkWarmOnlyEarly(store, req, parserVersion); stop {
		return res, nil
	}

	return m.enumerateStore(ctx, store, req, parserVersion)
}

func (m *Manager) enumerateStore(ctx context.Context, store *Store, req Query, parserVersion string) (DeclarationResult, error) {
	db, meta, releaseDB, err := store.acquireDB(ctx, parserVersion)
	if err != nil {
		return DeclarationResult{}, err
	}
	defer releaseDB()

	req.SubtreePrefix = normalizeDir(req.SubtreePrefix)
	req.Drafts = normalizeDraftOverlay(req.Drafts)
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
	if seq, id, owed, ok := store.matchesCoverage(proof, meta, req); ok {
		state := reconciled{revision: meta.revision}
		if len(owed) > 0 && !req.keepsFailures() {
			state, err = m.readOwed(ctx, store, db, req, admit, meta, seq, id, owed)
			if err != nil {
				return DeclarationResult{}, err
			}
			meta.revision = state.revision
		}
		res, err := finalizeResult(ctx, db, store, req, parserVersion, state, meta.totalFiles, nil, nil, true, admit)
		if err != nil {
			return res, err
		}
		countFiles(store, res)
		// On expiry the whole answer goes; it is not read a second time.
		if !m.revalidateCoverage(ctx, db, store, req, cleanIdx, proof, meta, seq) {
			if err := ctx.Err(); err != nil {
				return DeclarationResult{}, err
			}
			return DeclarationResult{}, pagedview.ErrExpired
		}
		return res, nil
	}
	if req.WarmOnly && store.isWarming() {
		return leftUnscanned(ReasonWarming, parserVersion), nil
	}
	// A warm-only caller asked for what the store already proves, without
	// running discovery or scanning.
	if req.WarmOnly {
		reason := ReasonUnproven
		if proof.valid() {
			reason = ReasonUncovered
		}
		return leftUnscanned(reason, parserVersion), nil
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
	opener.rootID = store.rootID
	opener.beforeOpen = m.beforeOpen
	defer func() { _ = opener.Close() }()

	broadScope := Scope{HumanAudience: true, IncludeHidden: true}
	restrictedCaller := req.Admits != nil || req.AdmitsDir != nil || req.facts.AdmitsDir != nil || req.Boundary.Path != nil || req.Scope != broadScope
	subtree := req.SubtreePrefix

	if catalogClean {
		// Pinned clean catalog supplies the complete regular-file population without a tree walk.
		workcount.For("catalog_declaration_catalog_discoveries").Add(store.rootID, 1)
		broadFiles, err = cleanIdx.DiscoverFiles(ctx)
		if err != nil {
			return DeclarationResult{}, err
		}
	} else {
		treeWalks = 1
		declTreeWalks.Add(store.rootID, 1)
		skipRegularLstat := meta.totalFiles == 0
		broadFiles, discoveryErrors, discoveryIncomplete, incompleteReasons, skippedByAdmits, req.SubtreePrefix, err = discoverFilesFromRoot(
			ctx, osRoot, opener, subtree, admit, m.stampOf, skipRegularLstat,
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
		// and req.Admits for every returned file.
		for _, f := range broadFiles {
			broadSet[f.Path] = struct{}{}
			admittedSet[f.Path] = struct{}{}
		}
	}

	dirty := store.snapshotDirty()
	state := reconciled{revision: meta.revision, incomplete: discoveryIncomplete, reasons: incompleteReasons}
	var scan scanFiles
	state, scan, err = m.reconcileStore(
		ctx, db, store, osRoot, opener, req, parserVersion,
		admit, catalogClean, restrictedCaller,
		broadFiles, broadSet, admittedSet, dirty, state,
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

	if len(state.unread) > 0 {
		req.facts.unread = filefacts.NewUnread(len(admittedSet), unreadPaths(state.unread, req.facts.Drafts))
	}
	var res DeclarationResult
	for {
		res, err = finalizeResult(
			ctx, db, store, req, parserVersion, state, len(broadFiles),
			admittedSet, discoveryErrors, false, admit,
		)
		if !errors.Is(err, filefacts.ErrUnread) {
			break
		}
		if err = state.readNext(ctx, stored(osRoot, opener, m, req), req.facts.unread, scan); err != nil {
			break
		}
	}
	res.TreeWalks = treeWalks
	countFiles(store, res)
	if err != nil {
		return res, err
	}

	if req.SubtreePrefix == "." && !restrictedCaller {
		store.settleAbsentPaths(broadSet, discoveryErrors, verifiedSeq)
	}
	if !state.incomplete && len(state.unread) == 0 {
		var clean []string
		for p := range admittedSet {
			if dirty.requiredSeq(p) > dirty.verifiedSeq(p) {
				clean = append(clean, p)
			}
		}
		store.markPathsCleaned(clean, verifiedSeq)
	}
	if req.SubtreePrefix == "." && proof.valid() && !req.WarmOnly && !state.incomplete && len(state.unread) == 0 &&
		!m.isRootFenced(req.ProjectID, store.rootPath) {
		complete := !skippedByAdmits
		if catalogClean {
			complete = req.Admits == nil && req.AdmitsDir == nil && req.facts.AdmitsDir == nil || len(admittedSet) == len(broadSet)
		}
		if (complete || req.facts.AdmitsKey != "") && currentProof(ctx, req, cleanIdx) == proof {
			var owed []string
			if res.Retry || len(req.Drafts) > 0 {
				issues, err := loadFileIssues(ctx, db)
				if err != nil {
					return DeclarationResult{}, err
				}
				for _, item := range issues {
					if item.state == DeclarationStateError {
						owed = append(owed, item.path)
					}
				}
			}
			store.recordCoverage(coverageSnapshot{
				proof: proof, parserVersion: parserVersion, revision: state.revision, verifiedSeq: verifiedSeq,
				verifiedScope: req.Scope.Mask(), admitsKey: req.facts.AdmitsKey, owedReads: owed,
			})
		}
	}
	return res, nil
}

func countFiles(store *Store, res DeclarationResult) {
	declFilesScanned.Add(store.rootID, int64(res.FilesScanned))
	declFilesReused.Add(store.rootID, int64(res.FilesReused))
}

// reconciled is how far the stored rows match the files that were found.
type reconciled struct {
	revision        uint64
	scanned, reused int
	// unpublished names the files that changed while they were scanned.
	unpublished []DeclarationFileError
	// unread are the files whose facts a question goes without unless it asks.
	unread []DiscoveredFile
	// unscanned means that another scan would settle more files.
	unscanned  bool
	incomplete bool
	reasons    []IncompleteReason
}

func (r *reconciled) leaveUnscanned(reasons ...IncompleteReason) {
	r.unscanned, r.incomplete = true, true
	for _, reason := range reasons {
		r.reasons = appendUniqueReason(r.reasons, reason)
	}
}

// scanFiles reads files and stores what they declare.
type scanFiles func(ctx context.Context, state *reconciled, files []DiscoveredFile) error

// A draft already answers the question. The disk version is still owed by
// the background scan, so the store cannot claim coverage for it.
func unreadPaths(files []DiscoveredFile, drafts map[string][]byte) []string {
	paths := make([]string, 0, len(files))
	for _, f := range files {
		if _, edited := drafts[f.Path]; !edited {
			paths = append(paths, f.Path)
		}
	}
	return paths
}

// readNext reads the files that the last answer asked for.
func (r *reconciled) readNext(ctx context.Context, rows persistedRows, unread *filefacts.Unread, scan scanFiles) error {
	next := unread.Next(func(paths []string, of map[string]bool) map[string]map[string]bool {
		return rows.wordsIn(ctx, paths, of)
	})
	if err := ctx.Err(); err != nil {
		return err
	}
	var files []DiscoveredFile
	r.unread = slices.DeleteFunc(r.unread, func(f DiscoveredFile) bool {
		_, asked := slices.BinarySearch(next, f.Path)
		if asked {
			files = append(files, f)
		}
		return asked
	})
	return scan(ctx, r, files)
}

func stored(osRoot *os.Root, opener *rootFileOpener, m *Manager, req Query) persistedRows {
	return persistedRows{osRoot: osRoot, opener: opener, stampOf: m.stampOf, floorOf: m.changeFloor, keepFailures: req.keepsFailures(), maxFileBytes: req.MaxFileBytes}
}

func (m *Manager) reconcileStore(
	ctx context.Context,
	db *sql.DB,
	store *Store,
	osRoot *os.Root,
	opener *rootFileOpener,
	req Query,
	parserVersion string,
	admit admission,
	catalogClean bool,
	restrictedCaller bool,
	broadFiles []DiscoveredFile,
	broadSet map[string]struct{},
	admittedSet map[string]struct{},
	dirty dirtySnapshot,
	state reconciled,
) (reconciled, scanFiles, error) {
	existing, maxGen, err := loadFiles(ctx, db)
	if err != nil {
		return state, nil, err
	}
	store.syncGenFloor(maxGen)
	scanGen := store.nextGeneration()

	tombstones := computeTombstones(osRoot, existing, broadSet, restrictedCaller, catalogClean, admit)
	if len(tombstones) > 0 && !req.WarmOnly {
		if store.IsRetired() || m.isRootFenced(req.ProjectID, store.rootPath) {
			return state, nil, pagedview.ErrExpired
		}
		store.writeMu.Lock()
		rev, published, tErr := applyUpdates(ctx, db, parserVersion, scanGen, nil, tombstones, false)
		store.writeMu.Unlock()
		if tErr != nil {
			return state, nil, tErr
		}
		state.revision = rev
		for _, p := range published {
			delete(existing, p)
		}
	}

	rows := stored(osRoot, opener, m, req)
	rows.dirty = dirty
	stale, reused, settled, err := partitionStaleFiles(ctx, rows, broadFiles, admittedSet, existing, parserVersion, boundedWorkers(req.BackgroundWarm))
	if err != nil {
		return state, nil, err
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

	fresh := len(existing) == 0
	scan := func(ctx context.Context, state *reconciled, files []DiscoveredFile) error {
		if len(files) == 0 {
			return nil
		}
		batchSize := defaultDeclForegroundBatchSize
		if req.BackgroundWarm {
			batchSize = 16
		}
		scanned, rev, pubErrs, pubReasons, err := scanBatches(
			ctx, m, store, db, rows, admit, parserVersion, scanGen, fresh,
			req.Extractor, files, batchSize, req.BackgroundWarm,
		)
		fresh = false
		state.scanned += scanned
		state.unpublished = append(state.unpublished, pubErrs...)
		if rev > 0 {
			state.revision = rev
		}
		if len(pubErrs) > 0 {
			state.leaveUnscanned(pubReasons...)
		}
		return err
	}
	if req.WarmOnly {
		if len(stale) > 0 || len(tombstones) > 0 {
			state.leaveUnscanned(ReasonUncovered)
		}
		return state, scan, nil
	}
	if most := req.facts.MaxUnread; most > 0 && len(stale) > most {
		state.unread = stale
		return state, scan, nil
	}
	return state, scan, scan(ctx, &state, stale)
}

// partitionStaleFiles splits the admitted files into those to scan again and a
// count of those whose stored rows still hold. It also returns the provisional
// rows that can now settle.
func partitionStaleFiles(
	ctx context.Context,
	stored persistedRows,
	broadFiles []DiscoveredFile,
	admittedSet map[string]struct{},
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
		rec := existing[f.Path]
		if rec.parserVersion != parserVersion {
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
	restrictedCaller bool,
	catalogClean bool,
	admit admission,
) []string {
	var tombstones []string
	for p := range existing {
		if _, ok := broadSet[p]; ok || restrictedCaller && !admit.file(p) {
			continue
		}
		if catalogClean {
			tombstones = append(tombstones, p)
			continue
		}
		if noLongerFile(osRoot, p) {
			tombstones = append(tombstones, p)
		}
	}
	return tombstones
}

// noLongerFile reports that no regular file stands at relPath any more: it is
// gone, or a link, a folder or another entry took its place or that of a folder
// above it. A failure to look says nothing.
func noLongerFile(osRoot *os.Root, relPath string) bool {
	info, err := osRoot.Lstat(filepath.FromSlash(relPath))
	if errors.Is(err, os.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
		return true
	}
	// Lstat follows a link above the file, and fails below anything but a folder.
	for dir := path.Dir(relPath); dir != "."; dir = path.Dir(dir) {
		info, err := osRoot.Lstat(filepath.FromSlash(dir))
		if errors.Is(err, os.ErrNotExist) || err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

func (r *DeclarationResult) addFileIssue(relPath string, state DeclarationState, msg string) {
	var reason IncompleteReason
	switch state {
	case DeclarationStateComplete, DeclarationStateEmpty:
		return
	case DeclarationStatePartial:
		reason = ReasonPartlyRead
	case DeclarationStateError:
		reason = ReasonParseOrReadError
		r.Retry = true
	case DeclarationStateOversized:
		reason = ReasonFileOversized
	}
	r.addError(relPath, state, msg, reason)
}

func (r *DeclarationResult) addError(relPath string, state DeclarationState, msg string, reason IncompleteReason) {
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
	parserVersion string,
	state reconciled,
	metaTotalFiles int,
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

	shadowed := func(p string) bool {
		_, edited := req.Drafts[p]
		return edited || !PathInSubtree(p, req.SubtreePrefix)
	}
	if fastWarmPath {
		// O(1) file count from decl_meta + partial-index scan of ONLY errored/oversized
		// files, so the whole decl_files table is never read here.
		result.FilesReused = max(0, metaTotalFiles-state.scanned)
		issues, err := loadFileIssues(ctx, db)
		if err != nil {
			return DeclarationResult{}, err
		}
		for _, item := range issues {
			if shadowed(item.path) || !admit.file(item.path) {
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
			if _, reported := outdated[p]; reported || shadowed(p) || req.facts.unread.Has(p) {
				continue
			}
			rec, ok := existing[p]
			if !ok {
				result.Unscanned = true
				if req.WarmOnly {
					continue
				}
				result.addError(p, DeclarationStateError, "not scanned", ReasonUncoveredFile)
				continue
			}
			result.addFileIssue(p, rec.state, rec.errorMsg)
		}
	}

	keep := func(relPath string) bool {
		_, old := outdated[relPath]
		return !old && !shadowed(relPath) && admit.file(relPath)
	}
	if req.facts.read != nil {
		return result, readFacts(ctx, db, req.facts, req.Extractor, state.incomplete || len(discoveryErrors) > 0, func(relPath string) bool {
			_, listed := admittedSet[relPath]
			return (admittedSet == nil || listed) && keep(relPath)
		}, admit.file)
	}
	if req.BackgroundWarm {
		result.Rows = []DeclarationRow{}
		return result, nil
	}
	persistedRows, examined, subseqSteps, err := queryPersisted(ctx, db, req, keep)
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
			if fe.State == DeclarationStatePartial {
				continue
			}
			failedPaths[fe.Path] = struct{}{}
		}
		if len(failedPaths) > 0 {
			filtered := rows[:0]
			for _, r := range rows {
				if _, failed := failedPaths[r.Path]; failed {
					continue
				}
				filtered = append(filtered, r)
			}
			rows = filtered
		}
	}

	for _, p := range slices.Sorted(maps.Keys(req.Drafts)) {
		if !PathInSubtree(p, req.SubtreePrefix) || !admit.file(p) {
			continue
		}
		ext := req.Extractor.ExtractDeclarations(ctx, p, req.Drafts[p])
		if err := ctx.Err(); err != nil {
			return DeclarationResult{}, err
		}
		status, msg := ext.outcome()
		if ext.Err != nil {
			result.addError(p, status, msg, ReasonDraftParseError)
			if !ext.Final {
				continue
			}
		}
		for _, row := range buildExtractedRows(p, "draft", ext.Declarations) {
			if !matchesFilter(row, req) {
				continue
			}
			if req.RowBudget != nil {
				if err := req.RowBudget(DeclarationRowBytes(row)); err != nil {
					return DeclarationResult{}, err
				}
			}
			rows = append(rows, row)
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

func (m *Manager) revalidateCoverage(ctx context.Context, db *sql.DB, store *Store, req Query, idx CleanIndex, proof coverageProof, meta metaRecord, seq uint64) bool {
	current, err := readMeta(ctx, db)
	if err != nil || current.parserVersion != meta.parserVersion || current.revision != meta.revision ||
		currentProof(ctx, req, idx) != proof || m.isRootFenced(req.ProjectID, store.rootPath) {
		return false
	}
	verified, _, _, ok := store.matchesCoverage(proof, current, req)
	return ok && verified == seq
}
