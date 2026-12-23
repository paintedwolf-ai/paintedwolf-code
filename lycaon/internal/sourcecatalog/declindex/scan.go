package declindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/pagedview"
)

const (
	// maxDeclarationFileBytes bounds single-file reads during declaration scanning.
	maxDeclarationFileBytes int64 = 4 << 20
	// defaultDeclForegroundBatchSize bounds per-transaction batching on foreground scans.
	defaultDeclForegroundBatchSize = 512
)

// declRevisionMatches compares a stored full revision_key
// (size:mtime:ctime:mode:dev:ino) against a non-catalog-only discovered file.
// Catalog-only entries carry only a (size:mtime:) prefix and must be verified
// against live Lstat metadata before reuse.
func declRevisionMatches(stored string, f DiscoveredFile) bool {
	if f.CatalogMetaOnly {
		return false
	}
	return stored == f.RevisionKey
}

// scanBatches scans stale files in bounded batches using root-relative held
// reads, enforcing the read-time byte ceiling, pre-publish identity/revision/authority
// rechecks, and monotonic write_gen commits so completed per-file work survives cancellation.
func scanBatches(
	ctx context.Context,
	m *Manager,
	store *Store,
	osRoot *os.Root,
	opener *rootFileOpener,
	db *sql.DB,
	parserVersion string,
	scanGen uint64,
	verifiedSeq uint64,
	existingEmpty bool,
	boundary BoundaryFunc,
	scope Scope,
	admits func(string) bool,
	admitsDir func(string) bool,
	extractor DeclarationExtractor,
	stale []DiscoveredFile,
	batchSize int,
	maxBytes int64,
	backgroundWarm bool,
) (int, uint64, []DeclarationFileError, []string, error) {
	scanned := 0
	var lastRev uint64
	var pubErrors []DeclarationFileError
	var pubReasons []string

	scanWorkers := 1
	recheckWorkers := 1
	if !backgroundWarm {
		recheckWorkers = min(max(runtime.GOMAXPROCS(0), 1), 16)
		if ce, ok := extractor.(ConcurrentDeclarationExtractor); ok && ce.ConcurrentSafe() {
			scanWorkers = recheckWorkers
		}
	}

	publishChunk := func(updates []fileUpdate) error {
		if len(updates) == 0 {
			return nil
		}
		if hook := store.beforePublish; hook != nil {
			paths := make([]string, len(updates))
			for i, u := range updates {
				paths[i] = u.path
			}
			hook(paths)
		}

		// Pre-publish retirement/detach check.
		if store.IsRetired() || m.isRootFenced(store.projectID, store.rootPath) {
			return pagedview.ErrExpired
		}

		// Pre-publish identity, revision, content, and authority recheck for each completed file.
		verified, chunkPubErrs, chunkPubReasons := recheckChunk(
			osRoot, opener, updates, boundary, scope, admits, admitsDir, m.pathAllowed, m.stampOf, maxBytes, recheckWorkers,
		)
		pubErrors = append(pubErrors, chunkPubErrs...)
		for _, r := range chunkPubReasons {
			pubReasons = appendUniqueReason(pubReasons, r)
		}

		if len(verified) == 0 {
			return nil
		}
		for i := range verified {
			verified[i].verifiedBy = store.seqOwner
		}
		commitCtx := context.WithoutCancel(ctx)
		store.writeMu.Lock()
		if store.IsRetired() || m.isRootFenced(store.projectID, store.rootPath) {
			store.writeMu.Unlock()
			return pagedview.ErrExpired
		}
		fastInsert := existingEmpty && store.genSeq.Load() == scanGen
		rev, published, commitErr := applyUpdates(commitCtx, db, parserVersion, scanGen, verified, nil, fastInsert)
		store.writeMu.Unlock()
		if commitErr != nil {
			return commitErr
		}
		lastRev = rev
		store.markPathsCleaned(published, verifiedSeq)
		return nil
	}

	// Overlap one completed batch's pre-publish recheck and SQLite commit with
	// the next batch's parallel file scan, preserving strict batch order,
	// writeMu serialization, retirement/fencing checks, and cancellation recovery.
	usePipeline := existingEmpty && !backgroundWarm && store.beforePublish == nil && len(stale) > batchSize
	var (
		pubCh     chan []fileUpdate
		pubDone   chan error
		pubFailed atomic.Bool
	)
	if usePipeline {
		pubCh = make(chan []fileUpdate, 1)
		pubDone = make(chan error, 1)
		go func() {
			var firstErr error
			for updates := range pubCh {
				if firstErr != nil {
					continue
				}
				if err := publishChunk(updates); err != nil {
					firstErr = err
					pubFailed.Store(true)
				}
			}
			pubDone <- firstErr
		}()
	}
	finishPipeline := func(scanErr error) (int, uint64, []DeclarationFileError, []string, error) {
		if usePipeline {
			close(pubCh)
			if pubErr := <-pubDone; pubErr != nil {
				return scanned, lastRev, pubErrors, pubReasons, pubErr
			}
		}
		return scanned, lastRev, pubErrors, pubReasons, scanErr
	}

	for start := 0; start < len(stale); start += batchSize {
		if pubFailed.Load() {
			return finishPipeline(nil)
		}
		if err := ctx.Err(); err != nil {
			return finishPipeline(err)
		}
		end := min(start+batchSize, len(stale))
		chunk := stale[start:end]

		var currentFiles map[string]fileRecord
		if !existingEmpty || store.genSeq.Load() != scanGen {
			chunkPaths := make([]string, len(chunk))
			for i, f := range chunk {
				chunkPaths[i] = f.Path
			}
			var err error
			currentFiles, err = loadFilesForPaths(ctx, db, store.seqOwner, chunkPaths)
			if err != nil {
				return finishPipeline(err)
			}
		}

		updates, chunkScanned, cancelErr := scanChunk(
			ctx, osRoot, opener, chunk, currentFiles, parserVersion, verifiedSeq, scanGen, maxBytes, extractor, m.stampOf, scanWorkers,
		)
		scanned += chunkScanned

		if len(updates) > 0 {
			if usePipeline {
				pubCh <- updates
			} else if err := publishChunk(updates); err != nil {
				return scanned, lastRev, pubErrors, pubReasons, err
			}
		}
		if cancelErr != nil {
			return finishPipeline(cancelErr)
		}
		if backgroundWarm && end < len(stale) {
			if err := waitBackgroundYield(ctx); err != nil {
				return scanned, lastRev, pubErrors, pubReasons, err
			}
		}
	}
	return finishPipeline(nil)
}

