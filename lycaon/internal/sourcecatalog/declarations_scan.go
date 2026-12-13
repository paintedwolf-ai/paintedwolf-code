package sourcecatalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/workcount"
)

// maxDeclarationFileBytes bounds single-file reads during declaration scanning.
const maxDeclarationFileBytes int64 = 4 << 20

type declDiscoveredFile struct {
	path        string
	revisionKey string
	size        int64
}

func makeDeclRevisionKey(size int64, modTime time.Time, mode uint32) string {
	return fmt.Sprintf("%d:%d:%x", size, modTime.UnixNano(), mode)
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
			ProjectID: projectID,
			Root:      store.root,
			Scope:     scope,
			Extractor: extractor,
		})
	}()
}

// EnumerateDeclarations returns verified source declarations for req.Root,
// warming missing or stale files in cancellable bounded batches, overlaying
// session-scoped unsaved drafts without writing them to shared storage, and
// returning rows in canonical readtags order without interactive caps.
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

	parserVersion := extractor.ParserVersion()
	if parserVersion == "" {
		parserVersion = "v1"
	}
	if req.WarmOnly {
		if _, statErr := os.Stat(store.file); errors.Is(statErr, os.ErrNotExist) {
			return DeclarationResult{
				Rows:          []DeclarationRow{},
				Incomplete:    true,
				ParserVersion: parserVersion,
			}, nil
		}
	}
	subtree := normalizeDir(req.SubtreePrefix)
	drafts := normalizeDraftOverlay(req.Drafts)
	draftPaths := make(map[string]struct{}, len(drafts))
	for p := range drafts {
		draftPaths[p] = struct{}{}
	}

	allFiles, err := c.discoverDeclarationFiles(ctx, store, req.Scope, subtree)
	if err != nil {
		return DeclarationResult{}, err
	}
	admittedFiles := make([]declDiscoveredFile, 0, len(allFiles))
	allSet := make(map[string]struct{}, len(allFiles))
	admittedSet := make(map[string]struct{}, len(allFiles))
	for _, f := range allFiles {
		allSet[f.path] = struct{}{}
		if req.Admits != nil && !req.Admits(f.path) {
			continue
		}
		admittedFiles = append(admittedFiles, f)
		admittedSet[f.path] = struct{}{}
	}

	db, err := openDeclarationDB(ctx, store.file)
	if err != nil {
		return DeclarationResult{}, err
	}
	defer func() { _ = db.Close() }()

	store.writeMu.Lock()
	revision, _, err := ensureDeclarationParserVersion(ctx, db, parserVersion)
	store.writeMu.Unlock()
	if err != nil {
		return DeclarationResult{}, err
	}

	dirtyAll, dirtyPaths := store.takeDirty()
	existing, err := loadDeclFiles(ctx, db)
	if err != nil {
		return DeclarationResult{}, err
	}

	// Compute tombstones for deleted/renamed files within this subtree.
	var tombstones []string
	for p := range existing {
		if !pathInSubtree(p, subtree) {
			continue
		}
		if _, ok := allSet[p]; !ok {
			tombstones = append(tombstones, p)
		}
	}
	if len(tombstones) > 0 && !req.WarmOnly {
		store.writeMu.Lock()
		rev, err := applyDeclUpdates(ctx, db, parserVersion, nil, tombstones)
		store.writeMu.Unlock()
		if err != nil {
			return DeclarationResult{}, err
		}
		revision = rev
		for _, p := range tombstones {
			delete(existing, p)
		}
	}

	// Partition admitted disk files into reused vs stale/missing.
	var stale []declDiscoveredFile
	reused := 0
	for _, f := range admittedFiles {
		if _, shadowed := draftPaths[f.path]; shadowed {
			continue
		}
		rec, ok := existing[f.path]
		_, isDirty := dirtyPaths[f.path]
		if ok && !dirtyAll && !isDirty && rec.revisionKey == f.revisionKey && rec.parserVersion == parserVersion {
			reused++
			continue
		}
		stale = append(stale, f)
	}

	result := DeclarationResult{
		FilesReused:   reused,
		ParserVersion: parserVersion,
		Revision:      revision,
	}

	if req.WarmOnly {
		if len(stale) > 0 || len(tombstones) > 0 {
			result.Incomplete = true
		}
	} else if len(stale) > 0 {
		batchSize := req.MaxFilesPerBatch
		if batchSize <= 0 {
			batchSize = defaultDeclBatchSize
		}
		scanned, rev, scanErr := scanDeclarationBatches(ctx, store, db, parserVersion, extractor, stale, batchSize)
		result.FilesScanned = scanned
		if rev > 0 {
			result.Revision = rev
		}
		if scanErr != nil {
			return result, scanErr
		}
		// Reload file states after scanning to capture any newly recorded errors.
		existing, err = loadDeclFiles(ctx, db)
		if err != nil {
			return result, err
		}
	}

	if result.FilesScanned > 0 {
		declFilesScanned.Add(store.root.ID, int64(result.FilesScanned))
	}
	if result.FilesReused > 0 {
		declFilesReused.Add(store.root.ID, int64(result.FilesReused))
	}

	// Collect persisted error diagnostics for admitted non-shadowed files.
	for _, f := range admittedFiles {
		if _, shadowed := draftPaths[f.path]; shadowed {
			continue
		}
		rec, ok := existing[f.path]
		if !ok {
			result.Incomplete = true
			continue
		}
		if rec.state == DeclarationStateError {
			result.Incomplete = true
			result.FilesErrored++
			result.Errors = append(result.Errors, DeclarationFileError{
				Path:  f.path,
				Error: rec.errorMsg,
			})
		}
	}

	persistedRows, examined, err := queryPersistedDeclarations(ctx, db, req, draftPaths, subtree)
	if err != nil {
		return result, err
	}
	result.RowsExamined = examined
	if examined > 0 {
		declRowsExamined.Add(store.root.ID, examined)
	}

	// Filter persisted rows against current admittedSet when WarmOnly skipped tombstones.
	rows := persistedRows[:0]
	for _, r := range persistedRows {
		if _, ok := admittedSet[r.Path]; !ok {
			continue
		}
		rows = append(rows, r)
	}

	// Overlay session-scoped unsaved drafts on the fly without writing to SQLite.
	if len(drafts) > 0 {
		draftKeys := make([]string, 0, len(drafts))
		for p := range drafts {
			draftKeys = append(draftKeys, p)
		}
		sort.Strings(draftKeys)
		for _, relPath := range draftKeys {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			if !pathInSubtree(relPath, subtree) {
				continue
			}
			if req.Admits != nil && !req.Admits(relPath) {
				continue
			}
			ext := extractor.ExtractDeclarations(ctx, relPath, drafts[relPath])
			if err := ctx.Err(); err != nil {
				return result, err
			}
			if ext.Err != nil || ext.Partial {
				msg := "partial or failed parse"
				if ext.Err != nil {
					msg = ext.Err.Error()
				}
				result.Incomplete = true
				result.FilesErrored++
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
					rows = append(rows, row)
				}
			}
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

// scanDeclarationBatches scans stale files in bounded batches, committing each
// batch atomically so completed per-file work survives cancellation.
func scanDeclarationBatches(
	ctx context.Context,
	store *declarationStore,
	db *sql.DB,
	parserVersion string,
	extractor DeclarationExtractor,
	stale []declDiscoveredFile,
	batchSize int,
) (int, uint64, error) {
	scanned := 0
	var lastRev uint64

	for start := 0; start < len(stale); start += batchSize {
		if err := ctx.Err(); err != nil {
			return scanned, lastRev, err
		}
		end := min(start+batchSize, len(stale))
		chunk := stale[start:end]

		// Re-check persisted file records so concurrent scanners share completed work.
		currentFiles, err := loadDeclFiles(ctx, db)
		if err != nil {
			return scanned, lastRev, err
		}

		updates := make([]declFileUpdate, 0, len(chunk))
		var cancelErr error
		for _, f := range chunk {
			if err := ctx.Err(); err != nil {
				cancelErr = err
				break
			}
			if rec, ok := currentFiles[f.path]; ok && rec.revisionKey == f.revisionKey && rec.parserVersion == parserVersion {
				continue
			}
			u := scanOneDeclarationFile(ctx, store.root.Path, f, extractor)
			if err := ctx.Err(); err != nil {
				cancelErr = err
				break
			}
			updates = append(updates, u)
			scanned++
		}

		if len(updates) > 0 {
			// Retain all completed per-file work even if cancellation fired mid-batch.
			commitCtx := context.WithoutCancel(ctx)
			store.writeMu.Lock()
			rev, commitErr := applyDeclUpdates(commitCtx, db, parserVersion, updates, nil)
			store.writeMu.Unlock()
			if commitErr != nil {
				return scanned, lastRev, commitErr
			}
			lastRev = rev
		}
		if cancelErr != nil {
			return scanned, lastRev, cancelErr
		}
	}
	return scanned, lastRev, nil
}

func scanOneDeclarationFile(ctx context.Context, rootPath string, f declDiscoveredFile, extractor DeclarationExtractor) declFileUpdate {
	if f.size > maxDeclarationFileBytes {
		return declFileUpdate{
			path:        f.path,
			revisionKey: f.revisionKey,
			state:       DeclarationStateEmpty,
		}
	}
	absPath := filepath.Join(rootPath, filepath.FromSlash(f.path))
	data, err := os.ReadFile(absPath)
	if err != nil {
		return declFileUpdate{
			path:        f.path,
			revisionKey: f.revisionKey,
			state:       DeclarationStateError,
			errorMsg:    err.Error(),
		}
	}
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
			path:        f.path,
			revisionKey: f.revisionKey,
			state:       DeclarationStateError,
			errorMsg:    msg,
		}
	}
	if !ext.Supported || len(ext.Declarations) == 0 {
		return declFileUpdate{
			path:        f.path,
			revisionKey: f.revisionKey,
			state:       DeclarationStateEmpty,
		}
	}
	rows := make([]DeclarationRow, 0, len(ext.Declarations))
	for i, d := range ext.Declarations {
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
			Path:        f.path,
			Line:        d.Line,
			Ordinal:     ord,
			RevisionKey: f.revisionKey,
		})
	}
	if len(rows) == 0 {
		return declFileUpdate{
			path:        f.path,
			revisionKey: f.revisionKey,
			state:       DeclarationStateEmpty,
		}
	}
	return declFileUpdate{
		path:        f.path,
		revisionKey: f.revisionKey,
		state:       DeclarationStateComplete,
		rows:        rows,
	}
}

