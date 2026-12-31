package adapter

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// ReadCopyChanges captures the physical tree under exclusive use. A private
// capture cannot publish, refresh the serving view, or chmod the worker tree.
func ReadCopyChanges(ctx context.Context, req ReopenRequest, roots []PreparedRoot) (entries []layeredfs.ChangeEntry, err error) {
	header, records, err := loadStatManifest(req.StatManifestPath)
	if err != nil {
		return nil, err
	}
	if req.ViewID == "" || header.ViewID != req.ViewID || !slices.Equal(header.Roots, manifestRootsOf(roots)) {
		return nil, fmt.Errorf("different preparation for view %q", req.ViewID)
	}
	for _, root := range roots {
		if info, err := os.Lstat(root.PristinePath); err != nil || !info.IsDir() {
			return nil, errors.Join(fmt.Errorf("missing copy base %q", root.PristinePath), err)
		}
	}
	if err := os.MkdirAll(req.RuntimeDir, 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(req.RuntimeDir, "inspection-")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(tmp)) }()
	state, err := NewEagerCopyAdapter().reopenCopy(ReopenRequest{
		ViewID: "inspection", RuntimeDir: tmp, StatManifestPath: req.StatManifestPath, ParentLayers: req.ParentLayers,
	}, header, records)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, state.view.Core.ReleaseView()) }()
	state.capture.readOnly = true
	if err := state.capture.capture(ctx, state.view); err != nil {
		return nil, err
	}
	if err := state.capture.checkCopyLinks(); err != nil {
		return nil, err
	}
	return state.view.Core.EnumerateChanges(true)
}

// A per-file capture cannot certify a change in which names share a file.
func (s *statCapture) checkCopyLinks() error {
	before, after := make(map[uint64]int), make(map[uint64]int)
	for _, rec := range s.manifest {
		if rec.Kind == layeredfs.EntryRegular {
			before[rec.Ino]++
		}
	}
	for _, rec := range s.current {
		if rec.Kind == layeredfs.EntryRegular {
			after[rec.Ino]++
		}
	}
	for _, records := range []map[layeredfs.QualifiedPath]statRecord{s.manifest, s.current} {
		for q := range records {
			a, b := s.manifest[q].Ino, s.current[q].Ino
			if a != b && (a != 0 && before[a] > 1 || b != 0 && after[b] > 1) {
				return fmt.Errorf("changed hard link at %v", q)
			}
		}
	}
	return nil
}

// CopyMetadata binds the attributes and shared file identity to the final walk.
func CopyMetadata(path string, info fs.FileInfo) ([32]byte, error) {
	attrs, err := readPathXattrs(path)
	if err != nil {
		return [32]byte{}, err
	}
	var link seedFileID
	if info.Mode().IsRegular() {
		link, _ = sharedFileID(info)
	}
	return sha256.Sum256([]byte(fmt.Sprintf("%v %q", link, attrs))), nil
}
