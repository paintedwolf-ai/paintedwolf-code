package sessions

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/fspath"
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
	onCommitted  func([]knownMutation)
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
		return err
	}
	b.pendingKnown = append(b.pendingKnown, knownMutation{path: content.Path, exists: markKnown})
	b.size++
	if b.size < credentialBatchFiles {
		return nil
	}
	return b.commit()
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
		b.stats.commitNS.Add(elapsed)
		b.stats.harvestNS.Add(elapsed)
	}
	if err != nil {
		return err
	}
	if b.known != nil {
		for _, mut := range pending {
			if mut.exists {
				b.known[mut.path] = true
			} else {
				delete(b.known, mut.path)
			}
		}
	}
	if b.onCommitted != nil && len(pending) > 0 {
		b.onCommitted(pending)
	}
	return nil
}

// credentialScanner performs anchored filesystem discovery, canonical spelling
// resolution, alias retirement, and streaming credential file reads outside
// the index mutex.
type credentialScanner struct {
	files              *credentialFiles
	now                func() time.Time
	onScan             func(rootPath, path string)
	onAnchoredHook     func(stage, rel string)
	onSpellingRetained func(retained int)
	reportWork         func(*credentialRoot, uint64)
	leaseParent        func() *descriptors.Lease
	newBatch           func(*credentialRoot, *credentialStepStats) *credentialBatch
}

func (i *credentialIndex) scanner() credentialScanner {
	return credentialScanner{
		files:              i.files,
		now:                i.now,
		onScan:             i.onScan,
		onAnchoredHook:     i.onAnchoredHook,
		onSpellingRetained: i.onSpellingRetained,
		reportWork:         i.reportWorkUnit,
		leaseParent:        leaseWalkParent,
		newBatch:           i.newCredentialBatch,
	}
}

