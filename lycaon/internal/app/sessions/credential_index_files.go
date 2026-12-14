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

// refresh walks paths under root. Bindings read before a failure stay
// published; known-path membership updates only with each committed batch.
func (i *credentialIndex) refresh(ctx context.Context, root *credentialRoot, paths []string, stats *credentialStepStats) (err error) {
	batch := i.newCredentialBatch(root, stats)
	defer func() { err = errors.Join(err, batch.commit()) }()
	for _, path := range paths {
		if err := i.scan(ctx, root, path, batch); err != nil {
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

func (i *credentialIndex) scan(ctx context.Context, root *credentialRoot, path string, batch *credentialBatch) error {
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
	if i.onScan != nil {
		i.onScan(root.path, path)
	}
	rootHandle, rootInfo, err := openVerifiedRoot(root.path, root.fsIdentity)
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
		seedStarted := i.now()
		repochange.SeedCredentialWatch(ctx, root.path, seeds)
		if stats != nil {
			stats.seedNS.Add(max(int64(0), i.now().Sub(seedStarted).Nanoseconds()))
		}
		seeds = nil
	}
	defer flushSeeds()

	switch target.outcome {
	case scanTargetTraverse:
		if target.isDir {
			if err := i.walkAnchoredDir(ctx, root, target.dirRoot, target.dirInfo, target.rel, target.abs, batch, stats, seen, walkedDirs, &seeds, flushSeeds); err != nil {
				return err
			}
		} else if isCredentialCandidatePath(target.rel) && !repochange.IsPrivatePath(target.abs) {
			observed, readErr := i.readAnchoredFile(ctx, root, target.dirRoot, target.leafName, target.rel, target.leafInfo, batch)
			if readErr != nil {
				return readErr
			}
			if observed {
				root.credentialFiles.Add(1)
				root.counts.totalCandidateOpens.Add(1)
				if stats != nil {
					stats.candidates.Add(1)
				}
				seen[target.rel] = true
			}
		}
		flushSeeds()
		if seedToken != 0 {
			repochange.EndCredentialSeed(root.path, seedToken)
		}
	case scanTargetRetireOnly:
		// Target is absent, symlink, .git dir, or private: retire known entries without traversing.
	}
	return i.retireUnseenInScope(root, rootHandle, path, seen, walkedDirs, stats, batch)
}

func openVerifiedRoot(rootPath string, expected fs.FileInfo) (*os.Root, fs.FileInfo, error) {
	if expected == nil || !expected.IsDir() || expected.Mode()&os.ModeSymlink != 0 {
		return nil, nil, errCredentialRootIdentityChanged
	}
	rootHandle, err := os.OpenRoot(rootPath)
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
		if repochange.IsPrivatePath(curAbs) {
			if ownCur {
				_ = cur.Close()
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
	if seg == ".git" {
		return nil, nil, errCredentialIdentityMismatch
	}
	lstatInfo, err := parent.Lstat(seg)
	if err != nil {
		return nil, nil, err
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.IsDir() {
		return nil, nil, errCredentialIdentityMismatch
	}
	childRoot, err := parent.OpenRoot(seg)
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
	abs  string
}

// walkAnchoredDir enumerates one verified directory in bounded ReadDir chunks
// while anchoring watch registration, child descent, and candidate reads to
// open directory handles.
func (i *credentialIndex) walkAnchoredDir(
	ctx context.Context,
	root *credentialRoot,
	dirRoot *os.Root,
	expectedInfo fs.FileInfo,
	rel, abs string,
	batch *credentialBatch,
	stats *credentialStepStats,
	seen map[string]bool,
	walkedDirs map[string]bool,
	seeds *[]repochange.WatchDirectory,
	flushSeeds func(),
) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	dirFile, openInfo, err := openVerifiedDir(dirRoot, expectedInfo)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return qualifyAnchoredPathError(rel, err)
	}
	root.directories.Add(1)
	root.counts.totalDirectories.Add(1)
	if stats != nil {
		stats.directories.Add(1)
	}
	if i.onAnchoredHook != nil {
		i.onAnchoredHook("before_seed", rel)
	}
	if err := i.seedAnchoredDirectory(ctx, root, openInfo, abs, stats, seeds, flushSeeds); err != nil {
		_ = dirFile.Close()
		return err
	}
	if i.onAnchoredHook != nil {
		i.onAnchoredHook("before_list", rel)
	}
	subdirs, err := i.streamAnchoredDirEntries(ctx, root, dirRoot, dirFile, rel, abs, batch, stats, seen)
	_ = dirFile.Close()
	if err != nil {
		return err
	}
	walkedDirs[rel] = true
	return i.descendAnchoredSubdirs(ctx, root, dirRoot, subdirs, batch, stats, seen, walkedDirs, seeds, flushSeeds)
}

func openVerifiedDir(dirRoot *os.Root, expectedInfo fs.FileInfo) (*os.File, fs.FileInfo, error) {
	dirFile, err := dirRoot.Open(".")
	if err != nil {
		return nil, nil, err
	}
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

func (i *credentialIndex) streamAnchoredDirEntries(
	ctx context.Context,
	root *credentialRoot,
	dirRoot *os.Root,
	dirFile *os.File,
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
		entries, readErr := dirFile.ReadDir(credentialDirReadBatch)
		for _, entry := range entries {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			child, err := i.processAnchoredEntry(ctx, root, dirRoot, rel, abs, entry, batch, stats, seen)
			if err != nil {
				return nil, err
			}
			if child.name != "" {
				subdirs = append(subdirs, child)
			}
		}
		if errors.Is(readErr, io.EOF) {
			return subdirs, nil
		}
		if readErr != nil {
			return nil, qualifyAnchoredPathError(rel, readErr)
		}
	}
}

func (i *credentialIndex) processAnchoredEntry(
	ctx context.Context,
	root *credentialRoot,
	dirRoot *os.Root,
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
	entryAbs := filepath.Join(abs, name)
	mode := entry.Type()
	if mode&os.ModeSymlink != 0 {
		return childDirEntry{}, nil
	}
	if mode == 0 {
		info, lstatErr := dirRoot.Lstat(name)
		if lstatErr != nil {
			if errors.Is(lstatErr, fs.ErrNotExist) {
				return childDirEntry{}, nil
			}
			return childDirEntry{}, qualifyAnchoredPathError(entryRel, lstatErr)
		}
		mode = info.Mode().Type()
		if mode&os.ModeSymlink != 0 {
			return childDirEntry{}, nil
		}
	}
	if mode.IsDir() {
		if name == ".git" || repochange.IsPrivatePath(entryAbs) {
			return childDirEntry{}, nil
		}
		return childDirEntry{name: name, rel: entryRel, abs: entryAbs}, nil
	}
	if !mode.IsRegular() || !isCredentialCandidatePath(entryRel) || repochange.IsPrivatePath(entryAbs) {
		return childDirEntry{}, nil
	}
	observed, fileErr := i.readAnchoredFile(ctx, root, dirRoot, name, entryRel, nil, batch)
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

func (i *credentialIndex) descendAnchoredSubdirs(
	ctx context.Context,
	root *credentialRoot,
	dirRoot *os.Root,
	subdirs []childDirEntry,
	batch *credentialBatch,
	stats *credentialStepStats,
	seen map[string]bool,
	walkedDirs map[string]bool,
	seeds *[]repochange.WatchDirectory,
	flushSeeds func(),
) error {
	for _, child := range subdirs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		childRoot, childInfo, err := openVerifiedChildDir(dirRoot, child.name)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return qualifyAnchoredPathError(child.rel, err)
		}
		walkErr := i.walkAnchoredDir(ctx, root, childRoot, childInfo, child.rel, child.abs, batch, stats, seen, walkedDirs, seeds, flushSeeds)
		_ = childRoot.Close()
		if walkErr != nil {
			return walkErr
		}
	}
	return nil
}

// seedAnchoredDirectory verifies that abs still resolves to the exact same
// directory identity as openInfo before registering a watch. On mismatch it
// returns errCredentialIdentityMismatch without registering outside the root.
func (i *credentialIndex) seedAnchoredDirectory(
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
		seedStarted := i.now()
		repochange.SeedCredentialWatch(ctx, root.path, []repochange.WatchDirectory{{Path: abs}})
		if stats != nil {
			stats.seedNS.Add(max(int64(0), i.now().Sub(seedStarted).Nanoseconds()))
		}
		return nil
	}
	*seeds = append(*seeds, repochange.WatchDirectory{Path: abs})
	if len(*seeds) == 128 {
		flushSeeds()
	}
	return nil
}

func (i *credentialIndex) retireUnseenInScope(root *credentialRoot, rootHandle *os.Root, scope string, seen, walkedDirs map[string]bool, stats *credentialStepStats, batch *credentialBatch) error {
	// Snapshot known paths before staging deletions so failures retain uncommitted
	// entries for the next full reconciliation.
	lowerScope := strings.ToLower(scope)
	var toRetire []string
	for known := range root.known {
		if seen[known] {
			continue
		}
		if scope == "." || known == scope || strings.HasPrefix(known, scope+"/") {
			toRetire = append(toRetire, known)
			continue
		}
		// Check potential case-alias or case-only rename against the admitted root
		// outside the index mutex so distinct case-sensitive siblings are preserved
		// while renamed aliases on case-insensitive volumes are retired cleanly.
		lowerKnown := strings.ToLower(known)
		if lowerKnown == lowerScope || strings.HasPrefix(lowerKnown, lowerScope+"/") {
			retire, err := i.shouldRetireCaseAlias(root, rootHandle, known, seen, walkedDirs, stats)
			if err != nil {
				return err
			}
			if retire {
				toRetire = append(toRetire, known)
			}
		}
	}
	for _, known := range toRetire {
		if err := batch.observe(secretharvest.FileContent{ProjectID: root.projectID, RootID: root.id, Path: known}, false); err != nil {
			return err
		}
	}
	return nil
}

// shouldRetireCaseAlias verifies against rootHandle whether a previously known
// path either disappeared or was replaced by a different-case spelling of the
// same file in seen. Any non-ErrNotExist lookup or ReadDir error is propagated
// so uncertain reconciliation blocks readiness rather than silently retiring or
// leaving stale membership.
func (i *credentialIndex) shouldRetireCaseAlias(root *credentialRoot, rootHandle *os.Root, known string, seen, walkedDirs map[string]bool, stats *credentialStepStats) (bool, error) {
	if i.onAnchoredHook != nil {
		i.onAnchoredHook("before_alias_lookup", known)
	}
	knownInfo, err := anchoredLstatByComponents(rootHandle, known)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if knownInfo.Mode()&os.ModeSymlink != 0 || !knownInfo.Mode().IsRegular() {
		return true, nil
	}
	parentRel := filepath.ToSlash(filepath.Dir(known))
	for seenPath := range seen {
		if seenPath == known || !strings.EqualFold(seenPath, known) {
			continue
		}
		seenInfo, statErr := anchoredLstatByComponents(rootHandle, seenPath)
		if errors.Is(statErr, fs.ErrNotExist) {
			return false, errCredentialIdentityMismatch
		}
		if statErr != nil {
			return false, statErr
		}
		if !os.SameFile(knownInfo, seenInfo) {
			continue
		}
		// If the parent directory was already enumerated during this traversal
		// and known was not seen, its exact spelling is proven absent without
		// re-reading ancestor directories.
		if walkedDirs[parentRel] {
			return true, nil
		}
		exists, existsErr := i.exactSpellingExistsInRoot(root, rootHandle, known, stats)
		if existsErr != nil {
			return false, existsErr
		}
		if !exists {
			return true, nil
		}
	}
	return false, nil
}

// anchoredLstatByComponents stats rel component by component from rootHandle
// without following any intermediate or leaf symlinks.
func anchoredLstatByComponents(rootHandle *os.Root, rel string) (fs.FileInfo, error) {
	rel = filepath.ToSlash(filepath.Clean(rel))
	if rel == "." || rel == "" {
		return rootHandle.Stat(".")
	}
	segments := strings.Split(rel, "/")
	cur := rootHandle
	ownCur := false
	defer func() {
		if ownCur && cur != nil {
			_ = cur.Close()
		}
	}()
	curRel := ""
	for idx, seg := range segments {
		if curRel == "" {
			curRel = seg
		} else {
			curRel = curRel + "/" + seg
		}
		info, err := cur.Lstat(seg)
		if err != nil {
			return nil, qualifyAnchoredPathError(curRel, err)
		}
		if idx == len(segments)-1 {
			return info, nil
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil, fs.ErrNotExist
		}
		nextRoot, _, err := openVerifiedChildDir(cur, seg)
		if err != nil {
			return nil, qualifyAnchoredPathError(curRel, err)
		}
		if ownCur {
			_ = cur.Close()
		}
		cur = nextRoot
		ownCur = true
	}
	return nil, fs.ErrNotExist
}

func (i *credentialIndex) exactSpellingExistsInRoot(root *credentialRoot, rootHandle *os.Root, rel string, stats *credentialStepStats) (bool, error) {
	segments := strings.Split(filepath.ToSlash(filepath.Clean(rel)), "/")
	cur := rootHandle
	ownCur := false
	defer func() {
		if ownCur && cur != nil {
			_ = cur.Close()
		}
	}()
	curRel := "."
	for idx, seg := range segments {
		dirFile, err := cur.Open(".")
		if err != nil {
			return false, qualifyAnchoredPathError(curRel, err)
		}
		root.directories.Add(1)
		root.counts.totalDirectories.Add(1)
		if stats != nil {
			stats.directories.Add(1)
		}
		found, readErr := dirContainsExactName(dirFile, seg)
		_ = dirFile.Close()
		if readErr != nil {
			return false, qualifyAnchoredPathError(curRel, readErr)
		}
		if !found {
			return false, nil
		}
		if idx == len(segments)-1 {
			return true, nil
		}
		if curRel == "." {
			curRel = seg
		} else {
			curRel = curRel + "/" + seg
		}
		nextRoot, _, err := openVerifiedChildDir(cur, seg)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return false, nil
			}
			return false, qualifyAnchoredPathError(curRel, err)
		}
		if ownCur {
			_ = cur.Close()
		}
		cur = nextRoot
		ownCur = true
	}
	return true, nil
}

