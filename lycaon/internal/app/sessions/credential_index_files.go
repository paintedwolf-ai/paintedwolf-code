package sessions

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/secretharvest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/textfile"
)

const (
	credentialFileBytes = 16 << 20
	// credentialBatchFiles bounds how many read files wait for one vault write.
	credentialBatchFiles = 64
	// credentialDirReadBatch bounds entries read per streaming ReadDir chunk.
	credentialDirReadBatch = 256
)

var (
	errCredentialIdentityMismatch    = errors.New("credential traversal identity changed during scan")
	errCredentialRootIdentityChanged = errors.New("credential root identity changed during scan")
)

type knownMutation struct {
	path   string
	exists bool
}

// credentialBatch publishes observed bindings as they accumulate and commits
// known-path additions and deletions only after each FileCapture.Commit succeeds.
type credentialBatch struct {
	files        *credentialFiles
	projectID    string
	known        map[string]bool
	capture      *secretharvest.FileCapture
	size         int
	pendingKnown []knownMutation
	stats        *credentialStepStats
	now          func() time.Time
}

func (b *credentialBatch) observe(content secretharvest.FileContent, markKnown bool) error {
	if b.capture == nil {
		b.capture = b.files.harvest.CaptureFiles(b.projectID)
	}
	if err := b.capture.Observe(content); err != nil {
		return evidenceStorageFailure(err)
	}
	b.pendingKnown = append(b.pendingKnown, knownMutation{path: content.Path, exists: markKnown})
	b.size++
	if b.size < credentialBatchFiles {
		return nil
	}
	return b.commit()
}

// evidenceStorageFailure types a failure to read or persist screening evidence.
func evidenceStorageFailure(err error) error {
	return fmt.Errorf("%w: %w", projectroot.ErrCoverageStorage, err)
}

func (b *credentialBatch) commit() error {
	if b.size == 0 {
		return nil
	}
	capture := b.capture
	pending := b.pendingKnown
	b.capture, b.size, b.pendingKnown = nil, 0, nil
	var started time.Time
	if b.stats != nil && b.now != nil {
		started = b.now()
	}
	err := capture.Commit()
	if !started.IsZero() {
		elapsed := max(int64(0), b.now().Sub(started).Nanoseconds())
		b.stats.harvestNS.Add(elapsed)
	}
	if err != nil {
		return evidenceStorageFailure(err)
	}
	for _, mut := range pending {
		if mut.exists {
			b.known[mut.path] = true
		} else {
			delete(b.known, mut.path)
		}
	}
	return nil
}

// credentialScanner finds and reads credential files beneath an anchored root,
// outside the index mutex.
type credentialScanner struct {
	files       *credentialFiles
	now         func() time.Time
	onScan      func(rootPath, path string)
	fs          credentialWalkFS
	reportWork  func(*credentialRoot, uint64)
	leaseParent func() *descriptors.Lease
	newBatch    func(*credentialRoot, *credentialStepStats) *credentialBatch
	// listed is set for a reread. It collects the folders that listings name,
	// and folders with evidence of their own are not entered.
	listed map[string]bool
}

func (i *credentialIndex) scanner() credentialScanner {
	return credentialScanner{
		files:       i.files,
		now:         i.now,
		onScan:      i.onScan,
		fs:          i.walkFS,
		reportWork:  i.reportWorkUnit,
		leaseParent: leaseWalkParent,
		newBatch:    i.newCredentialBatch,
	}
}

// readAll reads the whole root. Bindings read before a failure stay published;
// known-path membership updates only with each committed batch.
func (s credentialScanner) readAll(ctx context.Context, root *credentialRoot, stats *credentialStepStats) (err error) {
	s.noteScan(root, ".", stats)
	handle, info, release, err := root.openAnchored()
	if err != nil {
		return err
	}
	defer release()
	batch := s.newBatch(root, stats)
	defer func() { err = errors.Join(err, batch.commit()) }()
	root.evidence.Reset()
	seen := map[string]bool{}
	private, err := repochange.IsPrivateCredentialDirectory(handle, root.path, ".")
	if err != nil {
		return err
	}
	if !private {
		if err := s.walkAnchoredDir(ctx, root, walkDirectory{root: handle, info: info}, ".", batch, stats, seen, map[string]bool{}); err != nil {
			return err
		}
	}
	return s.retireKnown(root, batch, func(known string) bool { return !seen[known] })
}

func (s credentialScanner) noteScan(root *credentialRoot, rel string, stats *credentialStepStats) {
	stats.enumerations.Add(1)
	if s.onScan != nil {
		s.onScan(root.path, rel)
	}
}