func waitBackgroundYield(ctx context.Context) error {
	timer := time.NewTimer(2 * time.Millisecond)
	select {
	case <-ctx.Done():
		timer.Stop()
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func scanChunk(
	ctx context.Context,
	osRoot *os.Root,
	opener *rootFileOpener,
	chunk []DiscoveredFile,
	currentFiles map[string]fileRecord,
	parserVersion string,
	verifiedSeq uint64,
	scanGen uint64,
	maxBytes int64,
	extractor DeclarationExtractor,
	stampOf func(os.FileInfo) FileStamp,
	workers int,
) ([]fileUpdate, int, error) {
	canSkipCurrent := func(f DiscoveredFile) bool {
		rec, ok := currentFiles[f.Path]
		if !ok || rec.parserVersion != parserVersion || rec.verifiedSeq < verifiedSeq || !declRevisionMatches(rec.revisionKey, f) {
			return false
		}
		if rec.state == DeclarationStateOversized {
			return stillOversized(osRoot, opener, f, rec, stampOf, maxBytes)
		}
		if f.ContentSHA256 != "" {
			return rec.contentSHA256 != "" && rec.contentSHA256 == f.ContentSHA256
		}
		return fileMatchesPersistedDigest(osRoot, opener, f.Path, rec.revisionKey, rec.contentSHA256, stampOf, maxBytes)
	}
	if workers <= 1 || len(chunk) <= 1 {
		updates := make([]fileUpdate, 0, len(chunk))
		scanned := 0
		for _, f := range chunk {
			if err := ctx.Err(); err != nil {
				return updates, scanned, err
			}
			if canSkipCurrent(f) {
				continue
			}
			u := scanOneFile(ctx, osRoot, opener, f, extractor, stampOf, verifiedSeq, scanGen, maxBytes)
			if err := ctx.Err(); err != nil {
				return updates, scanned, err
			}
			updates = append(updates, u)
			scanned++
		}
		return updates, scanned, nil
	}

	slots := make([]fileUpdate, len(chunk))
	present := make([]bool, len(chunk))
	var nextIdx atomic.Int64
	workerCount := min(workers, len(chunk))
	var wg sync.WaitGroup
	wg.Add(workerCount)
	for range workerCount {
		go func() {
			defer wg.Done()
			for {
				if ctx.Err() != nil {
					return
				}
				i := int(nextIdx.Add(1) - 1)
				if i >= len(chunk) {
					return
				}
				f := chunk[i]
				if canSkipCurrent(f) {
					continue
				}
				u := scanOneFile(ctx, osRoot, opener, f, extractor, stampOf, verifiedSeq, scanGen, maxBytes)
				if ctx.Err() != nil {
					return
				}
				slots[i] = u
				present[i] = true
			}
		}()
	}
	wg.Wait()

	updates := make([]fileUpdate, 0, len(chunk))
	for i := range chunk {
		if present[i] {
			updates = append(updates, slots[i])
		}
	}
	return updates, len(updates), ctx.Err()
}

func recheckChunk(
	osRoot *os.Root,
	opener *rootFileOpener,
	updates []fileUpdate,
	boundary BoundaryFunc,
	scope Scope,
	admits func(string) bool,
	admitsDir func(string) bool,
	pathAllowed func(string, Scope) bool,
	stampOf func(os.FileInfo) FileStamp,
	maxBytes int64,
	workers int,
) ([]fileUpdate, []DeclarationFileError, []string) {
	// Always evaluate caller Admits/AdmitsDir callbacks sequentially on the
	// calling goroutine so custom callbacks never face unsynchronized concurrency.
	// Cache only immutable walkPolicy boundary checks per chunk; caller AdmitsDir
	// and Admits are always re-invoked in ancestor-first order so revocation
	// between siblings is respected and denied ancestors never expose child paths.
	recheckErrs := make([]error, len(updates))
	recheckReasons := make([]string, len(updates))
	fsIndexes := make([]int, 0, len(updates))
	boundaryCache := make(map[string]bool)
	for i, u := range updates {
		if u.openedInfo == nil || (u.state != DeclarationStateComplete && u.state != DeclarationStateEmpty) {
			continue
		}
		if !callerAdmitsFileWithBoundaryCache(u.path, scope, boundary, admits, admitsDir, pathAllowed, boundaryCache) {
			recheckReasons[i] = "authority_revoked"
			recheckErrs[i] = errors.New("path no longer admitted before publication")
			continue
		}
		fsIndexes = append(fsIndexes, i)
	}

	if workers <= 1 || len(fsIndexes) <= 1 {
		for _, idx := range fsIndexes {
			recheckReasons[idx], recheckErrs[idx] = recheckFileBeforePublish(osRoot, opener, updates[idx], stampOf, maxBytes)
		}
	} else {
		var nextIdx atomic.Int64
		workerCount := min(workers, len(fsIndexes))
		var wg sync.WaitGroup
		wg.Add(workerCount)
		for range workerCount {
			go func() {
				defer wg.Done()
				for {
					pos := int(nextIdx.Add(1) - 1)
					if pos >= len(fsIndexes) {
						return
					}
					idx := fsIndexes[pos]
					recheckReasons[idx], recheckErrs[idx] = recheckFileBeforePublish(osRoot, opener, updates[idx], stampOf, maxBytes)
				}
			}()
		}
		wg.Wait()
	}

	verified := make([]fileUpdate, 0, len(updates))
	var pubErrors []DeclarationFileError
	var pubReasons []string
	for i, u := range updates {
		if recheckErrs[i] != nil {
			pubErrors = append(pubErrors, DeclarationFileError{Path: u.path, Error: recheckErrs[i].Error()})
			pubReasons = appendUniqueReason(pubReasons, recheckReasons[i])
			continue
		}
		verified = append(verified, u)
	}
	return verified, pubErrors, pubReasons
}

// recheckFileBeforePublish validates that the file still has the exact same
// filesystem identity (no symlink replacement), unchanged revision (size, mtime,
// ctime), bounded authorized content digest, and read permission right before
// SQLite publication.
func recheckFileBeforePublish(osRoot *os.Root, opener *rootFileOpener, u fileUpdate, stampOf func(os.FileInfo) FileStamp, maxBytes int64) (string, error) {
	fsPath := filepath.FromSlash(u.path)
	lstatInfo, err := lstatInRoot(osRoot, opener, fsPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return "permission_denied", err
		}
		if isSymlinkOrEscapeErr(err) {
			return "symlink_or_nonregular", err
		}
		return "concurrent_modification", err
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return "symlink_or_nonregular", fmt.Errorf("file replaced by symlink or non-regular entry before publication: %s", u.path)
	}
	if !sameRootFile(u.openedInfo, lstatInfo) {
		return "concurrent_modification", fmt.Errorf("file identity changed before publication: %s", u.path)
	}
	// Re-open to verify read permission has not been revoked and validate
	// bounded content bytes on the held descriptor before SQLite publication.
	f, err := openRegularInRoot(osRoot, opener, fsPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return "permission_denied", err
		}
		if isSymlinkOrEscapeErr(err) {
			return "symlink_or_nonregular", err
		}
		return "concurrent_modification", err
	}
	defer func() { _ = f.Close() }()
	fInfo, statErr := f.Stat()
	if statErr != nil {
		return "concurrent_modification", statErr
	}
	if !fInfo.Mode().IsRegular() {
		return "symlink_or_nonregular", fmt.Errorf("reopened entry is not a regular file before publication: %s", u.path)
	}
	if !os.SameFile(u.openedInfo, fInfo) {
		return "concurrent_modification", fmt.Errorf("opened identity changed before publication: %s", u.path)
	}
	if reason, err := validateRecheckedMetadata(u.path, u.openedInfo, u.readBytes, lstatInfo, fInfo, stampOf); err != nil {
		return reason, err
	}
	if u.contentSHA256 == "" {
		return "concurrent_modification", fmt.Errorf("missing content digest before publication: %s", u.path)
	}
	limit := maxBytes
	if limit <= 0 {
		limit = maxDeclarationFileBytes
	}
	data, readErr := readFileBounded(f, fInfo.Size(), limit)
	if readErr != nil {
		return "concurrent_modification", readErr
	}
	if int64(len(data)) != u.readBytes || contentSHA256Hex(data) != u.contentSHA256 {
		return "concurrent_modification", fmt.Errorf("file content modified before publication: %s", u.path)
	}
	return "", nil
}

