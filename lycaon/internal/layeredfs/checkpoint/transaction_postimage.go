package checkpoint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

type postimageRecord struct {
	Version       int                     `json:"version"`
	TransactionID string                  `json:"transaction_id"`
	Index         int                     `json:"index"`
	Path          layeredfs.QualifiedPath `json:"path"`
	Xattrs        map[string][]byte       `json:"xattrs,omitempty"`
}

func (txn *Transaction) foldPostimages(tx *transactionJournal) error {
	if tx.Version != transactionVersion || !safeComponent(tx.ID) {
		return ErrInvalidManifest
	}
	entries, err := os.ReadDir(txn.postimagesDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			return ErrInvalidManifest
		}
		raw, err := os.ReadFile(filepath.Join(txn.postimagesDir(), entry.Name()))
		if err != nil {
			return err
		}
		if err := applyPostimageSidecar(entry.Name(), raw, tx); err != nil {
			return err
		}
	}
	return nil
}

func applyPostimageSidecar(name string, raw []byte, tx *transactionJournal) error {
	var rec postimageRecord
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&rec); err != nil {
		return ErrInvalidManifest
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return ErrInvalidManifest
	}
	if rec.Version != transactionVersion || rec.TransactionID != tx.ID || rec.Index < 0 || rec.Index >= len(tx.Targets) {
		return ErrInvalidManifest
	}
	if name != fmt.Sprintf("target-%06d.json", rec.Index) || rec.Path != tx.Targets[rec.Index].Path {
		return ErrInvalidManifest
	}
	tx.Targets[rec.Index].After.Xattrs = cloneXattrs(rec.Xattrs)
	if !validImage(tx.Targets[rec.Index].After) {
		return ErrInvalidManifest
	}
	return nil
}

// recordPostimage records attributes from an owned staging object before publication.
// Filesystems may add attributes at creation; predicting an empty set loses those facts.
func (txn *Transaction) recordPostimage(path layeredfs.QualifiedPath, file *os.File) error {
	if txn.journal.RollingBack {
		return nil
	}
	idx, ok := txn.index[path]
	if !ok {
		return fmt.Errorf("checkpoint: unrecorded promotion target %s", pathKey(path))
	}
	attrs, err := readFileXattrs(file)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		return err
	}
	target := &txn.journal.Targets[idx]
	if target.After.Mode != info.Mode().Perm() {
		return ErrStalePreviewTargetChanged
	}
	if maps.EqualFunc(target.After.Xattrs, attrs, bytes.Equal) {
		return nil
	}
	target.After.Xattrs = cloneXattrs(attrs)
	raw, err := json.Marshal(postimageRecord{
		Version:       transactionVersion,
		TransactionID: txn.journal.ID,
		Index:         idx,
		Path:          path,
		Xattrs:        target.After.Xattrs,
	})
	if err != nil {
		return err
	}
	return writeAtomicJSONOrText(txn.dir, filepath.Join("postimages", fmt.Sprintf("target-%06d.json", idx)), raw, 0o600)
}

// VerifyPostimages checks the journal's promised entries, including parents
// the transaction created along the way, before the caller commits its result.
func (txn *Transaction) VerifyPostimages(ctx context.Context, preview *PromotionPreview) error {
	if preview != nil && len(preview.PlannedChanges) > 0 && len(txn.journal.Targets) == 0 {
		return fmt.Errorf("%w: landing has no recorded targets", ErrStalePreviewTargetChanged)
	}
	if len(txn.journal.Roots) == 0 {
		return nil
	}
	txn.targets.holdRoots()
	defer txn.targets.releaseRoots()
	roots, err := txn.rootIdentities()
	if err != nil {
		return err
	}
	if !maps.EqualFunc(roots, txn.journal.Roots, sameRoot) {
		return ErrStalePreviewTargetChanged
	}
	if preview != nil {
		plan := newTargetPlan(txn.targets)
		for _, obs := range preview.TargetObservations {
			// If a path reached another place through a folder link, the
			// journal protects that place. Its name must still lead there.
			if obs.target.RootID == "" || plan.names.samePlace(obs.target, obs.Path) || txn.removedByParent(obs.Path) {
				continue
			}
			at, err := plan.locate(obs.Path)
			if err != nil {
				return err
			}
			if !plan.names.samePlace(at, obs.target) {
				return fmt.Errorf("%w: destination of %s changed", ErrStalePreviewTargetChanged, pathKey(obs.Path))
			}
		}
		if plan.names.unknown != nil {
			return plan.names.unknown
		}
	}
	for _, target := range txn.journal.Targets {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		current, err := txn.postimage(target.Path)
		if err != nil {
			return err
		}
		if !sameTarget(current, target.After) {
			return fmt.Errorf("%w: %s", ErrStalePreviewTargetChanged, pathKey(target.Path))
		}
		if source, linked := txn.hardLinks[target.Path]; linked {
			peer, err := txn.postimage(source)
			if err != nil {
				return err
			}
			if current.identity == "" || current.identity != peer.identity {
				return fmt.Errorf("%w: hard link %s", ErrStalePreviewTargetChanged, pathKey(target.Path))
			}
		}
	}
	return nil
}

// Never follow a new link where the transaction used a directory. A
// replacement of the whole tree may legitimately leave its children absent.
func (txn *Transaction) postimage(path layeredfs.QualifiedPath) (targetImage, error) {
	root, err := txn.targets.openTargetRoot(path.RootID)
	if err != nil {
		return targetImage{}, err
	}
	defer func() { _ = root.Close() }()
	dir := ""
	for name := range strings.SplitSeq(filepath.Dir(path.Rel), string(filepath.Separator)) {
		dir = filepath.Join(dir, name)
		info, err := root.Lstat(dir)
		if isAbsent(err) || err == nil && !info.IsDir() {
			return targetImage{Kind: layeredfs.EntryAbsent}, nil
		}
		if err != nil {
			return targetImage{}, err
		}
	}
	return txn.captureTarget(path)
}

// HasPostimage reports whether the transaction verifies this place, even
// when the choice to write it came from another name.
func (txn *Transaction) HasPostimage(path layeredfs.QualifiedPath) bool {
	_, known := txn.index[path]
	return known || txn.removedByParent(path)
}

// Replacing or deleting an entire folder also removes the entries
// beneath it, even when a child had already disappeared in the project.
func (txn *Transaction) removedByParent(path layeredfs.QualifiedPath) bool {
	for parent := range foldersAbove(path) {
		if index, ok := txn.index[parent]; ok && txn.journal.Targets[index].After.Kind != layeredfs.EntryDirectory {
			return true
		}
	}
	return false
}