// openAnchored opens the root folder, which must still be the one admitted.
func (r *credentialRoot) openAnchored() (*os.Root, fs.FileInfo, func(), error) {
	if r.anchor == nil || !r.anchor.acquire() {
		return nil, nil, nil, errCredentialRootIdentityChanged
	}
	handle, info, err := openVerifiedRoot(r.path, r.anchor.identity())
	if err != nil {
		r.anchor.release()
		return nil, nil, nil, err
	}
	return handle, info, func() {
		_ = handle.Close()
		r.anchor.release()
	}, nil
}

// retireKnown observes as gone the known paths that gone selects.
func (s credentialScanner) retireKnown(root *credentialRoot, batch *credentialBatch, gone func(known string) bool) error {
	var paths []string
	for known := range root.known {
		if gone(known) {
			paths = append(paths, known)
		}
	}
	for _, known := range paths {
		if err := batch.observe(secretharvest.FileContent{ProjectID: root.projectID, RootID: root.id, Path: known}, false); err != nil {
			return err
		}
	}
	return nil
}

func (i *credentialIndex) newCredentialBatch(root *credentialRoot, stats *credentialStepStats) *credentialBatch {
	return &credentialBatch{
		files:     i.files,
		projectID: root.projectID,
		known:     root.known,
		stats:     stats,
		now:       i.now,
	}
}

func openVerifiedRoot(rootPath string, expected fs.FileInfo) (*os.Root, fs.FileInfo, error) {
	if expected == nil || !expected.IsDir() || expected.Mode()&os.ModeSymlink != 0 {
		return nil, nil, errCredentialRootIdentityChanged
	}
	rootHandle, err := os.OpenRoot(fspath.DirectoryRootPath(rootPath))
	if err != nil {
		return nil, nil, err
	}
	info, err := rootHandle.Stat(".")
	if err != nil {
		_ = rootHandle.Close()
		return nil, nil, err
	}
	if !info.IsDir() || !os.SameFile(expected, info) {
		_ = rootHandle.Close()
		return nil, nil, errCredentialRootIdentityChanged
	}
	return rootHandle, info, nil
}

type anchoredScanTarget struct {
	outcome  scanTargetOutcome
	isDir    bool
	dirRoot  *os.Root
	dirInfo  fs.FileInfo
	ownDir   bool
	leafName string
	leafInfo fs.FileInfo
	rel      string
}

func (t *anchoredScanTarget) close() {
	if t.ownDir && t.dirRoot != nil {
		_ = t.dirRoot.Close()
		t.dirRoot = nil
	}
}

// qualifyAnchoredPathError rewrites a component-relative *fs.PathError so
// projectroot.DeniedCoverage retains the exact full root-relative location.
func qualifyAnchoredPathError(rel string, err error) error {
	if err == nil || rel == "" || rel == "." {
		return err
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return &fs.PathError{Op: pe.Op, Path: filepath.FromSlash(rel), Err: pe.Err}
	}
	return err
}

