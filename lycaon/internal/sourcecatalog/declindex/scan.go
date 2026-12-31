package declindex

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/tsparse"
)

const (
	// MaxFileBytes bounds the read of one file. A larger one cannot be parsed.
	MaxFileBytes int64 = tsparse.MaxAnalysisBytes
	// defaultDeclForegroundBatchSize bounds per-transaction batching on foreground scans.
	defaultDeclForegroundBatchSize = 512
)

// scanBatches scans stale files in bounded batches using root-relative held
// reads, enforcing the read-time byte ceiling, pre-publish identity/revision/authority
// rechecks, and monotonic write_gen commits so completed per-file work survives cancellation.
func scanBatches(
	ctx context.Context,
	m *Manager,
	store *Store,
	db *sql.DB,
	stored persistedRows,
	admit admission,
	parserVersion string,
	scanGen uint64,
	existingEmpty bool,
	extractor DeclarationExtractor,
	stale []DiscoveredFile,
	batchSize int,
	backgroundWarm bool,
) (int, uint64, []DeclarationFileError, []IncompleteReason, error) {
	scanned := 0
	var lastRev uint64
	var pubErrors []DeclarationFileError
	var pubReasons []IncompleteReason

	workers := boundedWorkers(backgroundWarm)

	publishChunk := func(updates []fileUpdate) error {
		if len(updates) == 0 {
			return nil
		}

		// Pre-publish retirement/detach check.
		if store.IsRetired() || m.isRootFenced(store.projectID, store.rootPath) {
			return pagedview.ErrExpired
		}

		// Pre-publish identity, revision, content, and authority recheck for each completed file.
		verified, chunkPubErrs, chunkPubReasons := recheckChunk(ctx, stored, updates, admit.fresh(), workers)
		pubErrors = append(pubErrors, chunkPubErrs...)
		for _, r := range chunkPubReasons {
			pubReasons = appendUniqueReason(pubReasons, r)
		}

		if len(verified) == 0 {
			return nil
		}
		commitCtx := context.WithoutCancel(ctx)
		store.writeMu.Lock()
		if store.IsRetired() || m.isRootFenced(store.projectID, store.rootPath) {
			store.writeMu.Unlock()
			return pagedview.ErrExpired
		}
		screen, screenErr := m.screenFunc(commitCtx)
		if screenErr != nil {
			store.writeMu.Unlock()
			return screenErr
		}
		fastInsert := existingEmpty && store.genSeq.Load() == scanGen
		rev, published, commitErr := applyUpdates(commitCtx, db, parserVersion, scanGen, verified, nil, fastInsert, screen)
		store.writeMu.Unlock()
		if commitErr != nil {
			return commitErr
		}
		if backgroundWarm {
			store.recordFill(published)
		}
		lastRev = rev
		return nil
	}

	// Overlap one completed batch's pre-publish recheck and SQLite commit with
	// the next batch's parallel file scan, preserving strict batch order,
	// writeMu serialization, retirement/fencing checks, and cancellation recovery.
	usePipeline := existingEmpty && !backgroundWarm && len(stale) > batchSize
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
	finishPipeline := func(scanErr error) (int, uint64, []DeclarationFileError, []IncompleteReason, error) {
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
			currentFiles, err = loadFilesForPaths(ctx, db, chunkPaths)
			if err != nil {
				return finishPipeline(err)
			}
		}

		readers := workers
		if backgroundWarm {
			readers = store.fillWorkers()
		}
		updates, chunkScanned, cancelErr := scanChunk(
			ctx, stored, chunk, currentFiles, parserVersion, scanGen, extractor, readers,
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
			if err := m.yieldBackground(ctx); err != nil {
				return scanned, lastRev, pubErrors, pubReasons, err
			}
		}
	}
	return finishPipeline(nil)
}

