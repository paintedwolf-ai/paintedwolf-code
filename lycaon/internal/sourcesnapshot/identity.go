package sourcesnapshot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/contextio"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourceobservation"
)

const (
	// observationFlushEvery bounds uncached capture work after interruption.
	observationFlushEvery = 512
	// Files above maxHashBytes use index identities or stat metadata.
	maxHashBytes = 64 << 20
	// maxFileCaptureAttempts bounds re-reads of a file moving under the read.
	maxFileCaptureAttempts = 3
	// gitIndexDeltaThreshold amortizes index loading across changed files.
	gitIndexDeltaThreshold = 256
)

var (
	errVanished = errors.New("source file left the tree during capture")
	errUnstable = errors.New("source file never held still long enough to capture")
	errSkipped  = errors.New("source path is not a regular file")
	errChanged  = errors.New("source file changed under the read")
)

// observation binds verified content digests to file metadata.
type observation struct {
	SHA256     string
	GitOID     string
	Size       int64
	Mode       uint32
	ModifiedNS int64
	// settled is set when an equal native observation proves the digests.
	settled fspath.FileObservation
}

// proves reports whether the file system rules out a change since the digests
// were read. A restored size and modification time do not satisfy it.
func (o observation) proves(info os.FileInfo) bool {
	return o.SHA256 != "" && o.settled.Known && o.matches(info) && fspath.ObserveFile(info) == o.settled
}

// unchanged is the cheap comparison: metadata alone where the digests were read
// without a promise of the file system, and what proves asks where there is one.
func (o observation) unchanged(info os.FileInfo) bool {
	if o.settled.Known {
		return o.proves(info)
	}
	return o.matches(info)
}

func (o observation) matches(info os.FileInfo) bool {
	return (o.SHA256 != "" || o.GitOID != "") && info != nil &&
		info.Size() == o.Size &&
		uint32(info.Mode()) == o.Mode &&
		info.ModTime().UnixNano() == o.ModifiedNS
}

func (o observation) entry(rootPath, rel string) Entry {
	identity := IdentityHashed
	if o.SHA256 == "" {
		identity = IdentityIndex
	}
	return Entry{
		RootPath: rootPath, Path: rel, SHA256: o.SHA256, GitOID: o.GitOID, Identity: identity,
		Size: o.Size, Mode: o.Mode, ModifiedNS: o.ModifiedNS,
	}
}

// observed reads cached identities on demand and batches new observations.
type observed struct {
	rootPath string
	reader   *sourceobservation.Reader
	pending  map[string]observation
	hits     int
	reads    int
	// proof collects what a survey looked at; nil outside one.
	proof *treeProof
}

func (o *observed) saw(seen fspath.FileObservation) {
	if o.proof != nil {
		o.proof.saw(seen)
	}
}

func (s *Store) newObserved(ctx context.Context, rootPath string) (*observed, error) {
	reader, err := s.observations.Reader(ctx)
	if err != nil {
		return nil, err
	}
	return &observed{
		rootPath: rootPath, reader: reader,
		pending: make(map[string]observation, observationFlushEvery),
	}, nil
}

func (o *observed) prior(ctx context.Context, rel string) (observation, bool) {
	if obs, ok := o.pending[rel]; ok {
		return obs, true
	}
	row, ok, err := o.reader.Get(ctx, o.rootPath, rel)
	if err != nil || !ok {
		return observation{}, false
	}
	mode, err := fileModeFromDB(row.Mode)
	if err != nil {
		return observation{}, false
	}
	return observation{SHA256: row.SHA256, GitOID: row.GitOID, Size: row.Size, Mode: mode, ModifiedNS: row.ModifiedNS, settled: row.Settled}, true
}

func (o *observed) record(rel string, obs observation) {
	o.pending[rel] = obs
}

func (o *observed) flush(ctx context.Context, s *Store) error {
	if len(o.pending) == 0 {
		return nil
	}
	files := make([]sourceobservation.File, 0, len(o.pending))
	for rel, obs := range o.pending {
		files = append(files, sourceobservation.File{
			Path: rel, SHA256: obs.SHA256, GitOID: obs.GitOID, Size: obs.Size,
			Mode: int64(obs.Mode), ModifiedNS: obs.ModifiedNS, Settled: obs.settled,
		})
	}
	if err := s.observations.Put(ctx, o.rootPath, files); err != nil {
		return err
	}
	clear(o.pending)
	return nil
}

func (o *observed) close() {
	if o != nil && o.reader != nil {
		_ = o.reader.Close()
		o.reader = nil
	}
}

// identifier loads the root index once when enough paths need it.
type identifier struct {
	root   string
	index  *gitIndex
	loaded bool
	asked  int
	// Whole-root surveys load the index on the first lookup.
	eager bool
}

func (i *identifier) lookup(ctx context.Context, rel string) (string, bool) {
	i.asked++
	if !i.loaded && (i.eager || i.asked > gitIndexDeltaThreshold) {
		i.loaded = true
		index, err := readGitIndex(ctx, i.root)
		if err != nil {
			slog.InfoContext(ctx, "git index unavailable; files are identified by reading them", "root", i.root, "error", err)
		}
		i.index = index
	}
	return i.index.lookup(rel)
}

