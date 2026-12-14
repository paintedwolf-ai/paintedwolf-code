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

const credentialFileBytes = 16 << 20

// credentialBatchFiles bounds how many read files wait for one vault write.
const credentialBatchFiles = 64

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
	rootHandle, err := os.OpenRoot(root.path)
	if err != nil {
		return err
	}
	defer func() { _ = rootHandle.Close() }()

	outcome, err := inspectCredentialScanTarget(rootHandle, root.path, path)
	if err != nil || outcome == scanTargetError {
		return err
	}

	var seedToken uint64
	if path == "." {
		seedToken = repochange.BeginCredentialSeed(root.path)
	}
	seen := map[string]bool{}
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

	if outcome == scanTargetTraverse {
		if err := i.walkAnchoredScope(ctx, root, rootHandle, path, batch, stats, seen, &seeds, flushSeeds); err != nil {
			return err
		}
		flushSeeds()
		if seedToken != 0 {
			repochange.EndCredentialSeed(root.path, seedToken)
		}
	}
	return i.retireUnseenInScope(root, rootHandle, path, seen, batch)
}

func (i *credentialIndex) walkAnchoredScope(
	ctx context.Context,
	root *credentialRoot,
	rootHandle *os.Root,
	scope string,
	batch *credentialBatch,
	stats *credentialStepStats,
	seen map[string]bool,
	seeds *[]repochange.WatchDirectory,
	flushSeeds func(),
) error {
	return fs.WalkDir(rootHandle.FS(), scope, func(rel string, entry fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(walkErr, fs.ErrNotExist) {
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		rel = filepath.ToSlash(filepath.Clean(rel))
		abs := root.path
		if rel != "." {
			abs = filepath.Join(root.path, filepath.FromSlash(rel))
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if entry.IsDir() {
			if (rel != "." && entry.Name() == ".git") || repochange.IsPrivatePath(abs) {
				return fs.SkipDir
			}
			root.directories.Add(1)
			root.counts.totalDirectories.Add(1)
			if stats != nil {
				stats.directories.Add(1)
			}
			i.seedAnchoredDirectory(ctx, root, rootHandle, rel, abs, stats, seeds, flushSeeds)
			return nil
		}
		if !entry.Type().IsRegular() || !isCredentialCandidatePath(rel) || repochange.IsPrivatePath(abs) {
			return nil
		}
		if err := i.read(ctx, root, rootHandle, rel, batch); err != nil {
			return err
		}
		root.credentialFiles.Add(1)
		root.counts.totalCandidateOpens.Add(1)
		if stats != nil {
			stats.candidates.Add(1)
		}
		seen[rel] = true
		return nil
	})
}

// seedAnchoredDirectory verifies that abs still resolves to the exact same
// directory identity as the root-anchored handle before registering a watch.
func (i *credentialIndex) seedAnchoredDirectory(
	ctx context.Context,
	root *credentialRoot,
	rootHandle *os.Root,
	rel, abs string,
	stats *credentialStepStats,
	seeds *[]repochange.WatchDirectory,
	flushSeeds func(),
) {
	if !anchoredDirMatchesPath(rootHandle, rel, abs) {
		return
	}
	if !descriptors.RecursiveWatch {
		seedStarted := i.now()
		repochange.SeedCredentialWatch(ctx, root.path, []repochange.WatchDirectory{{Path: abs}})
		if stats != nil {
			stats.seedNS.Add(max(int64(0), i.now().Sub(seedStarted).Nanoseconds()))
		}
		return
	}
	*seeds = append(*seeds, repochange.WatchDirectory{Path: abs})
	if len(*seeds) == 128 {
		flushSeeds()
	}
}

func anchoredDirMatchesPath(rootHandle *os.Root, rel, abs string) bool {
	var anchoredInfo fs.FileInfo
	var err error
	if rel == "." {
		anchoredInfo, err = rootHandle.Stat(".")
	} else {
		anchoredInfo, err = rootHandle.Lstat(filepath.FromSlash(rel))
	}
	if err != nil || !anchoredInfo.IsDir() || anchoredInfo.Mode()&os.ModeSymlink != 0 {
		return false
	}
	absInfo, err := os.Lstat(abs)
	if err != nil || !absInfo.IsDir() || absInfo.Mode()&os.ModeSymlink != 0 {
		return false
	}
	return os.SameFile(anchoredInfo, absInfo)
}

func (i *credentialIndex) retireUnseenInScope(root *credentialRoot, rootHandle *os.Root, scope string, seen map[string]bool, batch *credentialBatch) error {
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
			if shouldRetireCaseAlias(rootHandle, known, seen) {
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
// same file in seen. Distinct files on case-sensitive volumes return false.
func shouldRetireCaseAlias(rootHandle *os.Root, known string, seen map[string]bool) bool {
	knownInfo, err := rootHandle.Lstat(filepath.FromSlash(known))
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	if knownInfo.Mode()&os.ModeSymlink != 0 || !knownInfo.Mode().IsRegular() {
		return true
	}
	for seenPath := range seen {
		if seenPath == known || !strings.EqualFold(seenPath, known) {
			continue
		}
		seenInfo, statErr := rootHandle.Lstat(filepath.FromSlash(seenPath))
		if statErr != nil || !os.SameFile(knownInfo, seenInfo) {
			continue
		}
		// Same underlying file reached under a different spelling: retire the
		// stale known key if the on-disk directory entry no longer uses known's
		// exact spelling.
		if !exactSpellingExistsInRoot(rootHandle, known) {
			return true
		}
	}
	return false
}

func exactSpellingExistsInRoot(rootHandle *os.Root, rel string) bool {
	segments := strings.Split(filepath.ToSlash(filepath.Clean(rel)), "/")
	curDir := "."
	for _, seg := range segments {
		entries, err := fs.ReadDir(rootHandle.FS(), curDir)
		if err != nil {
			return false
		}
		found := false
		for _, entry := range entries {
			if entry.Name() == seg {
				found = true
				break
			}
		}
		if !found {
			return false
		}
		if curDir == "." {
			curDir = seg
		} else {
			curDir = curDir + "/" + seg
		}
	}
	return true
}

func (i *credentialIndex) read(ctx context.Context, root *credentialRoot, rootHandle *os.Root, path string, batch *credentialBatch) error {
	var stats *credentialStepStats
	if batch != nil {
		stats = batch.stats
	}
	readStarted := i.now()
	nativeRel := filepath.FromSlash(path)
	lstatInfo, err := rootHandle.Lstat(nativeRel)
	if errors.Is(err, fs.ErrNotExist) {
		return batch.observe(secretharvest.FileContent{ProjectID: root.projectID, RootID: root.id, Path: path}, false)
	}
	if err != nil {
		return err
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return nil
	}
	if lstatInfo.Size() > credentialFileBytes {
		return &credentialOversizeBlocked{rootPath: root.path, rel: path, limit: credentialFileBytes, info: lstatInfo}
	}
	file, err := rootHandle.Open(nativeRel)
	if errors.Is(err, fs.ErrNotExist) {
		return batch.observe(secretharvest.FileContent{ProjectID: root.projectID, RootID: root.id, Path: path}, false)
	}
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !os.SameFile(lstatInfo, info) {
		return nil
	}
	if info.Size() > credentialFileBytes {
		return &credentialOversizeBlocked{rootPath: root.path, rel: path, limit: credentialFileBytes, info: info}
	}
	raw, err := io.ReadAll(io.LimitReader(file, credentialFileBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > credentialFileBytes {
		return &credentialOversizeBlocked{rootPath: root.path, rel: path, limit: credentialFileBytes, info: info}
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
	return i.observe(ctx, root, path, raw, batch)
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