func scanChunk(
	ctx context.Context,
	stored persistedRows,
	chunk []DiscoveredFile,
	currentFiles map[string]fileRecord,
	parserVersion string,
	scanGen uint64,
	extractor DeclarationExtractor,
	workers int,
) ([]fileUpdate, int, error) {
	slots := make([]*fileUpdate, len(chunk))
	eachIndex(ctx, len(chunk), workers, func(i int) {
		f := chunk[i]
		// Another scan may have published this file since it was found stale. A
		// catalog-only entry is scanned rather than checked a second time.
		rec := currentFiles[f.Path]
		if !f.CatalogMetaOnly && rec.parserVersion == parserVersion && stored.check(f, rec).reuse {
			return
		}
		u := scanOneFile(ctx, stored, f, extractor, scanGen)
		if ctx.Err() == nil {
			slots[i] = &u
		}
	})
	updates := make([]fileUpdate, 0, len(chunk))
	for _, u := range slots {
		if u != nil {
			updates = append(updates, *u)
		}
	}
	return updates, len(updates), ctx.Err()
}

func recheckChunk(
	ctx context.Context,
	stored persistedRows,
	updates []fileUpdate,
	admit admission,
	workers int,
) ([]fileUpdate, []DeclarationFileError, []IncompleteReason) {
	// The caller's callbacks run on this goroutine only.
	recheckErrs := make([]error, len(updates))
	recheckReasons := make([]IncompleteReason, len(updates))
	fsIndexes := make([]int, 0, len(updates))
	for i, u := range updates {
		if u.openedInfo == nil {
			continue
		}
		if !admit.file(u.path) {
			recheckReasons[i] = ReasonAuthorityRevoked
			recheckErrs[i] = errors.New("path no longer admitted before publication")
			continue
		}
		fsIndexes = append(fsIndexes, i)
	}

	// Every file is rechecked: a cancelled lookup still keeps completed work.
	eachIndex(context.WithoutCancel(ctx), len(fsIndexes), workers, func(i int) {
		idx := fsIndexes[i]
		recheckReasons[idx], recheckErrs[idx] = recheckFileBeforePublish(stored.osRoot, stored.opener, updates[idx], stored.stampOf)
	})

	verified := make([]fileUpdate, 0, len(updates))
	var pubErrors []DeclarationFileError
	var pubReasons []IncompleteReason
	for i, u := range updates {
		if u.transient {
			pubErrors = append(pubErrors, DeclarationFileError{Path: u.path, Error: u.errorMsg})
			reason := u.transientReason
			if reason == "" {
				reason = ReasonParseOrReadError
			}
			pubReasons = appendUniqueReason(pubReasons, reason)
			continue
		}
		if recheckErrs[i] != nil {
			pubErrors = append(pubErrors, DeclarationFileError{Path: u.path, State: DeclarationStateError, Error: failureText(recheckErrs[i])})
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
func recheckFileBeforePublish(osRoot *os.Root, opener *rootFileOpener, u fileUpdate, stampOf func(os.FileInfo) FileStamp) (IncompleteReason, error) {
	fsPath := filepath.FromSlash(u.path)
	lstatInfo, err := lstatInRoot(osRoot, opener, fsPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return ReasonPermissionDenied, err
		}
		if isSymlinkOrEscapeErr(err) {
			return ReasonNotRegular, err
		}
		return ReasonConcurrentModification, err
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return ReasonNotRegular, errors.New("file replaced by symlink or non-regular entry before publication")
	}
	if !sameRootFile(u.openedInfo, lstatInfo) {
		return ReasonConcurrentModification, errors.New("file identity changed before publication")
	}
	// Re-open to verify read permission has not been revoked and validate
	// bounded content bytes on the held descriptor before SQLite publication.
	f, err := openRegularInRoot(osRoot, opener, fsPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return ReasonPermissionDenied, err
		}
		if isSymlinkOrEscapeErr(err) {
			return ReasonNotRegular, err
		}
		return ReasonConcurrentModification, err
	}
	defer func() { _ = f.Close() }()
	fInfo, statErr := f.Stat()
	if statErr != nil {
		return ReasonConcurrentModification, statErr
	}
	if !fInfo.Mode().IsRegular() {
		return ReasonNotRegular, errors.New("reopened entry is not a regular file before publication")
	}
	if !os.SameFile(u.openedInfo, fInfo) {
		return ReasonConcurrentModification, errors.New("opened identity changed before publication")
	}
	if reason, err := validateRecheckedMetadata(u.openedInfo, u.readBytes, lstatInfo, fInfo, stampOf); err != nil {
		return reason, err
	}
	if u.contentSHA256 == "" {
		return ReasonConcurrentModification, errors.New("missing content digest before publication")
	}
	data, readErr := readFileBounded(f, fInfo.Size(), max(MaxFileBytes, u.readBytes))
	if readErr != nil {
		return ReasonConcurrentModification, readErr
	}
	if int64(len(data)) != u.readBytes || contentSHA256Hex(data) != u.contentSHA256 {
		return ReasonConcurrentModification, errors.New("file content modified before publication")
	}
	return "", nil
}

// validateRecheckedMetadata compares both the Lstat snapshot and the reopened
// file-descriptor Stat snapshot against the originally captured read size and
// stamp so a same-inode edit occurring between Lstat and f.Stat cannot publish
// stale declarations.
func validateRecheckedMetadata(
	openedInfo os.FileInfo,
	readBytes int64,
	lstatInfo os.FileInfo,
	fInfo os.FileInfo,
	stampOf func(os.FileInfo) FileStamp,
) (IncompleteReason, error) {
	openedStamp := stampOf(openedInfo)
	if lstatInfo.Size() != readBytes || stampOf(lstatInfo) != openedStamp {
		return ReasonConcurrentModification, errors.New("file modified before publication")
	}
	if fInfo.Size() != readBytes || stampOf(fInfo) != openedStamp {
		return ReasonConcurrentModification, errors.New("reopened file modified before publication")
	}
	return "", nil
}

// scanOneFile performs a root-relative held read bounded by MaxFileBytes, verifying
// non-symlink regular file identity and never certifying a source file that is
// too large or cannot be analyzed as empty or complete.
func scanOneFile(
	ctx context.Context,
	stored persistedRows,
	f DiscoveredFile,
	extractor DeclarationExtractor,
	writeGen uint64,
) fileUpdate {
	osRoot, opener, stampOf := stored.osRoot, stored.opener, stored.stampOf
	u := fileUpdate{path: f.Path, revisionKey: f.RevisionKey, writeGen: writeGen}
	failed := func(msg string) fileUpdate {
		u.state, u.errorMsg = DeclarationStateError, msg
		return u
	}
	fsPath := filepath.FromSlash(f.Path)
	lstatInfo, err := lstatInRoot(osRoot, opener, fsPath)
	if err != nil {
		return failed(failureText(err))
	}
	u.revisionKey = FormatRevisionKey(lstatInfo, stampOf(lstatInfo))
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return failed("symlink or non-regular file refused")
	}
	file, err := openRegularInRoot(osRoot, opener, fsPath)
	if err != nil {
		return failed(failureText(err))
	}
	defer func() { _ = file.Close() }()

	// Taken before the stamp and the read, so it bounds every change after them.
	floor := stored.floorOf(file)
	openedInfo, err := file.Stat()
	if err != nil {
		return failed(failureText(err))
	}
	settled := floor.Settles(fspath.ObserveFile(openedInfo))
	u.revisionKey = FormatRevisionKey(openedInfo, stampOf(openedInfo))
	if !openedInfo.Mode().IsRegular() || !sameRootFile(lstatInfo, openedInfo) {
		return failed("file identity changed during open")
	}

	// The limit applies to the bytes read, since a file can grow after its stat.
	maxBytes := stored.maxBytes()
	data, err := readFileBounded(file, openedInfo.Size(), maxBytes)
	if err != nil {
		return failed(failureText(err))
	}
	digest := contentSHA256Hex(data)
	if int64(len(data)) > maxBytes {
		var size int64
		if digest, size, err = digestWithRest(data, file); err != nil {
			return failed(failureText(err))
		}
		if u.facts = extractor.ExtractDeclarations(ctx, f.Path, data).Facts; u.facts != nil {
			u.facts.Size = size
		}
		u.state = DeclarationStateEmpty
		if extractor.Provides(ctx, f.Path, data) {
			u.state, u.errorMsg = DeclarationStateOversized, fmt.Sprintf("larger than %d bytes", maxBytes)
		}
		if ctx.Err() != nil {
			return fileUpdate{}
		}
		u.contentSHA256, u.settled = digest, settled
		return u
	}

	ext := extractor.ExtractDeclarations(ctx, f.Path, data)
	if ctx.Err() != nil {
		return fileUpdate{}
	}
	u.state, u.errorMsg = ext.outcome()
	if u.state == DeclarationStateError {
		// Without a digest a scan tries the file again.
		return u
	}
	u.contentSHA256, u.settled, u.facts = digest, settled, ext.Facts
	u.openedInfo, u.readBytes = openedInfo, int64(len(data))
	if ext.Supported {
		u.rows = buildExtractedRows(f.Path, u.revisionKey, ext.Declarations)
	}
	if u.state == DeclarationStateComplete && len(u.rows) == 0 {
		u.state = DeclarationStateEmpty
	}
	return u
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

// digestWithRest is the digest and size of head followed by the rest of file.
func digestWithRest(head []byte, file io.Reader) (string, int64, error) {
	h := sha256.New()
	_, _ = h.Write(head)
	n, err := io.Copy(h, file)
	return hex.EncodeToString(h.Sum(nil)), int64(len(head)) + n, err
}

// failureText leaves out the path, which the report carries beside the message.
func failureText(err error) string {
	var onPath *os.PathError
	if errors.As(err, &onPath) {
		return onPath.Err.Error()
	}
	return err.Error()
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

// readOwed revisits only transient failures on a covered root. A successful
// read replaces its failure in the store, even if it reveals broken syntax.
func (m *Manager) readOwed(ctx context.Context, store *Store, db *sql.DB, req Query, admit admission, meta metaRecord, seq, id uint64, owed []string) (reconciled, error) {
	state := reconciled{revision: meta.revision}
	var files []DiscoveredFile
	for _, p := range owed {
		if _, edited := req.Drafts[p]; !edited && PathInSubtree(p, req.SubtreePrefix) && admit.file(p) {
			files = append(files, DiscoveredFile{Path: p})
		}
	}
	if len(files) == 0 {
		return state, nil
	}
	root, err := os.OpenRoot(store.rootPath)
	if err != nil {
		return state, err
	}
	defer func() { _ = root.Close() }()
	opener := newRootFileOpener(root)
	opener.beforeOpen, opener.rootID = m.beforeOpen, store.rootID
	defer func() { _ = opener.Close() }()
	scanned, rev, failed, reasons, err := scanBatches(ctx, m, store, db, stored(root, opener, m, req), admit,
		meta.parserVersion, store.nextGeneration(), false, req.Extractor, files, defaultDeclForegroundBatchSize, req.BackgroundWarm)
	if err != nil {
		return state, err
	}
	state.scanned, state.unpublished = scanned, failed
	if len(failed) != 0 {
		state.leaveUnscanned(reasons...)
	}
	if rev == 0 {
		return state, nil
	}
	var current metaRecord
	if m.readMetaHook != nil {
		current, err = m.readMetaHook(ctx, db)
	} else {
		current, err = readMeta(ctx, db)
	}
	if err != nil {
		return state, err
	}
	if current.revision != rev || current.parserVersion != meta.parserVersion {
		return state, pagedview.ErrExpired
	}
	issues, err := loadFileIssues(ctx, db)
	if err != nil {
		return state, err
	}
	left := make(map[string]bool)
	for _, issue := range issues {
		if issue.state == DeclarationStateError {
			left[issue.path] = true
		}
	}
	var resolved []string
	for _, f := range files {
		if !left[f.Path] {
			resolved = append(resolved, f.Path)
		}
	}
	state.revision = rev
	store.updateCoverageOwed(id, seq, rev, resolved)
	return state, nil
}
