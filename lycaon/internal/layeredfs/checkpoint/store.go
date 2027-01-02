package checkpoint

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fssync"
	"github.com/lycaon/lycaon/internal/textfile"
)

// RetentionRecord tracks the immutable blobs and private Git objects pinned by a checkpoint.
type RetentionRecord struct {
	CheckpointID string    `json:"checkpoint_id"`
	Blobs        []string  `json:"blobs"`
	GitObjects   []string  `json:"git_objects,omitempty"`
	CommittedAt  time.Time `json:"committed_at"`
}

// Store manages the durable content-addressed checkpoint store on disk.
type Store struct {
	rootDir        string
	blobsDir       string
	checkpointsDir string
	removingDir    string
	retentionDir   string
	promotionsDir  string
}

// NewStore initializes or opens a durable checkpoint store at rootDir.
func NewStore(rootDir string) (*Store, error) {
	if strings.TrimSpace(rootDir) == "" {
		return nil, fmt.Errorf("checkpoint: rootDir is required")
	}
	s := storeAt(rootDir)
	for _, d := range []string{s.rootDir, s.blobsDir, s.checkpointsDir, s.removingDir, s.retentionDir, s.promotionsDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("checkpoint: mkdir %s: %w", d, err)
		}
	}
	return s, nil
}

func storeAt(rootDir string) *Store {
	return &Store{
		rootDir:        rootDir,
		blobsDir:       filepath.Join(rootDir, "blobs"),
		checkpointsDir: filepath.Join(rootDir, "checkpoints"),
		removingDir:    filepath.Join(rootDir, "removing"),
		retentionDir:   filepath.Join(rootDir, "retention"),
		promotionsDir:  filepath.Join(rootDir, "promotions"),
	}
}

// RootDir returns the store's root directory path.
func (s *Store) RootDir() string {
	return s.rootDir
}

func isSafeStoreID(id string) bool {
	clean := strings.TrimSpace(id)
	return clean != "" && clean == id && safeComponent(clean) && !strings.Contains(clean, ":")
}

