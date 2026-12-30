package checkpoint

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// GitChangeState holds a read-only snapshot of the view's current private Git
// state for comparison with the parent checkpoint or initial repository state.
type GitChangeState struct {
	Snapshot           PrivateGitSnapshot
	ChangedFromInitial bool
}

// HasChangesSinceParent reports whether the view's current non-Git changes or
// private Git state differ from the lane's cumulative state at parentID (or
// from the lane base when parentID is empty), without writing blobs or staging
// a manifest.
func (p *Publisher) HasChangesSinceParent(ctx context.Context, parentID string, gitState *GitChangeState) (bool, error) {
	cb := p.cfg.Callbacks
	var releaseBar func() error
	if cb.AcquireAdapterBarrier != nil {
		_, rel, err := cb.AcquireAdapterBarrier(ctx)
		if err != nil {
			return false, err
		}
		releaseBar = rel
	} else {
		token, err := p.cfg.Core.BeginCheckpointBarrier(ctx)
		if err != nil {
			return false, err
		}
		releaseBar = func() error { return p.cfg.Core.EndCheckpointBarrier(token) }
	}
	defer func() { _ = releaseBar() }()

	enumerated, err := p.cfg.Core.EnumerateChanges(true)
	if err != nil {
		return false, err
	}
	entries := make([]ManifestEntry, 0, len(enumerated))
	for _, ce := range enumerated {
		if layeredfs.IsGitMetadataPath(ce.Path.Rel) {
			continue
		}
		if !ce.Deleted && ce.Kind == layeredfs.EntryRegular && ce.Final.SHA256 == "" {
			sha, hErr := p.hashWorkingNode(ce)
			if hErr != nil {
				return false, hErr
			}
			ce.Final.SHA256 = sha
		}
		entries = append(entries, ManifestEntry{
			Path:              ce.Path,
			Kind:              ce.Kind,
			Deleted:           ce.Deleted,
			DirectoryReplaced: ce.DirectoryReplaced,
			ContentChanged:    ce.ContentChanged,
			MetadataChanged:   ce.MetadataChanged,
			Final:             ce.Final,
			Base:              ce.Base,
		})
	}
	if strings.TrimSpace(parentID) == "" {
		if len(entries) > 0 {
			return true, nil
		}
		return gitState != nil && gitState.ChangedFromInitial, nil
	}
	rebased, _, err := p.rebaseEntriesAgainstParent(parentID, entries, false)
	if err != nil {
		return false, err
	}
	if len(rebased) > 0 {
		return true, nil
	}
	if gitState == nil {
		return false, nil
	}
	parentManifest, err := p.cfg.Store.LoadManifest(parentID)
	if err != nil {
		return false, err
	}
	return !privateGitSnapshotsEqual(gitState.Snapshot, parentManifest.PrivateGit), nil
}

func privateGitSnapshotsEqual(a, b PrivateGitSnapshot) bool {
	if a.HeadRef != b.HeadRef || a.IndexDigest != b.IndexDigest {
		return false
	}
	if !maps.Equal(a.Refs, b.Refs) {
		return false
	}
	if len(a.Roots) != len(b.Roots) {
		return false
	}
	for id, ar := range a.Roots {
		br, ok := b.Roots[id]
		if !ok || ar.HeadRef != br.HeadRef || ar.IndexDigest != br.IndexDigest || !maps.Equal(ar.Refs, br.Refs) {
			return false
		}
	}
	return true
}

