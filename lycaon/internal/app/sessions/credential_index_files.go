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
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/secretharvest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/textfile"
)

const credentialFileBytes = 16 << 20

// credentialBatchFiles bounds how many read files wait for one vault write.
const credentialBatchFiles = 64

// credentialBatch publishes observed bindings as they accumulate.
type credentialBatch struct {
	files     *credentialFiles
	projectID string
	capture   *secretharvest.FileCapture
	size      int
	stats     *credentialStepStats
	now       func() time.Time
}

func (b *credentialBatch) observe(content secretharvest.FileContent) error {
	if b.capture == nil {
		b.capture = b.files.harvest.CaptureFiles(b.projectID)
	}
	if err := b.capture.Observe(content); err != nil {
		return err
	}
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
	b.capture, b.size = nil, 0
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
	return err
}

// refresh walks paths under root. Bindings read before a failure stay
// published; a root becomes current only through a complete pass.
func (i *credentialIndex) refresh(ctx context.Context, root *credentialRoot, paths []string, stats *credentialStepStats) (err error) {
	batch := &credentialBatch{files: i.files, projectID: root.projectID, stats: stats, now: i.now}
	defer func() { err = errors.Join(err, batch.commit()) }()
	for _, path := range paths {
		if err := i.scan(ctx, root, path, batch); err != nil {
			return err
		}
	}
	return nil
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
	flush := func() {
		if len(seeds) > 0 {
			seedStarted := i.now()
			repochange.SeedCredentialWatch(ctx, root.path, seeds)
			if stats != nil {
				stats.seedNS.Add(max(int64(0), i.now().Sub(seedStarted).Nanoseconds()))
			}
			seeds = nil
		}
	}
	defer flush()

	if outcome == scanTargetTraverse {
		err = fs.WalkDir(rootHandle.FS(), path, func(rel string, entry fs.DirEntry, walkErr error) error {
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
				if stats != nil {
					stats.directories.Add(1)
				}
				if !descriptors.RecursiveWatch {
					// On nonrecursive hosts install each directory watch before
					// WalkDir lists its entries, after confirming root confinement.
					if rel == "." {
						seedStarted := i.now()
						repochange.SeedCredentialWatch(ctx, root.path, []repochange.WatchDirectory{{Path: abs}})
						if stats != nil {
							stats.seedNS.Add(max(int64(0), i.now().Sub(seedStarted).Nanoseconds()))
						}
					} else if info, statErr := rootHandle.Lstat(filepath.FromSlash(rel)); statErr == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
						seedStarted := i.now()
						repochange.SeedCredentialWatch(ctx, root.path, []repochange.WatchDirectory{{Path: abs}})
						if stats != nil {
							stats.seedNS.Add(max(int64(0), i.now().Sub(seedStarted).Nanoseconds()))
						}
					}
				} else {
					seeds = append(seeds, repochange.WatchDirectory{Path: abs})
					if len(seeds) == 128 {
						flush()
					}
				}
				return nil
			}
			if !entry.Type().IsRegular() || !protectedpath.IsCredentialFile(rel) || repochange.IsPrivatePath(abs) {
				return nil
			}
			if err := i.read(ctx, root, rel, batch); err != nil {
				return err
			}
			root.credentialFiles.Add(1)
			if stats != nil {
				stats.candidates.Add(1)
			}
			seen[rel], root.known[rel] = true, true
			return nil
		})
		if err != nil {
			return err
		}
		flush()
		if seedToken != 0 {
			repochange.EndCredentialSeed(root.path, seedToken)
		}
	}
	for known := range root.known {
		inScope := path == "." || known == path || strings.HasPrefix(known, path+"/")
		if inScope && !seen[known] {
			if err := batch.observe(secretharvest.FileContent{ProjectID: root.projectID, RootID: root.id, Path: known}); err != nil {
				return err
			}
			delete(root.known, known)
		}
	}
	return nil
}

func (i *credentialIndex) read(ctx context.Context, root *credentialRoot, path string, batch *credentialBatch) error {
	var stats *credentialStepStats
	if batch != nil {
		stats = batch.stats
	}
	readStarted := i.now()
	file, err := fseffect.OpenRead(fseffect.Location{Root: root.path, Rel: path})
	if errors.Is(err, fs.ErrNotExist) {
		return batch.observe(secretharvest.FileContent{ProjectID: root.projectID, RootID: root.id, Path: path})
	}
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	if info.Size() > credentialFileBytes {
		return fmt.Errorf("credential file %s exceeds the %d-byte parsing limit", path, credentialFileBytes)
	}
	raw, err := io.ReadAll(io.LimitReader(file, credentialFileBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > credentialFileBytes {
		return fmt.Errorf("credential file %s grew beyond the parsing limit", path)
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
	return batch.observe(secretharvest.FileContent{ProjectID: root.projectID, RootID: root.id, Path: path, Content: raw, Held: func(fp secretmatch.SecretFingerprint) bool { return held[fp] }})
}

// retire observes a withdrawn root's known files as empty.
func (i *credentialIndex) retire(ctx context.Context, root *credentialRoot) (err error) {
	release, err := i.access.Acquire(ctx, root.key())
	if err != nil {
		return err
	}
	defer release()
	batch := &credentialBatch{files: i.files, projectID: root.projectID}
	defer func() { err = errors.Join(err, batch.commit()) }()
	for path := range root.known {
		if err := batch.observe(secretharvest.FileContent{ProjectID: root.projectID, RootID: root.id, Path: path}); err != nil {
			return err
		}
	}
	return nil
}