func isHexSHA256(sha string) bool {
	if len(sha) != 64 {
		return false
	}
	for i := range len(sha) {
		c := sha[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// BlobPath returns the content-addressed path for a blob digest.
func (s *Store) BlobPath(sha string) string {
	if !isHexSHA256(sha) {
		return filepath.Join(s.blobsDir, "_invalid_blob_")
	}
	return filepath.Join(s.blobsDir, sha)
}

// WriteBlobBytes writes an immutable read-only blob from memory and returns its SHA-256 and path.
func (s *Store) WriteBlobBytes(data []byte) (string, string, error) {
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	_, err := s.WriteBlob(bytes.NewReader(data), sha, int64(len(data)))
	if err != nil {
		return "", "", err
	}
	return sha, s.BlobPath(sha), nil
}

// WriteBlob copies r into an independent immutable 0400 blob file and validates its digest and size.
func (s *Store) WriteBlob(r io.Reader, expectedSHA string, expectedSize int64) (string, error) {
	staged := s.stageBlobs()
	defer staged.discard()
	sha, err := staged.add(r, expectedSHA, expectedSize)
	if err != nil {
		return "", err
	}
	return sha, staged.commit()
}

// stagedBlobs holds copies that are not in the store yet. Copying is cheap and flushing is not, so a
// checkpoint copies while its view is held and flushes after the view's writes go on.
type stagedBlobs struct {
	store *Store
	// tmp names the copy of each content by its digest.
	tmp map[string]string
	// stored are the contents that the store was found to hold intact.
	stored map[string]struct{}
}

func (s *Store) stageBlobs() *stagedBlobs {
	return &stagedBlobs{store: s, tmp: make(map[string]string), stored: make(map[string]struct{})}
}

// has reports whether the store or an earlier copy holds the content. It reads stored content once.
func (b *stagedBlobs) has(sha string, size int64) bool {
	if sha == "" {
		return false
	}
	if _, staged := b.tmp[sha]; staged {
		return true
	}
	if _, stored := b.stored[sha]; stored {
		return true
	}
	if _, err := b.store.VerifyBlob(sha, size); err != nil {
		return false
	}
	b.stored[sha] = struct{}{}
	return true
}

// keepOnly removes the copies of contents that sorted does not name.
func (b *stagedBlobs) keepOnly(sorted []string) {
	for sha, tmp := range b.tmp {
		if _, kept := slices.BinarySearch(sorted, sha); !kept {
			_ = os.Remove(tmp)
			delete(b.tmp, sha)
		}
	}
}

// add copies r and validates its digest and size. Content the store or an earlier copy holds is not kept twice.
func (b *stagedBlobs) add(r io.Reader, expectedSHA string, expectedSize int64) (string, error) {
	if expectedSHA != "" && !isHexSHA256(expectedSHA) {
		return "", fmt.Errorf("%w: invalid expected sha256 %q", ErrCorruptBlob, expectedSHA)
	}
	f, err := os.CreateTemp(b.store.blobsDir, ".blob-*.tmp")
	if err != nil {
		return "", err
	}
	kept := false
	defer func() {
		if !kept {
			_ = os.Remove(f.Name())
		}
	}()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), r)
	if err := errors.Join(err, f.Close()); err != nil {
		return "", fmt.Errorf("copy blob: %w", err)
	}
	actualSHA := hex.EncodeToString(h.Sum(nil))
	if (expectedSHA != "" && actualSHA != expectedSHA) || (expectedSize >= 0 && n != expectedSize) {
		return "", fmt.Errorf("%w: got sha=%s size=%d, want sha=%s size=%d", ErrCorruptBlob, actualSHA, n, expectedSHA, expectedSize)
	}
	if b.has(actualSHA, n) {
		return actualSHA, nil
	}
	b.tmp[actualSHA], kept = f.Name(), true
	return actualSHA, nil
}

// commit flushes every copy before it gets its final name, and the folder once after the last.
func (b *stagedBlobs) commit() error {
	for sha, tmp := range b.tmp {
		if err := flushBlob(tmp); err != nil {
			return fmt.Errorf("flush blob %s: %w", sha, err)
		}
		err := fseffect.RenameNoReplace(b.store.blobsDir, filepath.Base(tmp), sha)
		if errors.Is(err, fs.ErrExist) {
			// add found no intact blob there, so what has the name now is damaged or the same content.
			err = fseffect.Rename(b.store.blobsDir, filepath.Base(tmp), sha)
		}
		if err != nil {
			return err
		}
		delete(b.tmp, sha)
	}
	return syncDir(b.store.blobsDir)
}

// discard removes the copies that were not committed.
func (b *stagedBlobs) discard() {
	for _, tmp := range b.tmp {
		_ = os.Remove(tmp)
	}
	clear(b.tmp)
}

func flushBlob(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Chmod(0o400), fssync.File(f), f.Close())
}

func (s *Store) openBlob(sha string) (*os.File, error) {
	if sha == "" {
		return nil, ErrMissingBaseBlob
	}
	if !isHexSHA256(sha) {
		return nil, fmt.Errorf("%w: invalid blob sha256 %q", ErrCorruptBlob, sha)
	}
	f, err := os.Open(s.BlobPath(sha))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrMissingBaseBlob, sha)
	}
	return f, err
}

// VerifyBlob checks that the immutable blob exists and matches the expected SHA-256 and size.
func (s *Store) VerifyBlob(sha string, expectedSize int64) (string, error) {
	f, err := s.openBlob(sha)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	actual, n, err := hashCopy(io.Discard, f)
	if err != nil {
		return "", err
	}
	if actual != sha || (expectedSize >= 0 && n != expectedSize) {
		return "", fmt.Errorf("%w: blob %s got sha=%s size=%d, want size=%d", ErrCorruptBlob, sha, actual, n, expectedSize)
	}
	return s.BlobPath(sha), nil
}

// ReadBlob reads and verifies the full contents of a content-addressed blob.
func (s *Store) ReadBlob(sha string) ([]byte, error) {
	return s.readBlob(sha, -1)
}

// ReadBlobLimited refuses a blob above limit with textfile.ErrRawTooLarge, without reading it.
func (s *Store) ReadBlobLimited(sha string, limit int64) ([]byte, error) {
	return s.readBlob(sha, limit)
}

func (s *Store) readBlob(sha string, limit int64) ([]byte, error) {
	f, err := s.openBlob(sha)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if limit >= 0 && info.Size() > limit {
		return nil, textfile.ErrRawTooLarge
	}
	var body bytes.Buffer
	body.Grow(int(info.Size()) + bytes.MinRead)
	actual, _, err := hashCopy(&body, f)
	if err != nil {
		return nil, err
	}
	if actual != sha {
		return nil, fmt.Errorf("%w: %s", ErrCorruptBlob, sha)
	}
	return body.Bytes(), nil
}