func (p *Publisher) hashWorkingNode(ce layeredfs.ChangeEntry) (string, error) {
	rc, err := p.cfg.Core.OpenBackingReader(ce.NodeID, ce.Generation)
	if err != nil {
		return "", err
	}
	defer func() { _ = rc.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, rc); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// rebaseEntriesAgainstParent computes the delta between the lane's cumulative
// state at parentID and the current workspace entries (both measured from the
// lane's initial base). Paths unchanged since parentID are omitted; paths
// reverted or deleted since parentID are emitted with parentID's final state as
// their LayerParent base.
func (p *Publisher) rebaseEntriesAgainstParent(parentID string, current []ManifestEntry, persistBlobs bool) ([]ManifestEntry, []string, error) {
	laneChain, err := p.cfg.Store.loadLaneCheckpointChain(parentID, p.cfg.WorkerID)
	if err != nil {
		return nil, nil, err
	}
	prevByPath := make(map[layeredfs.QualifiedPath]ManifestEntry)
	for _, m := range laneChain {
		for _, e := range m.Entries {
			if prev, exists := prevByPath[e.Path]; !exists {
				prevByPath[e.Path] = e
			} else {
				updated := e
				updated.Base = prev.Base
				prevByPath[e.Path] = updated
			}
		}
	}

	curByPath := make(map[layeredfs.QualifiedPath]ManifestEntry, len(current))
	for _, e := range current {
		curByPath[e.Path] = e
	}

	pathSet := make(map[layeredfs.QualifiedPath]struct{}, len(curByPath)+len(prevByPath))
	for qp := range curByPath {
		pathSet[qp] = struct{}{}
	}
	for qp := range prevByPath {
		pathSet[qp] = struct{}{}
	}
	allPaths := make([]layeredfs.QualifiedPath, 0, len(pathSet))
	for qp := range pathSet {
		allPaths = append(allPaths, qp)
	}
	slices.SortFunc(allPaths, func(a, b layeredfs.QualifiedPath) int {
		return strings.Compare(a.RootID+":"+a.Rel, b.RootID+":"+b.Rel)
	})

	var out []ManifestEntry
	var extraBlobs []string
	addBlob := func(sha string) {
		if sha != "" {
			extraBlobs = append(extraBlobs, sha)
		}
	}

	for _, qp := range allPaths {
		cur, hasCur := curByPath[qp]
		prev, hasPrev := prevByPath[qp]
		switch {
		case hasCur && !hasPrev:
			out = append(out, cur)
		case hasCur && hasPrev:
			if sameManifestFinal(prev, cur) {
				continue
			}
			entry := cur
			entry.Base = baseCaptureFromParentFinal(prev)
			entry.DirectoryReplaced = dirReplacementBetween(prev, entry)
			if entry.Base.Kind == layeredfs.EntryRegular {
				addBlob(entry.Base.SHA256)
			}
			out = append(out, entry)
		case !hasCur && hasPrev:
			live, hasLive, lErr := p.readLiveManifestEntry(qp, prev, persistBlobs)
			if lErr != nil {
				return nil, nil, lErr
			}
			if !hasLive {
				if prev.Deleted || prev.Kind == layeredfs.EntryAbsent {
					continue
				}
				base := baseCaptureFromParentFinal(prev)
				if base.Kind == layeredfs.EntryRegular {
					addBlob(base.SHA256)
				}
				out = append(out, ManifestEntry{
					Path:           qp,
					Kind:           layeredfs.EntryAbsent,
					Deleted:        true,
					ContentChanged: true,
					Base:           base,
				})
				continue
			}
			if sameManifestFinal(prev, live) {
				continue
			}
			live.Base = baseCaptureFromParentFinal(prev)
			live.DirectoryReplaced = dirReplacementBetween(prev, live)
			if live.Base.Kind == layeredfs.EntryRegular {
				addBlob(live.Base.SHA256)
			}
			if live.Kind == layeredfs.EntryRegular {
				addBlob(live.Final.SHA256)
			}
			out = append(out, live)
		}
	}
	return out, extraBlobs, nil
}

// readLiveManifestEntry inspects the live view for qp when qp is not in
// Core.EnumerateChanges (either because the worker reverted it to trunk or
// because trunk caught up after an earlier landing and rebuild).
func (p *Publisher) readLiveManifestEntry(qp layeredfs.QualifiedPath, prev ManifestEntry, persistBlobs bool) (ManifestEntry, bool, error) {
	if p.cfg.Core == nil {
		if prev.Base.Kind == layeredfs.EntryAbsent {
			return ManifestEntry{}, false, nil
		}
		return ManifestEntry{
			Path:           qp,
			Kind:           prev.Base.Kind,
			ContentChanged: true,
			Final:          changeFinalFromBase(prev.Base),
		}, true, nil
	}
	attr, err := p.cfg.Core.Lstat(qp)
	if err != nil {
		// A parent directory replaced by a file leaves nothing at the path.
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return ManifestEntry{}, false, nil
		}
		return ManifestEntry{}, false, err
	}
	entry := ManifestEntry{
		Path:           qp,
		Kind:           attr.Kind,
		ContentChanged: true,
		Final: layeredfs.ChangeFinalAttr{
			Mode:       attr.Mode,
			Size:       attr.Size,
			ModTime:    attr.ModTime,
			LinkTarget: attr.LinkTarget,
			Xattrs:     attr.Xattrs,
		},
	}
	switch attr.Kind {
	case layeredfs.EntryRegular:
		raw, rErr := p.cfg.Core.ReadFile(qp)
		if rErr != nil {
			return ManifestEntry{}, false, rErr
		}
		sum := sha256.Sum256(raw)
		sha := hex.EncodeToString(sum[:])
		if persistBlobs && p.cfg.Store != nil {
			if _, _, wErr := p.cfg.Store.WriteBlobBytes(raw); wErr != nil {
				return ManifestEntry{}, false, wErr
			}
		}
		entry.Final.SHA256 = sha
		entry.Final.Size = int64(len(raw))
	case layeredfs.EntrySymlink:
		target, rErr := p.cfg.Core.Readlink(qp)
		if rErr != nil {
			return ManifestEntry{}, false, rErr
		}
		entry.Final.LinkTarget = target
	case layeredfs.EntryDirectory:
	default:
	}
	return entry, true, nil
}