// openAnchoredTarget walks rel component by component from rootHandle using
// non-following Lstat + single-component OpenRoot + SameFile continuity checks.
func openAnchoredTarget(rootHandle *os.Root, rootInfo fs.FileInfo, rootPath, rel string) (anchoredScanTarget, error) {
	rel = filepath.ToSlash(filepath.Clean(rel))
	if rel == "." {
		return anchoredScanTarget{
			outcome: scanTargetTraverse,
			isDir:   true,
			dirRoot: rootHandle,
			dirInfo: rootInfo,
			rel:     ".",
		}, nil
	}
	if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, "../") {
		return anchoredScanTarget{}, errors.New("credential index path leaves root")
	}
	segments := strings.Split(rel, "/")
	cur := rootHandle
	curInfo := rootInfo
	ownCur := false
	curRel := ""
	for idx, seg := range segments {
		if curRel == "" {
			curRel = seg
		} else {
			curRel = curRel + "/" + seg
		}
		private, checkErr := repochange.IsPrivateCredentialEntry(cur, rootPath, curRel)
		if private || checkErr != nil {
			if ownCur {
				_ = cur.Close()
			}
			if checkErr != nil {
				return anchoredScanTarget{}, qualifyAnchoredPathError(curRel, checkErr)
			}
			return anchoredScanTarget{outcome: scanTargetRetireOnly}, nil
		}
		info, err := cur.Lstat(seg)
		if err != nil {
			if ownCur {
				_ = cur.Close()
			}
			if errors.Is(err, fs.ErrNotExist) {
				return anchoredScanTarget{outcome: scanTargetRetireOnly}, nil
			}
			return anchoredScanTarget{}, qualifyAnchoredPathError(curRel, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if ownCur {
				_ = cur.Close()
			}
			return anchoredScanTarget{outcome: scanTargetRetireOnly}, nil
		}
		if layeredfs.IsGitMetadataPath(seg) && info.IsDir() {
			if ownCur {
				_ = cur.Close()
			}
			return anchoredScanTarget{outcome: scanTargetRetireOnly}, nil
		}
		isLast := idx == len(segments)-1
		if !info.IsDir() {
			if !isLast {
				if ownCur {
					_ = cur.Close()
				}
				return anchoredScanTarget{outcome: scanTargetRetireOnly}, nil
			}
			return anchoredScanTarget{
				outcome:  scanTargetTraverse,
				isDir:    false,
				dirRoot:  cur,
				dirInfo:  curInfo,
				ownDir:   ownCur,
				leafName: seg,
				leafInfo: info,
				rel:      rel,
			}, nil
		}
		nextRoot, nextInfo, err := openVerifiedChildDir(cur, seg)
		if err != nil {
			if ownCur {
				_ = cur.Close()
			}
			if errors.Is(err, fs.ErrNotExist) {
				return anchoredScanTarget{outcome: scanTargetRetireOnly}, nil
			}
			return anchoredScanTarget{}, qualifyAnchoredPathError(curRel, err)
		}
		if ownCur {
			_ = cur.Close()
		}
		cur = nextRoot
		curInfo = nextInfo
		ownCur = true
	}
	return anchoredScanTarget{
		outcome: scanTargetTraverse,
		isDir:   true,
		dirRoot: cur,
		dirInfo: curInfo,
		ownDir:  ownCur,
		rel:     rel,
	}, nil
}

// openVerifiedChildDir opens a single-component child directory under parent
// with non-following Lstat, OpenRoot, and SameFile continuity verification.
// Symlinks, non-directories, and .git directories are rejected.
func openVerifiedChildDir(parent *os.Root, seg string) (*os.Root, fs.FileInfo, error) {
	lstatInfo, err := checkedChildDir(parent, seg)
	if err != nil {
		return nil, nil, err
	}
	childRoot, err := parent.OpenRoot(fspath.DirectoryRootPath(seg))
	if err != nil {
		return nil, nil, err
	}
	childInfo, err := childRoot.Stat(".")
	if err != nil || !childInfo.IsDir() || !os.SameFile(lstatInfo, childInfo) {
		_ = childRoot.Close()
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, errCredentialIdentityMismatch
	}
	return childRoot, childInfo, nil
}

type childDirEntry struct {
	name string
	rel  string
}

// walkAnchoredDir enumerates one verified directory in bounded ReadDir chunks
// while anchoring child descent and candidate reads to open directory handles.
func (s credentialScanner) walkAnchoredDir(
	ctx context.Context,
	root *credentialRoot,
	dir walkDirectory,
	rel string,
	batch *credentialBatch,
	stats *credentialStepStats,
	seen map[string]bool,
	walkedDirs map[string]bool,
) error {
	defer dir.close()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if dir.listing == nil {
		file, info, err := openVerifiedDir(dir.root, dir.info)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return qualifyAnchoredPathError(rel, err)
		}
		dir.listing, dir.info = listingHandle(file), info
	}
	root.directories.Add(1)
	root.counts.totalDirectories.Add(1)
	if stats != nil {
		stats.directories.Add(1)
	}
	if err := root.evidence.ReadFolder(rel, dir.listing); err != nil {
		return qualifyAnchoredPathError(rel, err)
	}
	subdirs, err := s.streamAnchoredDirEntries(ctx, root, &dir, rel, batch, stats, seen)
	dir.closeListing()
	if err != nil {
		return err
	}
	walkedDirs[rel] = true
	return s.descendAnchoredSubdirs(ctx, root, &dir, rel, subdirs, batch, stats, seen, walkedDirs)
}

func openVerifiedDir(dirRoot *os.Root, expectedInfo fs.FileInfo) (*os.File, fs.FileInfo, error) {
	dirFile, err := dirRoot.Open(".")
	if err != nil {
		return nil, nil, err
	}
	return verifyWalkListing(dirFile, expectedInfo)
}

func verifyWalkListing(dirFile *os.File, expectedInfo fs.FileInfo) (*os.File, fs.FileInfo, error) {
	openInfo, err := dirFile.Stat()
	if err != nil {
		_ = dirFile.Close()
		return nil, nil, err
	}
	if !openInfo.IsDir() || (expectedInfo != nil && !os.SameFile(expectedInfo, openInfo)) {
		_ = dirFile.Close()
		return nil, nil, errCredentialIdentityMismatch
	}
	return dirFile, openInfo, nil
}