// discoverDeclarationFiles lists regular files under root/subtree respecting
// scope visibility, VCS/metadata exclusions, and walk policy boundaries.
// It uses only directory listings / stat metadata and opens zero file contents.
func (c *TreeStores) discoverDeclarationFiles(ctx context.Context, store *declarationStore, scope FileScope, subtree string) ([]declDiscoveredFile, error) {
	policy := c.policyFor(ctx, store.root.Path).forRoot(store.root)
	startDir := store.root.Path
	if subtree != "" && subtree != "." {
		startDir = filepath.Join(store.root.Path, filepath.FromSlash(subtree))
	}
	info, err := os.Lstat(startDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if !info.IsDir() {
		if info.Mode().IsRegular() {
			rel := normalizeDeclRelPath(subtree)
			if rel != "" && declarationPathAdmitted(rel, scope, policy) {
				return []declDiscoveredFile{{
					path:        rel,
					revisionKey: makeDeclRevisionKey(info.Size(), info.ModTime(), uint32(info.Mode())),
					size:        info.Size(),
				}}, nil
			}
		}
		return nil, nil
	}

	var out []declDiscoveredFile
	err = filepath.WalkDir(startDir, func(abs string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			// Skip unreadable entries during discovery; explicit file reads report errors.
			return nil
		}
		relFS, err := filepath.Rel(store.root.Path, abs)
		if err != nil {
			return nil
		}
		rel := filepath.ToSlash(relFS)
		if rel == "." {
			return nil
		}
		isDir := d.IsDir()
		if isDir {
			if skippedIndexPath(rel) || policy.boundaryPath(rel, true) != "" {
				return filepath.SkipDir
			}
			if scope.Audience != HumanAudience && agentMetadataPath(rel) {
				return filepath.SkipDir
			}
			if !scope.IncludeHidden && hiddenIndexPath(rel) {
				return filepath.SkipDir
			}
			return nil
		}
		// Never follow symlinks when populating the shared declaration inventory.
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if !declarationPathAdmitted(rel, scope, policy) {
			return nil
		}
		fi, err := d.Info()
		if err != nil || !fi.Mode().IsRegular() {
			return nil
		}
		out = append(out, declDiscoveredFile{
			path:        rel,
			revisionKey: makeDeclRevisionKey(fi.Size(), fi.ModTime(), uint32(fi.Mode())),
			size:        fi.Size(),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out, nil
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
