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
	// A larger file cannot be parsed.
	maxDeclarationFileBytes int64 = tsparse.MaxSourceBytes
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
		verified, chunkPubErrs, chunkPubReasons := recheckChunk(stored, updates, admit.fresh(), workers)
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
		if u.openedInfo == nil || (u.state != DeclarationStateComplete && u.state != DeclarationStateEmpty) {
			continue
		}
		if !admit.file(u.path) {
			recheckReasons[i] = "authority_revoked"
			recheckErrs[i] = errors.New("path no longer admitted before publication")
			continue
		}
		fsIndexes = append(fsIndexes, i)
	}

	// Every file is rechecked: a cancelled lookup still keeps completed work.
	eachIndex(context.Background(), len(fsIndexes), workers, func(i int) {
		idx := fsIndexes[i]
		recheckReasons[idx], recheckErrs[idx] = recheckFileBeforePublish(stored.osRoot, stored.opener, updates[idx], stored.stampOf, stored.maxBytes)
	})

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
	data, readErr := readFileBounded(f, fInfo.Size(), maxBytes)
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
	stored persistedRows,
	f DiscoveredFile,
	extractor DeclarationExtractor,
	writeGen uint64,
) fileUpdate {
	osRoot, opener, stampOf, maxBytes := stored.osRoot, stored.opener, stored.stampOf, stored.maxBytes
	u := fileUpdate{path: f.Path, revisionKey: f.RevisionKey, writeGen: writeGen}
	failed := func(msg string) fileUpdate {
		u.state, u.errorMsg = DeclarationStateError, msg
		return u
	}
	fsPath := filepath.FromSlash(f.Path)
	lstatInfo, err := lstatInRoot(osRoot, opener, fsPath)
	if err != nil {
		return failed(err.Error())
	}
	u.revisionKey = FormatRevisionKey(lstatInfo, stampOf(lstatInfo))
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return failed("symlink or non-regular file refused")
	}
	file, err := openRegularInRoot(osRoot, opener, fsPath)
	if err != nil {
		return failed(err.Error())
	}
	defer func() { _ = file.Close() }()

	// Taken before the stamp and the read, so it bounds every change after them.
	floor := stored.floorOf(file)
	openedInfo, err := file.Stat()
	if err != nil {
		return failed(err.Error())
	}
	settled := floor.Settles(fspath.ObserveFile(openedInfo))
	u.revisionKey = FormatRevisionKey(openedInfo, stampOf(openedInfo))
	if !openedInfo.Mode().IsRegular() || !sameRootFile(lstatInfo, openedInfo) {
		return failed("file identity changed during open")
	}

	// The limit applies to the bytes read, since a file can grow after its stat.
	data, err := readFileBounded(file, openedInfo.Size(), maxBytes)
	if err != nil {
		return failed(err.Error())
	}
	contentDigest := contentSHA256Hex(data)
	if int64(len(data)) > maxBytes {
		var size int64
		if contentDigest, size, err = digestWithRest(data, file); err != nil {
			return failed(err.Error())
		}
		if u.facts = extractor.ExtractDeclarations(ctx, f.Path, data).Facts; u.facts != nil {
			u.facts.Size = size
		}
		if ctx.Err() != nil {
			return fileUpdate{}
		}
		u.state, u.contentSHA256, u.settled = DeclarationStateOversized, contentDigest, settled
		u.errorMsg = fmt.Sprintf("file exceeds declaration byte ceiling (%d bytes)", maxBytes)
		return u
	}

	ext := extractor.ExtractDeclarations(ctx, f.Path, data)
	if ctx.Err() != nil {
		return fileUpdate{}
	}
	if failure := ext.failure(); failure != "" {
		// Without a digest the row is never reused, so the file is tried again.
		if ext.SyntaxError {
			u.contentSHA256, u.settled, u.facts = contentDigest, settled, ext.Facts
		}
		return failed(failure)
	}
	u.contentSHA256, u.settled, u.facts = contentDigest, settled, ext.Facts
	u.openedInfo, u.readBytes = openedInfo, int64(len(data))
	u.state = DeclarationStateEmpty
	if ext.Supported {
		u.rows = buildExtractedRows(f.Path, u.revisionKey, ext.Declarations)
	}
	if len(u.rows) > 0 {
		u.state = DeclarationStateComplete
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