func (s credentialScanner) streamAnchoredDirEntries(
	ctx context.Context,
	root *credentialRoot,
	dir *walkDirectory,
	rel string,
	batch *credentialBatch,
	stats *credentialStepStats,
	seen map[string]bool,
) ([]childDirEntry, error) {
	var subdirs []childDirEntry
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		entries, readErr := s.fs.readDir(rel, dir.listing, credentialDirReadBatch)
		for _, entry := range entries {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			child, err := s.processAnchoredEntry(ctx, root, dir, rel, entry, batch, stats, seen)
			if err != nil {
				return nil, err
			}
			if child.name != "" {
				subdirs = append(subdirs, child)
			}
		}
		if len(entries) > 0 {
			s.reportWork(root, uint64(len(entries)))
		}
		if errors.Is(readErr, io.EOF) {
			return subdirs, nil
		}
		if readErr != nil {
			return nil, qualifyAnchoredPathError(rel, readErr)
		}
	}
}

func (s credentialScanner) processAnchoredEntry(
	ctx context.Context,
	root *credentialRoot,
	dir *walkDirectory,
	rel string,
	entry fs.DirEntry,
	batch *credentialBatch,
	stats *credentialStepStats,
	seen map[string]bool,
) (childDirEntry, error) {
	name := entry.Name()
	entryRel := name
	if rel != "." {
		entryRel = rel + "/" + name
	}
	// ReadDir resolves unknown types against the open directory. A zero
	// Type is a regular file. Candidate reads recheck identity before use.
	mode := entry.Type()
	if mode.IsDir() {
		if layeredfs.IsGitMetadataPath(name) {
			return childDirEntry{}, nil
		}
	} else if !mode.IsRegular() || !isCredentialCandidatePath(entryRel) {
		return childDirEntry{}, nil
	}
	if err := dir.ensureRoot(); err != nil {
		return childDirEntry{}, qualifyAnchoredPathError(rel, err)
	}
	private, checkErr := repochange.IsPrivateCredentialEntry(dir.root, root.path, entryRel)
	if checkErr != nil {
		return childDirEntry{}, qualifyAnchoredPathError(entryRel, checkErr)
	}
	if private {
		return childDirEntry{}, nil
	}
	if mode.IsDir() {
		return childDirEntry{name: name, rel: entryRel}, nil
	}
	return childDirEntry{}, s.readCandidate(ctx, root, dir.root, name, entryRel, nil, batch, seen)
}

func (s credentialScanner) descendAnchoredSubdirs(
	ctx context.Context,
	root *credentialRoot,
	dir *walkDirectory,
	rel string,
	subdirs []childDirEntry,
	batch *credentialBatch,
	stats *credentialStepStats,
	seen map[string]bool,
	walkedDirs map[string]bool,
) error {
	if s.listed != nil {
		unread := subdirs[:0]
		for _, child := range subdirs {
			s.listed[child.rel] = true
			if !root.evidence.HasFolder(child.rel) {
				unread = append(unread, child)
			}
		}
		subdirs = unread
	}
	if len(subdirs) == 0 || ctx.Err() != nil {
		return ctx.Err()
	}
	var parent *os.File
	if lease := s.leaseParent(); lease != nil {
		defer lease.Release()
		file, _, err := openVerifiedDir(dir.root, dir.info)
		if err != nil {
			return qualifyAnchoredPathError(rel, err)
		}
		defer func() { _ = file.Close() }()
		parent = file
	}
	for _, child := range subdirs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		childDir, err := s.openWalkDirectory(dir.root, parent, child.name)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return qualifyAnchoredPathError(child.rel, err)
		}
		walkErr := s.walkAnchoredDir(ctx, root, childDir, child.rel, batch, stats, seen, walkedDirs)
		if walkErr != nil {
			return walkErr
		}
	}
	return nil
}

// readCandidate reads one credential file and marks it seen when it was there.
func (s credentialScanner) readCandidate(ctx context.Context, root *credentialRoot, parentDir *os.Root, name, rel string,
	knownLstat fs.FileInfo, batch *credentialBatch, seen map[string]bool) error {
	observed, err := s.readAnchoredFile(ctx, root, parentDir, name, rel, knownLstat, batch)
	if err != nil || !observed {
		return err
	}
	root.credentialFiles.Add(1)
	root.counts.totalCandidateOpens.Add(1)
	if batch.stats != nil {
		batch.stats.candidates.Add(1)
	}
	seen[rel] = true
	return nil
}

