package blobstore

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/sandbox"
)

var errRemoveIneligible = errors.New("blobstore: entry changed or newer than cutoff")

// RemoveAtBefore removes a path last written before cutoff.
func (s Store) RemoveAtBefore(rel string, cutoff time.Time) (bool, error) {
	if strings.TrimSpace(s.Root) == "" {
		return false, ErrNoStore
	}
	rel = filepath.ToSlash(strings.TrimSpace(rel))
	if rel == "" || filepath.IsAbs(rel) || sandbox.HasParentTraversal(rel) {
		return false, fmt.Errorf("blobstore: invalid relative path %q", rel)
	}
	cleanRel := filepath.Clean(filepath.FromSlash(rel))
	if cleanRel == "." || !filepath.IsLocal(cleanRel) {
		return false, fmt.Errorf("blobstore: invalid relative path %q", rel)
	}
	state, releaseState := s.acquireState()
	defer releaseState()
	state.mu.Lock()
	defer state.mu.Unlock()

	candidate, done, err := s.observeRemoval(cleanRel, cutoff)
	if done || err != nil {
		return done, err
	}
	if candidate == nil {
		return false, nil
	}
	return s.commitRemoval(cleanRel, candidate, cutoff)
}

// observeRemoval reads the entry a removal would unlink. done reports an
// already absent entry; a nil candidate without done is a newer entry.
func (s Store) observeRemoval(cleanRel string, cutoff time.Time) (candidate os.FileInfo, done bool, err error) {
	heldRoot, err := os.OpenRoot(s.Root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = heldRoot.Close() }()

	info, err := heldRoot.Lstat(cleanRel)
	if errors.Is(err, os.ErrNotExist) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("blobstore: refusing to remove non-regular entry %q", filepath.ToSlash(cleanRel))
	}
	if !cutoff.IsZero() && !info.ModTime().Before(cutoff) {
		return nil, false, nil
	}
	return info, false, nil
}

// commitRemoval unlinks the observed entry only while the live entry is still
// that file and still older than cutoff.
func (s Store) commitRemoval(cleanRel string, observed os.FileInfo, cutoff time.Time) (bool, error) {
	req := fseffect.RemoveRequest{Kind: fseffect.RemoveFile,
		Location: fseffect.Location{Root: s.Root, Rel: cleanRel},
		BeforeCommit: func(target fseffect.Target) error {
			live, statErr := target.Lstat()
			if statErr != nil {
				return statErr
			}
			if !live.Mode().IsRegular() || !os.SameFile(observed, live) {
				return errRemoveIneligible
			}
			if !cutoff.IsZero() && !live.ModTime().Before(cutoff) {
				return errRemoveIneligible
			}
			return nil
		},
	}
	if _, err := fseffect.Remove(req); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		if errors.Is(err, errRemoveIneligible) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Resolve looks up a blob by ID.
func (s Store) Resolve(id string) (Blob, error) {
	if !s.Available() {
		return Blob{}, ErrNoStore
	}
	rel, name, f, err := s.openEntry(id)
	if err != nil {
		return Blob{}, err
	}
	defer func() { _ = f.Close() }()
	// The on-disk file holds a compressed body; Blob.Size is the plaintext
	// contract every caller budgets against, so it is measured, not stat'd.
	size, err := plaintextSizeReader(f)
	if err != nil {
		return Blob{}, fmt.Errorf("blobstore: measure blob %s: %w", id, err)
	}
	return Blob{ID: id, Rel: rel, Name: name, Size: size}, nil
}

// findEntry locates a blob's stored file without reading its body.
func (s Store) findEntry(id string) (rel string, err error) {
	rel, _, f, err := s.openEntry(id)
	if err != nil {
		return "", err
	}
	_ = f.Close()
	return rel, nil
}

// openEntry opens a blob's regular file beneath the held blob data root.
func (s Store) openEntry(id string) (rel, name string, file *os.File, err error) {
	if !isHexDigest(id) {
		return "", "", nil, fmt.Errorf("%w: %q is not an attachment id", ErrNotFound, id)
	}
	dataRoot, err := os.OpenRoot(s.dataRoot())
	if err != nil {
		return "", "", nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	defer func() { _ = dataRoot.Close() }()

	digestRoot, err := dataRoot.OpenRoot(id)
	if err != nil {
		return "", "", nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	defer func() { _ = digestRoot.Close() }()

	dir, err := digestRoot.Open(".")
	if err != nil {
		return "", "", nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	entries, readErr := dir.ReadDir(-1)
	_ = dir.Close()
	if readErr != nil || len(entries) == 0 {
		return "", "", nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	for _, e := range entries {
		if e.IsDir() || e.Type()&os.ModeSymlink != 0 {
			continue
		}
		linfo, lerr := digestRoot.Lstat(e.Name())
		if lerr != nil || linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
			continue
		}
		f, oerr := digestRoot.Open(e.Name())
		if oerr != nil {
			continue
		}
		finfo, serr := f.Stat()
		if serr != nil || !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
			_ = f.Close()
			continue
		}
		return filepath.ToSlash(filepath.Join(strings.Trim(s.Dir, "/"), id, e.Name())), e.Name(), f, nil
	}
	return "", "", nil, fmt.Errorf("%w: %s", ErrNotFound, id)
}

// plaintextSizeReader streams and discards a compressed blob from an already
// opened handle to measure its decoded length without materializing the body.
func plaintextSizeReader(r io.Reader) (int64, error) {
	dec, err := zstd.NewReader(r)
	if err != nil {
		return 0, err
	}
	defer dec.Close()
	return io.Copy(io.Discard, dec)
}