// identify reuses verified identities or hashes files within the read limit. A
// file that changes during every attempt yields errUnstable, together with the
// version recorded earlier when there is one.
func (s *Store) identify(ctx context.Context, base *observed, ids *identifier, ref fileRef, verify Verify) (Entry, error) {
	info, err := ref.stat()
	if err != nil {
		if fspath.Gone(err) {
			return Entry{}, errVanished
		}
		return Entry{}, treeError(ref.Abs, err)
	}
	s.deltas.diag.statChecks.Add(1)
	if !info.Mode().IsRegular() {
		return Entry{}, errSkipped
	}
	base.saw(fspath.ObserveFile(info))
	if !verify.checksContent() {
		if oid, ok := ids.lookup(ctx, ref.Path); ok {
			base.hits++
			s.deltas.diag.statReuses.Add(1)
			return Entry{
				RootPath: base.rootPath, Path: ref.Path, GitOID: oid, Identity: IdentityIndex,
				Size: info.Size(), Mode: uint32(info.Mode()), ModifiedNS: info.ModTime().UnixNano(),
			}, nil
		}
		if prior, ok := base.prior(ctx, ref.Path); ok && prior.unchanged(info) {
			base.hits++
			s.deltas.diag.statReuses.Add(1)
			return prior.entry(base.rootPath, ref.Path), nil
		}
	} else if prior, ok := base.prior(ctx, ref.Path); ok && verify != VerifyReread && prior.proves(info) {
		base.hits++
		s.deltas.diag.statReuses.Add(1)
		return prior.entry(base.rootPath, ref.Path), nil
	}
	if info.Size() > maxHashBytes {
		return Entry{
			RootPath: base.rootPath, Path: ref.Path, Identity: IdentityStat,
			Size: info.Size(), Mode: uint32(info.Mode()), ModifiedNS: info.ModTime().UnixNano(),
		}, nil
	}
	for range maxFileCaptureAttempts {
		if s.onCapture != nil {
			s.onCapture(ref.Abs)
		}
		obs, err := hashFile(ctx, base.rootPath, ref.Path, info)
		switch {
		case errors.Is(err, errChanged):
			base.reads++
			info, err = os.Lstat(ref.Abs)
			if err != nil {
				if fspath.Gone(err) {
					return Entry{}, errVanished
				}
				return Entry{}, treeError(ref.Abs, err)
			}
			if !info.Mode().IsRegular() {
				return Entry{}, errSkipped
			}
			if info.Size() > maxHashBytes {
				return Entry{
					RootPath: base.rootPath, Path: ref.Path, Identity: IdentityStat,
					Size: info.Size(), Mode: uint32(info.Mode()), ModifiedNS: info.ModTime().UnixNano(),
				}, nil
			}
			continue
		case fspath.Gone(err):
			return Entry{}, errVanished
		case err != nil:
			return Entry{}, treeError(ref.Abs, err)
		}
		base.reads++
		s.deltas.diag.contentRead.Add(1)
		// A file that may hide a writer does not settle.
		base.saw(obs.settled)
		base.record(ref.Path, obs)
		return obs.entry(base.rootPath, ref.Path), nil
	}
	base.saw(fspath.FileObservation{})
	if prior, ok := base.prior(ctx, ref.Path); ok {
		return prior.entry(base.rootPath, ref.Path), errUnstable
	}
	return Entry{}, errUnstable
}

// openConfinedRegular opens rel confined to rootPath without following symlinks,
// rejecting the file if its opened metadata no longer matches the prior stat (before).
func openConfinedRegular(rootPath, rel string, before os.FileInfo) (*os.File, error) {
	if before == nil || !before.Mode().IsRegular() || before.Size() < 0 {
		return nil, errChanged
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	relPath := filepath.FromSlash(rel)
	linfo, err := root.Lstat(relPath)
	if err != nil {
		return nil, err
	}
	if !linfo.Mode().IsRegular() {
		return nil, errChanged
	}
	file, err := root.Open(relPath)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(linfo, opened) || !sameFileVersion(before, opened) {
		_ = file.Close()
		return nil, errChanged
	}
	return file, nil
}

// hashFile computes both digests in one pass and rejects concurrent changes.
func hashFile(ctx context.Context, rootPath, rel string, before os.FileInfo) (observation, error) {
	if before == nil || !before.Mode().IsRegular() || before.Size() < 0 || before.Size() > maxHashBytes {
		return observation{}, errChanged
	}
	file, err := openConfinedRegular(rootPath, rel, before)
	if err != nil {
		return observation{}, err
	}
	defer func() { _ = file.Close() }()
	// The floor precedes the observation, and the observation the read.
	floor := fspath.FileChangeFloor(file)
	opened, err := file.Stat()
	if err != nil {
		return observation{}, err
	}
	seen := fspath.ObserveFile(opened)
	digest := sha256.New()
	// The blob header includes the expected byte count.
	gitSHA1 := sourceblob.GitBlobSHA1(before.Size())
	limited := io.LimitReader(contextio.Reader{Context: ctx, Source: file}, before.Size()+1)
	copied, err := io.Copy(io.MultiWriter(digest, gitSHA1), limited)
	if err != nil {
		return observation{}, err
	}
	after, err := file.Stat()
	if err != nil {
		return observation{}, err
	}
	if copied != before.Size() || !sameFileVersion(before, after) {
		return observation{}, errChanged
	}
	var settled fspath.FileObservation
	if floor.Settles(seen) && fspath.ObserveFile(after) == seen {
		settled = seen
	}
	return observation{
		SHA256: hex.EncodeToString(digest.Sum(nil)), GitOID: hex.EncodeToString(gitSHA1.Sum(nil)),
		Size: after.Size(), Mode: uint32(after.Mode()), ModifiedNS: after.ModTime().UnixNano(),
		settled: settled,
	}, nil
}

func sameFileVersion(left, right os.FileInfo) bool {
	return left != nil && right != nil && os.SameFile(left, right) &&
		left.Size() == right.Size() && left.Mode() == right.Mode() &&
		left.ModTime().Equal(right.ModTime())
}