// readAnchoredFile reads a single-component filename from its already-verified
// parent directory handle. It returns observed=true only on a proven read;
// proven absence retires the path and returns observed=false, nil; identity or
// type substitution returns errCredentialIdentityMismatch.
func (s credentialScanner) readAnchoredFile(
	ctx context.Context,
	root *credentialRoot,
	parentDir *os.Root,
	name, rel string,
	knownLstat fs.FileInfo,
	batch *credentialBatch,
) (bool, error) {
	var stats *credentialStepStats
	if batch != nil {
		stats = batch.stats
	}
	readStarted := s.now()
	lstatInfo := knownLstat
	if lstatInfo == nil {
		var err error
		lstatInfo, err = parentDir.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			return false, batch.observe(secretharvest.FileContent{ProjectID: root.projectID, RootID: root.id, Path: rel}, false)
		}
		if err != nil {
			return false, qualifyAnchoredPathError(rel, err)
		}
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return false, errCredentialIdentityMismatch
	}
	if lstatInfo.Size() > credentialFileBytes {
		return false, &credentialOversizeBlocked{rootPath: root.path, rel: rel, limit: credentialFileBytes, info: lstatInfo}
	}
	read, err := s.fs.readFile(rel, parentDir, name, lstatInfo, func(info fs.FileInfo, floor fspath.ChangeFloor) {
		root.evidence.ReadFile(rel, info, floor)
	})
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, batch.observe(secretharvest.FileContent{ProjectID: root.projectID, RootID: root.id, Path: rel}, false)
	case errors.Is(err, errCredentialFileOversize):
		return false, &credentialOversizeBlocked{rootPath: root.path, rel: rel, limit: credentialFileBytes, info: read.info}
	case errors.Is(err, errCredentialIdentityMismatch):
		return false, err
	case err != nil:
		return false, qualifyAnchoredPathError(rel, err)
	}
	raw := read.raw
	if stats != nil {
		stats.bytes.Add(int64(len(raw)))
	}
	if text, _, err := textfile.Decode(raw, textfile.LimitsForRaw(credentialFileBytes)); err == nil {
		raw = []byte(text)
	}
	if stats != nil {
		stats.harvestNS.Add(max(int64(0), s.now().Sub(readStarted).Nanoseconds()))
	}
	if err := s.observe(ctx, root, rel, raw, batch); err != nil {
		return false, err
	}
	return true, nil
}

func (s credentialScanner) observe(ctx context.Context, root *credentialRoot, path string, raw []byte, batch *credentialBatch) error {
	var stats *credentialStepStats
	if batch != nil {
		stats = batch.stats
	}
	authoredStarted := s.now()
	held := s.files.managedFingerprints(root.projectID)
	authored, err := s.files.queries.ListCredentialAuthoredValues(ctx, db.ListCredentialAuthoredValuesParams{ProjectID: root.projectID, RootID: root.id, Path: path})
	if err != nil {
		return evidenceStorageFailure(err)
	}
	for _, fingerprint := range authored {
		held[secretmatch.SecretFingerprint(fingerprint)] = true
	}
	if stats != nil {
		elapsed := max(int64(0), s.now().Sub(authoredStarted).Nanoseconds())
		stats.harvestNS.Add(elapsed)
	}
	return batch.observe(secretharvest.FileContent{ProjectID: root.projectID, RootID: root.id, Path: path, Content: raw, Held: func(fp secretmatch.SecretFingerprint) bool { return held[fp] }}, true)
}

// retire observes a withdrawn root's known files as empty, updating known
// membership only as each bounded vault batch commits.
func (i *credentialIndex) retire(ctx context.Context, root *credentialRoot) (err error) {
	release, err := i.access.Acquire(ctx, root.key())
	if err != nil {
		return err
	}
	defer release()
	batch := i.newCredentialBatch(root, nil)
	defer func() { err = errors.Join(err, batch.commit()) }()
	return i.scanner().retireKnown(root, batch, func(string) bool { return true })
}

type scanTargetOutcome uint8

const (
	scanTargetTraverse scanTargetOutcome = iota
	scanTargetRetireOnly
)

// isCredentialCandidatePath checks both exact and case-folded spellings so
// case-insensitive volumes never skip a candidate on the fast path.
func isCredentialCandidatePath(rel string) bool {
	if protectedpath.IsCredentialFile(rel) {
		return true
	}
	folded := strings.ToLower(rel)
	return folded != rel && protectedpath.IsCredentialFile(folded)
}