// refresh walks paths under root. Bindings read before a failure stay
// published; known-path membership updates only with each committed batch.
func (s credentialScanner) refresh(ctx context.Context, root *credentialRoot, paths []string, stats *credentialStepStats) (err error) {
	batch := s.newBatch(root, stats)
	defer func() { err = errors.Join(err, batch.commit()) }()
	spellingCache := newTargetedSpellingCache(paths, root.known)
	defer func() {
		if s.onSpellingRetained != nil {
			retained := 0
			if spellingCache != nil {
				retained = spellingCache.retainedEntries
			}
			s.onSpellingRetained(retained)
		}
	}()
	for _, path := range paths {
		if err := s.scanWithCache(ctx, root, path, batch, spellingCache); err != nil {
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
		onCommitted: func(muts []knownMutation) {
			i.mu.Lock()
			root.applyKnownCommittedLocked(muts)
			i.mu.Unlock()
		},
		stats: stats,
		now:   i.now,
	}
}

func (s credentialScanner) scanWithCache(ctx context.Context, root *credentialRoot, path string, batch *credentialBatch, spellingCache *targetedSpellingCache) error {
	var stats *credentialStepStats
	if batch != nil {
		stats = batch.stats
	}
	path = filepath.ToSlash(filepath.Clean(path))
	if filepath.IsAbs(path) || path == ".." || strings.HasPrefix(path, "../") {
		return errors.New("credential index path leaves root")
	}
	if stats != nil {
		stats.enumerations.Add(1)
	}
	if s.onScan != nil {
		s.onScan(root.path, path)
	}
	if root.anchor == nil || !root.anchor.acquire() {
		return errCredentialRootIdentityChanged
	}
	defer root.anchor.release()
	rootHandle, rootInfo, err := openVerifiedRoot(root.path, root.anchor.identity())
	if err != nil {
		return err
	}
	defer func() { _ = rootHandle.Close() }()

	target, err := openAnchoredTarget(rootHandle, rootInfo, root.path, path)
	if err != nil {
		return err
	}
	defer target.close()

	var seedToken uint64
	if path == "." {
		seedToken = repochange.BeginCredentialSeed(root.path)
	}
	seen := map[string]bool{}
	walkedDirs := map[string]bool{}
	var seeds []repochange.WatchDirectory
	flushSeeds := func() {
		if len(seeds) == 0 {
			return
		}
		seedStarted := s.now()
		repochange.SeedCredentialWatch(ctx, root.path, seeds)
		if stats != nil {
			stats.seedNS.Add(max(int64(0), s.now().Sub(seedStarted).Nanoseconds()))
		}
		seeds = nil
	}
	defer flushSeeds()

	retireScope := path
	switch target.outcome {
	case scanTargetTraverse:
		if s.onAnchoredHook != nil && target.rel != "." {
			s.onAnchoredHook("before_canonical_resolve", target.rel)
		}
		if target.isDir {
			dirRel := target.rel
			dirAbs := target.abs
			if dirRel != "." {
				canonRel, _, canonErr := s.resolveCanonicalTargetedPath(ctx, root, rootHandle, dirRel, spellingCache, stats)
				if canonErr != nil {
					return canonErr
				}
				dirRel = canonRel
				dirAbs = filepath.Join(root.path, filepath.FromSlash(canonRel))
				retireScope = canonRel
			}
			private, checkErr := repochange.IsPrivateCredentialDirectory(target.dirRoot, root.path, dirRel)
			if checkErr != nil {
				return qualifyAnchoredPathError(dirRel, checkErr)
			}
			if !private {
				if err := s.walkAnchoredDir(ctx, root, walkDirectory{root: target.dirRoot, info: target.dirInfo}, dirRel, dirAbs, batch, stats, seen, walkedDirs, &seeds, flushSeeds); err != nil {
					return err
				}
			}
		} else if isCredentialCandidatePath(target.rel) {
			canonRel, canonLeaf, canonErr := s.resolveCanonicalTargetedPath(ctx, root, rootHandle, target.rel, spellingCache, stats)
			if canonErr != nil {
				return canonErr
			}
			retireScope = canonRel
			private, checkErr := repochange.IsPrivateCredentialEntry(target.dirRoot, root.path, canonRel)
			if checkErr != nil {
				return qualifyAnchoredPathError(canonRel, checkErr)
			}
			if !private {
				observed, readErr := s.readAnchoredFile(ctx, root, target.dirRoot, canonLeaf, canonRel, target.leafInfo, batch)
				if readErr != nil {
					return readErr
				}
				if observed {
					root.credentialFiles.Add(1)
					root.counts.totalCandidateOpens.Add(1)
					if stats != nil {
						stats.candidates.Add(1)
					}
					seen[canonRel] = true
					s.reportWork(root, 1)
				}
			}
		}
		flushSeeds()
		if seedToken != 0 {
			repochange.EndCredentialSeed(root.path, seedToken)
		}
	case scanTargetRetireOnly:
		// Target is absent, symlink, .git dir, or private: retire known entries without traversing.
	}
	return s.retireUnseenInScope(ctx, root, rootHandle, retireScope, seen, walkedDirs, spellingCache, stats, batch)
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
	abs      string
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
			abs:     rootPath,
		}, nil
	}
	if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, "../") {
		return anchoredScanTarget{}, errors.New("credential index path leaves root")
	}
	segments := strings.Split(rel, "/")
	cur := rootHandle
	curInfo := rootInfo
	ownCur := false
	curAbs := rootPath
	curRel := ""
	for idx, seg := range segments {
		if curRel == "" {
			curRel = seg
		} else {
			curRel = curRel + "/" + seg
		}
		curAbs = filepath.Join(curAbs, seg)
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
		if seg == ".git" && info.IsDir() {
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
				abs:      curAbs,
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
		abs:     curAbs,
	}, nil
}