func dirContainsExactName(dirFile *os.File, target string) (bool, error) {
	for {
		entries, readErr := dirFile.ReadDir(credentialDirReadBatch)
		for _, entry := range entries {
			if entry.Name() == target {
				return true, nil
			}
		}
		if errors.Is(readErr, io.EOF) {
			return false, nil
		}
		if readErr != nil {
			return false, readErr
		}
	}
}

// readAnchoredFile reads a single-component filename from its already-verified
// parent directory handle. It returns observed=true only on a proven read;
// proven absence retires the path and returns observed=false, nil; identity or
// type substitution returns errCredentialIdentityMismatch.
func (i *credentialIndex) readAnchoredFile(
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
	readStarted := i.now()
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
	if i.onAnchoredHook != nil {
		i.onAnchoredHook("before_open", rel)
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
		elapsed := max(int64(0), i.now().Sub(readStarted).Nanoseconds())
		stats.readNS.Add(elapsed)
		stats.harvestNS.Add(elapsed)
	}
	if err := i.observe(ctx, root, rel, raw, batch); err != nil {
		return false, err
	}
	return true, nil
}

func (i *credentialIndex) observe(ctx context.Context, root *credentialRoot, path string, raw []byte, batch *credentialBatch) error {
	var stats *credentialStepStats
	if batch != nil {
		stats = batch.stats
	}
	authoredStarted := i.now()
	held := i.files.managedFingerprints(root.projectID)
	authored, err := i.files.queries.ListCredentialAuthoredValues(ctx, db.ListCredentialAuthoredValuesParams{ProjectID: root.projectID, RootID: root.id, Path: path})
	if err != nil {
		return err
	}
	for _, fingerprint := range authored {
		held[secretmatch.SecretFingerprint(fingerprint)] = true
	}
	if stats != nil {
		elapsed := max(int64(0), i.now().Sub(authoredStarted).Nanoseconds())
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