// loadLaneCheckpointChain walks parentID back through checkpoints published on
// this lane (same WorkerID), stopping at the lane's initial external parent
// checkpoints, and returns them oldest to newest.
func (s *Store) loadLaneCheckpointChain(parentID, workerID string) ([]Manifest, error) {
	seen := make(map[string]bool)
	var newestToOldest []Manifest
	cur := parentID
	for cur != "" {
		if seen[cur] {
			return nil, ErrInvalidManifest
		}
		seen[cur] = true
		m, err := s.LoadManifest(cur)
		if err != nil {
			return nil, err
		}
		if m.WorkerID != workerID {
			break
		}
		newestToOldest = append(newestToOldest, m)
		if len(m.ParentCheckpoints) == 0 {
			break
		}
		cur = m.ParentCheckpoints[0]
	}
	slices.Reverse(newestToOldest)
	return newestToOldest, nil
}

func baseCaptureFromParentFinal(prev ManifestEntry) layeredfs.BaseCapture {
	if prev.Deleted || prev.Kind == layeredfs.EntryAbsent {
		return layeredfs.BaseCapture{
			Path:       prev.Path,
			Layer:      layeredfs.LayerParent,
			Kind:       layeredfs.EntryAbsent,
			CapturedAt: time.Now().UTC(),
		}
	}
	return layeredfs.BaseCapture{
		Path:       prev.Path,
		Layer:      layeredfs.LayerParent,
		Kind:       prev.Kind,
		Mode:       prev.Final.Mode,
		Size:       prev.Final.Size,
		ModTime:    prev.Final.ModTime,
		SHA256:     prev.Final.SHA256,
		LinkTarget: prev.Final.LinkTarget,
		Xattrs:     maps.Clone(prev.Final.Xattrs),
		CapturedAt: time.Now().UTC(),
	}
}

func changeFinalFromBase(base layeredfs.BaseCapture) layeredfs.ChangeFinalAttr {
	return layeredfs.ChangeFinalAttr{
		Mode:       base.Mode,
		Size:       base.Size,
		ModTime:    base.ModTime,
		SHA256:     base.SHA256,
		LinkTarget: base.LinkTarget,
		Xattrs:     maps.Clone(base.Xattrs),
	}
}

func sameManifestFinal(a, b ManifestEntry) bool {
	aAbsent := a.Deleted || a.Kind == layeredfs.EntryAbsent
	bAbsent := b.Deleted || b.Kind == layeredfs.EntryAbsent
	if aAbsent || bAbsent {
		return aAbsent == bAbsent
	}
	if a.Kind != b.Kind {
		return false
	}
	if a.Final.Mode.Perm() != b.Final.Mode.Perm() {
		return false
	}
	switch a.Kind {
	case layeredfs.EntryRegular:
		if a.Final.SHA256 != b.Final.SHA256 || a.Final.Size != b.Final.Size {
			return false
		}
	case layeredfs.EntrySymlink:
		if a.Final.LinkTarget != b.Final.LinkTarget {
			return false
		}
	case layeredfs.EntryDirectory:
	default:
	}
	return equalXattrs(a.Final.Xattrs, b.Final.Xattrs)
}

func equalXattrs(a, b map[string][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		bv, ok := b[k]
		if !ok || !bytes.Equal(v, bv) {
			return false
		}
	}
	return true
}

func dirReplacementBetween(prev, next ManifestEntry) bool {
	if next.Deleted || next.Kind == layeredfs.EntryAbsent {
		return false
	}
	if prev.Deleted || prev.Kind == layeredfs.EntryAbsent {
		return false
	}
	return (prev.Kind == layeredfs.EntryDirectory && next.Kind != layeredfs.EntryDirectory) ||
		(prev.Kind != layeredfs.EntryDirectory && next.Kind == layeredfs.EntryDirectory)
}