// openVerifiedChildDir opens a single-component child directory under parent
// with non-following Lstat, OpenRoot, and SameFile continuity verification.
// Symlinks, non-directories, and .git directories are rejected.
func openVerifiedChildDir(parent *os.Root, seg string) (*os.Root, fs.FileInfo, error) {
	childRoot, lstatInfo, err := openChildDirForWalk(parent, seg, nil)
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

// Callers must compare the opened directory to the returned Lstat identity
// before use. A walk can share that check with opening its listing handle.
func openChildDirForWalk(parent *os.Root, seg string, hook func(stage, segment string)) (*os.Root, fs.FileInfo, error) {
	lstatInfo, err := checkedChildDir(parent, seg, hook)
	if err != nil {
		return nil, nil, err
	}
	childRoot, err := parent.OpenRoot(fspath.DirectoryRootPath(seg))
	if err != nil {
		return nil, nil, err
	}
	return childRoot, lstatInfo, nil
}

type childDirEntry struct {
	name string
	rel  string
	abs  string
}

// walkAnchoredDir enumerates one verified directory in bounded ReadDir chunks
// while anchoring watch registration, child descent, and candidate reads to
// open directory handles.
func (s credentialScanner) walkAnchoredDir(
	ctx context.Context,
	root *credentialRoot,
	dir walkDirectory,
	rel, abs string,
	batch *credentialBatch,
	stats *credentialStepStats,
	seen map[string]bool,
	walkedDirs map[string]bool,
	seeds *[]repochange.WatchDirectory,
	flushSeeds func(),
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
	if s.onAnchoredHook != nil {
		s.onAnchoredHook("before_seed", rel)
	}
	if err := s.seedAnchoredDirectory(ctx, root, dir.info, abs, stats, seeds, flushSeeds); err != nil {
		return err
	}
	if s.onAnchoredHook != nil {
		s.onAnchoredHook("before_list", rel)
	}
	subdirs, err := s.streamAnchoredDirEntries(ctx, root, &dir, rel, abs, batch, stats, seen)
	dir.closeListing()
	if err != nil {
		return err
	}
	walkedDirs[rel] = true
	return s.descendAnchoredSubdirs(ctx, root, &dir, rel, subdirs, batch, stats, seen, walkedDirs, seeds, flushSeeds)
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
	rel, abs string,
	batch *credentialBatch,
	stats *credentialStepStats,
	seen map[string]bool,
) ([]childDirEntry, error) {
	var subdirs []childDirEntry
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		entries, readErr := dir.listing.ReadDir(credentialDirReadBatch)
		for _, entry := range entries {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			child, err := s.processAnchoredEntry(ctx, root, dir, rel, abs, entry, batch, stats, seen)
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
	rel, abs string,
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
		if name == ".git" {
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
		return childDirEntry{name: name, rel: entryRel, abs: filepath.Join(abs, name)}, nil
	}
	observed, fileErr := s.readAnchoredFile(ctx, root, dir.root, name, entryRel, nil, batch)
	if fileErr != nil {
		return childDirEntry{}, fileErr
	}
	if observed {
		root.credentialFiles.Add(1)
		root.counts.totalCandidateOpens.Add(1)
		if stats != nil {
			stats.candidates.Add(1)
		}
		seen[entryRel] = true
	}
	return childDirEntry{}, nil
}

func (i *credentialIndex) reportWorkUnit(root *credentialRoot, delta uint64) {
	if delta == 0 || root == nil {
		return
	}
	cumulative := root.trace.jobWorkUnits.Add(delta)
	i.mu.Lock()
	jobSeq := root.trace.owner.jobSeq
	i.mu.Unlock()
	if jobSeq != 0 {
		root.notifyWorkUnit(jobSeq, clampUint64ToInt64(cumulative))
	}
	if i.onWorkUnit != nil {
		i.onWorkUnit(root.projectID, root.id, root.joinedJobID(jobSeq), cumulative)
	}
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
	seeds *[]repochange.WatchDirectory,
	flushSeeds func(),
) error {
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
		childDir, err := openWalkDirectory(dir.root, parent, child.name, s.onAnchoredHook)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return qualifyAnchoredPathError(child.rel, err)
		}
		walkErr := s.walkAnchoredDir(ctx, root, childDir, child.rel, child.abs, batch, stats, seen, walkedDirs, seeds, flushSeeds)
		if walkErr != nil {
			return walkErr
		}
	}
	return nil
}