func (s *Store) stageManifest(m Manifest, beforeSync func() error) error {
	if !isSafeStoreID(m.CheckpointID) {
		return fmt.Errorf("%w: invalid checkpoint id %q", ErrInvalidManifest, m.CheckpointID)
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: s.checkpointsDir, Rel: filepath.Join(m.CheckpointID, "manifest.json.tmp")},
		Source:   bytes.NewReader(raw),
		Mode:     0o400,
		DirMode:  0o700,
		BeforeCommit: func(fseffect.Target, fseffect.Result) error {
			if beforeSync != nil {
				return beforeSync()
			}
			return nil
		},
	})
	return err
}

// discardUnpublished removes what was written for a checkpoint unless it is published.
func (s *Store) discardUnpublished(checkpointID string) error {
	if !isSafeStoreID(checkpointID) {
		return nil
	}
	dir := filepath.Join(s.checkpointsDir, checkpointID)
	if _, err := os.Lstat(filepath.Join(dir, "manifest.json")); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Remove(filepath.Join(s.retentionDir, checkpointID+".json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.RemoveAll(dir)
}

func (s *Store) commitManifestAndLatest(checkpointID string) error {
	if !isSafeStoreID(checkpointID) {
		return fmt.Errorf("%w: invalid checkpoint id %q", ErrInvalidManifest, checkpointID)
	}
	cpDir := filepath.Join(s.checkpointsDir, checkpointID)
	if err := fseffect.Rename(cpDir, "manifest.json.tmp", "manifest.json"); err != nil {
		return err
	}
	if err := syncDir(s.checkpointsDir); err != nil {
		return err
	}
	return writeAtomicJSONOrText(s.rootDir, "latest", []byte(checkpointID+"\n"), 0o600)
}

func (s *Store) writeRetentionRecord(rec RetentionRecord) error {
	if !isSafeStoreID(rec.CheckpointID) {
		return fmt.Errorf("%w: invalid checkpoint id %q", ErrInvalidManifest, rec.CheckpointID)
	}
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicJSONOrText(s.retentionDir, rec.CheckpointID+".json", raw, 0o600)
}

func writeAtomicJSONOrText(dir, name string, raw []byte, mode fs.FileMode) error {
	_, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: dir, Rel: name},
		Source:   bytes.NewReader(raw),
		Mode:     mode,
		DirMode:  0o750,
	})
	return err
}

// RemoveCheckpoint stages the folder first so an interrupted removal can resume
// without exposing a partially deleted checkpoint. Other checkpoints may share its blobs.
func (s *Store) RemoveCheckpoint(checkpointID string) error {
	if !isSafeStoreID(checkpointID) {
		return fmt.Errorf("%w: invalid checkpoint id %q", ErrInvalidManifest, checkpointID)
	}
	if err := fseffect.Rename(s.rootDir, filepath.Join("checkpoints", checkpointID), filepath.Join("removing", checkpointID)); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return s.finishRemoval(checkpointID)
}

// FinishPendingRemovals completes any checkpoint removals that stopped after renaming out of
// the live checkpoints folder, clearing latest, removing the retention record, and deleting the
// staged folder in removing/.
func (s *Store) FinishPendingRemovals() error {
	entries, err := os.ReadDir(s.removingDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	var errs []error
	for _, entry := range entries {
		id := entry.Name()
		if !isSafeStoreID(id) {
			continue
		}
		if err := s.finishRemoval(id); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Store) finishRemoval(checkpointID string) error {
	latest, err := s.LatestCheckpointID()
	if err != nil && !errors.Is(err, ErrCheckpointNotFound) {
		return err
	}
	if latest == checkpointID {
		if err := os.Remove(filepath.Join(s.rootDir, "latest")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if err := os.Remove(filepath.Join(s.retentionDir, checkpointID+".json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.RemoveAll(filepath.Join(s.removingDir, checkpointID))
}

func syncDir(dirPath string) error {
	df, err := os.Open(dirPath)
	if err != nil {
		return err
	}
	sErr := fssync.File(df)
	cErr := df.Close()
	return errors.Join(sErr, cErr)
}