// validateRecheckedMetadata compares both the Lstat snapshot and the reopened
// file-descriptor Stat snapshot against the originally captured read size and
// stamp so a same-inode edit occurring between Lstat and f.Stat cannot publish
// stale declarations.
func validateRecheckedMetadata(
	path string,
	openedInfo os.FileInfo,
	readBytes int64,
	lstatInfo os.FileInfo,
	fInfo os.FileInfo,
	stampOf func(os.FileInfo) FileStamp,
) (string, error) {
	openedStamp := stampOf(openedInfo)
	if lstatInfo.Size() != readBytes || stampOf(lstatInfo) != openedStamp {
		return "concurrent_modification", fmt.Errorf("file modified before publication: %s", path)
	}
	if fInfo.Size() != readBytes || stampOf(fInfo) != openedStamp {
		return "concurrent_modification", fmt.Errorf("reopened file modified before publication: %s", path)
	}
	return "", nil
}

// scanOneFile performs a root-relative held read bounded by maxBytes, verifying
// non-symlink regular file identity and never certifying oversized or errored
// files as empty/complete.
func scanOneFile(
	ctx context.Context,
	osRoot *os.Root,
	opener *rootFileOpener,
	f DiscoveredFile,
	extractor DeclarationExtractor,
	stampOf func(os.FileInfo) FileStamp,
	verifiedSeq uint64,
	writeGen uint64,
	maxBytes int64,
) fileUpdate {
	fsPath := filepath.FromSlash(f.Path)
	lstatInfo, err := lstatInRoot(osRoot, opener, fsPath)
	if err != nil {
		return fileUpdate{
			path:        f.Path,
			revisionKey: f.RevisionKey,
			state:       DeclarationStateError,
			errorMsg:    err.Error(),
			verifiedSeq: verifiedSeq,
			writeGen:    writeGen,
		}
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return fileUpdate{
			path:        f.Path,
			revisionKey: FormatRevisionKey(lstatInfo, stampOf(lstatInfo)),
			state:       DeclarationStateError,
			errorMsg:    "symlink or non-regular file refused",
			verifiedSeq: verifiedSeq,
			writeGen:    writeGen,
		}
	}
	file, err := openRegularInRoot(osRoot, opener, fsPath)
	if err != nil {
		return fileUpdate{
			path:        f.Path,
			revisionKey: FormatRevisionKey(lstatInfo, stampOf(lstatInfo)),
			state:       DeclarationStateError,
			errorMsg:    err.Error(),
			verifiedSeq: verifiedSeq,
			writeGen:    writeGen,
		}
	}
	defer func() { _ = file.Close() }()

	openedInfo, err := file.Stat()
	if err != nil {
		return fileUpdate{
			path:        f.Path,
			revisionKey: FormatRevisionKey(lstatInfo, stampOf(lstatInfo)),
			state:       DeclarationStateError,
			errorMsg:    err.Error(),
			verifiedSeq: verifiedSeq,
			writeGen:    writeGen,
		}
	}
	openedStamp := stampOf(openedInfo)
	revKey := FormatRevisionKey(openedInfo, openedStamp)
	if !openedInfo.Mode().IsRegular() || !sameRootFile(lstatInfo, openedInfo) {
		return fileUpdate{
			path:        f.Path,
			revisionKey: revKey,
			state:       DeclarationStateError,
			errorMsg:    "file identity changed during open",
			verifiedSeq: verifiedSeq,
			writeGen:    writeGen,
		}
	}

	// Enforce read-time byte ceiling strictly on actual bytes read (guards against
	// files growing after stat) while pre-sizing from the opened stat size.
	data, err := readFileBounded(file, openedInfo.Size(), maxBytes)
	if err != nil {
		return fileUpdate{
			path:        f.Path,
			revisionKey: revKey,
			state:       DeclarationStateError,
			errorMsg:    err.Error(),
			verifiedSeq: verifiedSeq,
			writeGen:    writeGen,
		}
	}
	if int64(len(data)) > maxBytes {
		return fileUpdate{
			path:        f.Path,
			revisionKey: revKey,
			state:       DeclarationStateOversized,
			errorMsg:    fmt.Sprintf("file exceeds declaration byte ceiling (%d bytes)", maxBytes),
			verifiedSeq: verifiedSeq,
			writeGen:    writeGen,
		}
	}

	contentDigest := contentSHA256Hex(data)

	ext := extractor.ExtractDeclarations(ctx, f.Path, data)
	if ctx.Err() != nil {
		return fileUpdate{}
	}
	if ext.Err != nil || ext.Partial {
		msg := "partial or failed parse"
		if ext.Err != nil {
			msg = ext.Err.Error()
		}
		if !ext.Settled {
			contentDigest = ""
		}
		return fileUpdate{
			path:          f.Path,
			revisionKey:   revKey,
			contentSHA256: contentDigest,
			state:         DeclarationStateError,
			errorMsg:      msg,
			verifiedSeq:   verifiedSeq,
			writeGen:      writeGen,
		}
	}
	if !ext.Supported || len(ext.Declarations) == 0 {
		return fileUpdate{
			path:          f.Path,
			revisionKey:   revKey,
			contentSHA256: contentDigest,
			state:         DeclarationStateEmpty,
			verifiedSeq:   verifiedSeq,
			writeGen:      writeGen,
			openedInfo:    openedInfo,
			readBytes:     int64(len(data)),
		}
	}
	rows := buildExtractedRows(f.Path, revKey, ext.Declarations)
	if len(rows) == 0 {
		return fileUpdate{
			path:          f.Path,
			revisionKey:   revKey,
			contentSHA256: contentDigest,
			state:         DeclarationStateEmpty,
			verifiedSeq:   verifiedSeq,
			writeGen:      writeGen,
			openedInfo:    openedInfo,
			readBytes:     int64(len(data)),
		}
	}
	return fileUpdate{
		path:          f.Path,
		revisionKey:   revKey,
		contentSHA256: contentDigest,
		state:         DeclarationStateComplete,
		verifiedSeq:   verifiedSeq,
		writeGen:      writeGen,
		rows:          rows,
		openedInfo:    openedInfo,
		readBytes:     int64(len(data)),
	}
}

func buildExtractedRows(relPath, revKey string, decls []ExtractedDeclaration) []DeclarationRow {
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

func readFileBounded(file *os.File, sizeHint, maxBytes int64) ([]byte, error) {
	limit := maxBytes + 1
	capHint := int64(512)
	if sizeHint > 0 {
		capHint = min(sizeHint+1, limit)
	}
	buf := make([]byte, 0, capHint)
	r := io.LimitReader(file, limit)
	for {
		if len(buf) == cap(buf) {
			if int64(len(buf)) >= limit {
				return buf, nil
			}
			nextCap := min(int64(cap(buf))*2, limit)
			grown := make([]byte, len(buf), nextCap)
			copy(grown, buf)
			buf = grown
		}
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err != nil {
			if errors.Is(err, io.EOF) {
				return buf, nil
			}
			return nil, err
		}
	}
}