// seedAnchoredDirectory verifies that abs still resolves to the exact same
// directory identity as openInfo before registering a watch. On mismatch it
// returns errCredentialIdentityMismatch without registering outside the root.
func (s credentialScanner) seedAnchoredDirectory(
	ctx context.Context,
	root *credentialRoot,
	openInfo fs.FileInfo,
	abs string,
	stats *credentialStepStats,
	seeds *[]repochange.WatchDirectory,
	flushSeeds func(),
) error {
	absInfo, err := os.Lstat(abs)
	if err != nil || !absInfo.IsDir() || absInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(openInfo, absInfo) {
		return errCredentialIdentityMismatch
	}
	if !descriptors.RecursiveWatch {
		seedStarted := s.now()
		repochange.SeedCredentialWatch(ctx, root.path, []repochange.WatchDirectory{{Path: abs}})
		if stats != nil {
			stats.seedNS.Add(max(int64(0), s.now().Sub(seedStarted).Nanoseconds()))
		}
		return nil
	}
	*seeds = append(*seeds, repochange.WatchDirectory{Path: abs})
	if len(*seeds) == 128 {
		flushSeeds()
	}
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
	if s.onAnchoredHook != nil {
		s.onAnchoredHook("before_open", rel)
	}
	file, err := openAnchoredRegularFile(parentDir, name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, batch.observe(secretharvest.FileContent{ProjectID: root.projectID, RootID: root.id, Path: rel}, false)
	}
	if err != nil {
		return false, qualifyAnchoredPathError(rel, err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return false, qualifyAnchoredPathError(rel, err)
	}
	if !info.Mode().IsRegular() || !os.SameFile(lstatInfo, info) {
		return false, errCredentialIdentityMismatch
	}
	if info.Size() > credentialFileBytes {
		return false, &credentialOversizeBlocked{rootPath: root.path, rel: rel, limit: credentialFileBytes, info: info}
	}
	raw, err := io.ReadAll(io.LimitReader(file, credentialFileBytes+1))
	if err != nil {
		return false, err
	}
	if len(raw) > credentialFileBytes {
		return false, &credentialOversizeBlocked{rootPath: root.path, rel: rel, limit: credentialFileBytes, info: info}
	}
	if stats != nil {
		stats.bytes.Add(int64(len(raw)))
	}
	if text, _, err := textfile.Decode(raw, textfile.LimitsForRaw(credentialFileBytes)); err == nil {
		raw = []byte(text)
	}
	if stats != nil {
		elapsed := max(int64(0), s.now().Sub(readStarted).Nanoseconds())
		stats.readNS.Add(elapsed)
		stats.harvestNS.Add(elapsed)
	}
	if err := s.observe(ctx, root, rel, raw, batch); err != nil {
		return false, err
	}
	if s.onAnchoredHook != nil {
		s.onAnchoredHook("after_observe", rel)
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
		return err
	}
	for _, fingerprint := range authored {
		held[secretmatch.SecretFingerprint(fingerprint)] = true
	}
	if stats != nil {
		elapsed := max(int64(0), s.now().Sub(authoredStarted).Nanoseconds())
		stats.authoredNS.Add(elapsed)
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
	var paths []string
	for path := range root.known {
		paths = append(paths, path)
	}
	for _, path := range paths {
		if err := batch.observe(secretharvest.FileContent{ProjectID: root.projectID, RootID: root.id, Path: path}, false); err != nil {
			return err
		}
	}
	return nil
}
