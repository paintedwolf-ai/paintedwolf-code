package observation

import (
	"crypto/sha256"
	"encoding/hex"
	"github.com/lycaon/lycaon/internal/fspath"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

func hashBoundedFile(absPath string, fileSize, maxBytes int64) (string, int64, bool) {
	if fileSize < 0 || fileSize > maxBytes {
		return "", 0, false
	}
	f, err := os.Open(absPath)
	if err != nil {
		return "", 0, false
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxBytes+1))
	if err != nil || n > maxBytes {
		return "", 0, false
	}
	return hex.EncodeToString(h.Sum(nil)), n, true
}

func advanceGenerationLocked(t *Tracker, rootID string, requestedGen uint64) {
	t.store.sourceGen++
	if requestedGen > t.store.sourceGen {
		t.store.sourceGen = requestedGen
	}
	if rootID != "" {
		t.store.rootGens[rootID] = t.store.sourceGen
	}
}

func populateTrunkChangeFromDiskLocked(t *Tracker, ev *TrunkChangeEvent, qpath layeredfs.QualifiedPath) {
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = t.clock()
	}
	if ev.Kind == TrunkDelete {
		return
	}
	rootSpec, ok := t.rootsByID[qpath.RootID]
	if !ok || rootSpec.TrunkPath == "" {
		return
	}
	absPath := filepath.Join(rootSpec.TrunkPath, filepath.FromSlash(qpath.Rel))
	info, err := os.Lstat(absPath)
	if err != nil {
		return
	}
	if ev.NewSize == 0 {
		ev.NewSize = info.Size()
	}
	if ev.NewModTimeNS == 0 {
		ev.NewModTimeNS = info.ModTime().UnixNano()
	}
	if observed := fspath.ObserveFile(info); observed.Known && ev.NewIno == 0 {
		ev.NewIno, ev.NewDev = observed.Identity.Inode, observed.Identity.Device
	}
	if ev.NewSHA256 == "" && info.Mode().IsRegular() {
		if digest, n, ok := hashBoundedFile(absPath, info.Size(), layeredfs.MaxObservedDigestBytes); ok {
			ev.NewSHA256 = digest
			ev.NewSize = n
		}
	}
}

func isPrivateOrRetainedPathLocked(t *Tracker, qpath layeredfs.QualifiedPath) bool {
	if t.core != nil {
		if _, hasCapturedBase := t.core.CapturedBase(qpath); hasCapturedBase {
			return true
		}
	}
	indices := t.store.obsByPath[qpath]
	for i := len(indices) - 1; i >= 0; i-- {
		if t.store.observations[indices[i]].Layer == layeredfs.LayerPrivate {
			return true
		}
	}
	return false
}

// recordParentFolderChangeLocked records a trunk directory mutation in trunkState
// and marks prior directory observations stale when an entry is created, deleted,
// or renamed in that folder.
func recordParentFolderChangeLocked(t *Tracker, child layeredfs.QualifiedPath, ev TrunkChangeEvent, gen uint64) {
	if child.Rel == "" || child.Rel == "." {
		return
	}
	parentDir, _ := splitParentAndName(child)
	t.coherence.trunkState[parentDir] = recordedTrunkState{
		kind:       ev.Kind,
		generation: gen,
		updatedAt:  t.clock(),
	}
	if !isPrivateOrRetainedPathLocked(t, parentDir) {
		markTrunkPathObservationsStaleLocked(t, parentDir, ev)
	}
}

// markTrunkPathObservationsStaleLocked checks prior trunk observations for qpath against ev.
// It never uses timestamp equality alone as proof that an observed version is unchanged.
func markTrunkPathObservationsStaleLocked(t *Tracker, qpath layeredfs.QualifiedPath, ev TrunkChangeEvent) {
	indices := t.store.obsByPath[qpath]
	for _, idx := range indices {
		obs := t.store.observations[idx]
		if obs.Layer != layeredfs.LayerTrunk {
			continue
		}
		if !observationAffectedByTrunkChange(obs, ev) {
			continue
		}
		t.coherence.staleObsIDs[obs.ObservationID] = StaleReasonObservedDependencyChanged
		t.coherence.pendingNotice[qpath] = struct{}{}
		t.coherence.pendingObsRefs[obs.ObservationID] = struct{}{}
	}
}

func observationAffectedByTrunkChange(obs SourceObservation, ev TrunkChangeEvent) bool {
	if ev.Kind == TrunkDelete || ev.Kind == TrunkRename || ev.Kind == TrunkAtomicReplace || ev.Kind == TrunkCreate {
		return true
	}
	if obs.SHA256 != "" && ev.NewSHA256 != "" {
		return obs.SHA256 != ev.NewSHA256
	}
	if obs.Ino != 0 && ev.NewIno != 0 && obs.Ino != ev.NewIno {
		return true
	}
	if obs.Size != ev.NewSize {
		return true
	}
	// Never treat identical timestamps without matching content digest as proof of unchanged version.
	return true
}

