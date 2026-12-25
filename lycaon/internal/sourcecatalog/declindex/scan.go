package declindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pagedview"
)

const (
	// maxDeclarationFileBytes bounds single-file reads during declaration scanning.
	maxDeclarationFileBytes int64 = 4 << 20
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
) (int, uint64, []DeclarationFileError, []string, error) {
	scanned := 0
	var lastRev uint64
	var pubErrors []DeclarationFileError
	var pubReasons []string

	workers := boundedWorkers(backgroundWarm)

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
		// Every file is rechecked: a cancelled lookup still keeps completed work.
		verified, chunkPubErrs, chunkPubReasons := recheckChunk(context.WithoutCancel(ctx), stored, updates, admit.fresh(), workers)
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
		fastInsert := existingEmpty && store.genSeq.Load() == scanGen
		rev, _, commitErr := applyUpdates(commitCtx, db, parserVersion, scanGen, verified, nil, fastInsert)
		store.writeMu.Unlock()
		if commitErr != nil {
			return commitErr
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
		// Speculative warming parses nothing while foreground work waits,
		// beyond the host's fixed share. The background path never pipelines.
		if backgroundWarm {
			if err := m.yieldBackground(ctx); err != nil {
				return scanned, lastRev, pubErrors, pubReasons, err
			}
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

		updates, chunkScanned, cancelErr := scanChunk(
			ctx, stored, chunk, currentFiles, parserVersion, scanGen, extractor, workers,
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
) ([]fileUpdate, []DeclarationFileError, []string) {
	// The caller's callbacks run on this goroutine only.
	recheckErrs := make([]error, len(updates))
	recheckReasons := make([]string, len(updates))
	fsIndexes := make([]int, 0, len(updates))
	for i, u := range updates {
		if !u.state.Final() {
			continue
		}
		if u.openedInfo == nil {
			continue
		}
		if !admit.file(u.path) {
			recheckReasons[i] = "authority_revoked"
			recheckErrs[i] = errors.New("path no longer admitted before publication")
			continue
		}
		fsIndexes = append(fsIndexes, i)
	}

	eachIndex(ctx, len(fsIndexes), workers, func(i int) {
		idx := fsIndexes[i]
		recheckReasons[idx], recheckErrs[idx] = recheckFileBeforePublish(stored.osRoot, stored.opener, updates[idx], stored.stampOf, stored.maxBytes)
	})

	verified := make([]fileUpdate, 0, len(updates))
	var pubErrors []DeclarationFileError
	var pubReasons []string
	for i, u := range updates {
		if !u.state.Final() {
			pubErrors = append(pubErrors, DeclarationFileError{Path: u.path, State: u.state, Error: u.errorMsg})
			reason := u.incompleteReason
			if reason == "" {
				reason = "parse_or_read_error"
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
		return "symlink_or_nonregular", errors.New("file replaced by symlink or non-regular entry before publication")
	}
	if !sameRootFile(u.openedInfo, lstatInfo) {
		return "concurrent_modification", errors.New("file identity changed before publication")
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
		return "symlink_or_nonregular", errors.New("reopened entry is not a regular file before publication")
	}
	if !os.SameFile(u.openedInfo, fInfo) {
		return "concurrent_modification", errors.New("opened identity changed before publication")
	}
	if reason, err := validateRecheckedMetadata(u.openedInfo, u.readBytes, lstatInfo, fInfo, stampOf); err != nil {
		return reason, err
	}
	if u.contentSHA256 == "" {
		return "concurrent_modification", errors.New("missing content digest before publication")
	}
	data, readErr := readFileBounded(f, fInfo.Size(), maxBytes)
	if readErr != nil {
		return "concurrent_modification", readErr
	}
	if int64(len(data)) != u.readBytes || contentSHA256Hex(data) != u.contentSHA256 {
		return "concurrent_modification", errors.New("file content modified before publication")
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
) (string, error) {
	openedStamp := stampOf(openedInfo)
	if lstatInfo.Size() != readBytes || stampOf(lstatInfo) != openedStamp {
		return "concurrent_modification", errors.New("file modified before publication")
	}
	if fInfo.Size() != readBytes || stampOf(fInfo) != openedStamp {
		return "concurrent_modification", errors.New("reopened file modified before publication")
	}
	return "", nil
}

// scanOneFile performs a root-relative held read bounded by maxBytes, verifying
// non-symlink regular file identity and never certifying a source file that is
// too large or cannot be analyzed as empty or complete.
func scanOneFile(
	ctx context.Context,
	stored persistedRows,
	f DiscoveredFile,
	extractor DeclarationExtractor,
	writeGen uint64,
) fileUpdate {
	osRoot, opener, stampOf, maxBytes := stored.osRoot, stored.opener, stored.stampOf, stored.maxBytes
	u := fileUpdate{path: f.Path, revisionKey: f.RevisionKey, writeGen: writeGen}
	failed := func(reason, msg string) fileUpdate {
		u.state, u.errorMsg, u.incompleteReason = DeclarationStateError, msg, reason
		return u
	}
	errReason := func(err error) string {
		if errors.Is(err, os.ErrPermission) {
			return "permission_denied"
		}
		if isSymlinkOrEscapeErr(err) {
			return "symlink_or_nonregular"
		}
		return "parse_or_read_error"
	}
	fsPath := filepath.FromSlash(f.Path)
	lstatInfo, err := lstatInRoot(osRoot, opener, fsPath)
	if err != nil {
		return failed(errReason(err), failureText(err))
	}
	u.revisionKey = FormatRevisionKey(lstatInfo, stampOf(lstatInfo))
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return failed("symlink_or_nonregular", "symlink or non-regular file refused")
	}
	file, err := openRegularInRoot(osRoot, opener, fsPath)
	if err != nil {
		return failed(errReason(err), failureText(err))
	}
	defer func() { _ = file.Close() }()

	// Taken before the stamp and the read, so it bounds every change after them.
	floor := stored.floorOf(file)
	openedInfo, err := file.Stat()
	if err != nil {
		return failed(errReason(err), failureText(err))
	}
	settled := floor.Settles(fspath.ObserveFile(openedInfo))
	u.revisionKey = FormatRevisionKey(openedInfo, stampOf(openedInfo))
	if !openedInfo.Mode().IsRegular() || !sameRootFile(lstatInfo, openedInfo) {
		return failed("concurrent_modification", "file identity changed during open")
	}

	// The limit applies to the bytes read, since a file can grow after its stat.
	data, err := readFileBounded(file, openedInfo.Size(), maxBytes)
	if err != nil {
		return failed(errReason(err), failureText(err))
	}
	digest := contentSHA256Hex(data)
	if int64(len(data)) > maxBytes {
		// The digest covers the bytes read, so an unchanged file can settle.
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
	if !u.state.Final() {
		// Non-final parser failure: leave unpublished so owedReads retries it.
		u.incompleteReason = "parse_or_read_error"
		return u
	}
	u.contentSHA256, u.settled = digest, settled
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