func buildTrunkInvalidationsLocked(
	t *Tracker,
	qpath layeredfs.QualifiedPath,
	ev TrunkChangeEvent,
	gen uint64,
) []InvalidationEvent {
	if !t.facts.Live() || !t.facts.SupportsInvalidation {
		return nil
	}
	parentDir, childName := splitParentAndName(qpath)
	_, wasNegative := t.store.negativeLookups[qpath]
	delete(t.store.negativeLookups, qpath)

	var events []InvalidationEvent
	if (wasNegative || ev.Kind == TrunkCreate) && t.facts.SupportsNegativeLookupInvalidation {
		events = append(events, InvalidationEvent{
			Kind:             InvalidateNegativeName,
			ViewID:           t.viewID,
			Path:             qpath,
			ParentDir:        parentDir,
			ChildName:        childName,
			SourceGeneration: gen,
			Reason:           string(ev.Kind),
		})
	}
	events = append(events,
		InvalidationEvent{
			Kind:             InvalidateAttr,
			ViewID:           t.viewID,
			Path:             qpath,
			SourceGeneration: gen,
			Reason:           string(ev.Kind),
		},
		InvalidationEvent{
			Kind:             InvalidateEntry,
			ViewID:           t.viewID,
			Path:             qpath,
			ParentDir:        parentDir,
			ChildName:        childName,
			SourceGeneration: gen,
			Reason:           string(ev.Kind),
		},
	)
	if ev.PreviousPath != nil {
		prev := normalizeQPath(*ev.PreviousPath)
		prevParent, prevChild := splitParentAndName(prev)
		events = append(events, InvalidationEvent{
			Kind:             InvalidateEntry,
			ViewID:           t.viewID,
			Path:             prev,
			ParentDir:        prevParent,
			ChildName:        prevChild,
			SourceGeneration: gen,
			Reason:           string(ev.Kind),
		})
	}
	if ev.Kind == TrunkCreate || ev.Kind == TrunkDelete || ev.Kind == TrunkRename || ev.Kind == TrunkAtomicReplace {
		events = append(events, InvalidationEvent{
			Kind:             InvalidateDirectory,
			ViewID:           t.viewID,
			Path:             parentDir,
			ParentDir:        parentDir,
			ChildName:        childName,
			SourceGeneration: gen,
			Reason:           string(ev.Kind),
		})
	}
	return events
}

func splitParentAndName(qpath layeredfs.QualifiedPath) (layeredfs.QualifiedPath, string) {
	if qpath.Rel == "." || qpath.Rel == "" {
		return layeredfs.QualifiedPath{RootID: qpath.RootID, Rel: "."}, "."
	}
	slash := strings.LastIndexByte(qpath.Rel, '/')
	if slash < 0 {
		return layeredfs.QualifiedPath{RootID: qpath.RootID, Rel: "."}, qpath.Rel
	}
	return layeredfs.QualifiedPath{RootID: qpath.RootID, Rel: qpath.Rel[:slash]}, qpath.Rel[slash+1:]
}

func sortQualifiedPaths(paths []layeredfs.QualifiedPath) {
	sort.Slice(paths, func(i, j int) bool {
		if paths[i].RootID != paths[j].RootID {
			return paths[i].RootID < paths[j].RootID
		}
		return paths[i].Rel < paths[j].Rel
	})
}

func rootGenLocked(t *Tracker, rootID string) uint64 {
	if gen, ok := t.store.rootGens[rootID]; ok && gen > 0 {
		return gen
	}
	return t.store.sourceGen
}

func watchEpochLocked(t *Tracker, rootID string) WatchEpoch {
	if t == nil {
		return WatchEpoch{}
	}
	if t.watchEpoch != nil {
		trunkPath := ""
		if spec, ok := t.rootsByID[rootID]; ok {
			trunkPath = spec.TrunkPath
		}
		if ep := t.watchEpoch(rootID, trunkPath); ep.Valid() {
			return ep
		}
	}
	return t.coherence.openingEpochByRoot[rootID]
}

func normalizeQPath(qp layeredfs.QualifiedPath) layeredfs.QualifiedPath {
	rel := filepath.ToSlash(qp.Rel)
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" {
		rel = "."
	} else {
		rel = filepath.ToSlash(filepath.Clean(rel))
	}
	return layeredfs.QualifiedPath{RootID: qp.RootID, Rel: rel}
}
