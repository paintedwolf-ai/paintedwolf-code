package recovery

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

type ancestorLandingState struct {
	landed    bool
	hadDirect bool
	dropped   map[layeredfs.QualifiedPath]bool
	undone    map[layeredfs.QualifiedPath]bool
}

func composeEffectiveStackedManifest(
	child checkpoint.Manifest,
	oldestToNewest []checkpoint.Manifest,
	ancestorStates map[string]ancestorLandingState,
	undoneEntries map[layeredfs.QualifiedPath]checkpoint.ManifestEntry,
) checkpoint.Manifest {
	if len(oldestToNewest) <= 1 {
		return child
	}
	landedFinalByPath := make(map[layeredfs.QualifiedPath]checkpoint.ManifestEntry)
	effectiveByPath := make(map[layeredfs.QualifiedPath]checkpoint.ManifestEntry)
	emittedUndone := make(map[layeredfs.QualifiedPath]bool)
	gitObjects := make(map[string]bool)
	mergedRefs := make(map[string]string)
	mergedRoots := make(map[string]checkpoint.RootGitRefs)
	var objectCheckpoints []string
	var unsaved []checkpoint.UnsavedRepository

	includeGit := func(m checkpoint.Manifest) {
		for _, oid := range m.PrivateGit.RetainedObjects {
			if oid != "" {
				gitObjects[oid] = true
			}
		}
		// Only the newest HEAD counts, and it may be on a branch again.
		delete(mergedRefs, checkpoint.DetachedHeadRef)
		maps.Copy(mergedRefs, m.PrivateGit.Refs)
		landed := ancestorStates[m.CheckpointID].landed
		if !landed {
			unsaved = append(unsaved, m.PrivateGit.Unsaved...)
		}
		for key, root := range m.PrivateGit.Roots {
			if root.Made {
				// The newest checkpoint with the repository has all of it.
				if !landed {
					mergedRoots[key] = root
				}
				continue
			}
			merged := mergedRoots[key]
			delete(merged.Refs, checkpoint.DetachedHeadRef)
			if merged.Refs == nil {
				merged.Refs = make(map[string]string, len(root.Refs))
			}
			maps.Copy(merged.Refs, root.Refs)
			merged.HeadRef = root.HeadRef
			mergedRoots[key] = merged
		}
		objectCheckpoints = append(objectCheckpoints, m.CheckpointID)
	}

	for _, m := range oldestToNewest {
		if st := ancestorStates[m.CheckpointID]; st.landed {
			if len(st.undone) > 0 {
				includeGit(m)
			}
			for _, e := range m.Entries {
				if st.undone[e.Path] && !emittedUndone[e.Path] {
					if undoneEntry, ok := undoneEntries[e.Path]; ok {
						mergeEntryIntoStackedMap(undoneEntry, nil, effectiveByPath)
						emittedUndone[e.Path] = true
					}
				}
				landedFinalByPath[e.Path] = e
			}
			continue
		}
		includeGit(m)
		for _, e := range m.Entries {
			mergeEntryIntoStackedMap(e, landedFinalByPath, effectiveByPath)
		}
	}

	var entries []checkpoint.ManifestEntry
	for _, e := range effectiveByPath {
		entries = append(entries, e)
	}
	slices.SortFunc(entries, func(a, b checkpoint.ManifestEntry) int {
		return strings.Compare(a.Path.RootID+":"+a.Path.Rel, b.Path.RootID+":"+b.Path.Rel)
	})

	var retainedOIDs []string
	for oid := range gitObjects {
		retainedOIDs = append(retainedOIDs, oid)
	}
	slices.Sort(retainedOIDs)

	var chainKey strings.Builder
	for _, m := range oldestToNewest {
		chainKey.WriteString(m.CheckpointID)
		st := ancestorStates[m.CheckpointID]
		switch {
		case !st.landed:
			chainKey.WriteString(":U;")
		case len(st.undone) == 0:
			chainKey.WriteString(":L;")
		default:
			chainKey.WriteString(":P:")
			undoneKeys := make([]string, 0, len(st.undone))
			for qp := range st.undone {
				undoneKeys = append(undoneKeys, qp.RootID+":"+qp.Rel)
			}
			slices.Sort(undoneKeys)
			chainKey.WriteString(strings.Join(undoneKeys, ","))
			chainKey.WriteString(";")
		}
	}
	sum := sha256.Sum256([]byte(chainKey.String()))
	effID := "eff-" + child.CheckpointID + "-" + hex.EncodeToString(sum[:6])

	out := child
	out.CheckpointID = effID
	out.Entries = entries
	out.PrivateGit = checkpoint.PrivateGitSnapshot{
		HeadRef:           child.PrivateGit.HeadRef,
		Refs:              mergedRefs,
		RetainedObjects:   retainedOIDs,
		Roots:             mergedRoots,
		ObjectCheckpoints: objectCheckpoints,
		Unsaved:           slices.Compact(slices.SortedFunc(slices.Values(unsaved), compareUnsaved)),
	}
	return out
}

func compareUnsaved(a, b checkpoint.UnsavedRepository) int {
	return cmp.Or(strings.Compare(a.Path.RootID, b.Path.RootID), strings.Compare(a.Path.Rel, b.Path.Rel), strings.Compare(a.Reason, b.Reason))
}

func mergeEntryIntoStackedMap(
	e checkpoint.ManifestEntry,
	landedFinalByPath map[layeredfs.QualifiedPath]checkpoint.ManifestEntry,
	effectiveByPath map[layeredfs.QualifiedPath]checkpoint.ManifestEntry,
) {
	prev, exists := effectiveByPath[e.Path]
	if !exists {
		merged := e
		if landed, ok := landedFinalByPath[e.Path]; ok {
			merged.Base = baseCaptureFromEntryFinal(landed)
		} else {
			merged.Base.Layer = layeredfs.LayerTrunk
		}
		if merged.Base.Kind == layeredfs.EntryAbsent && (merged.Deleted || merged.Kind == layeredfs.EntryAbsent) {
			return
		}
		effectiveByPath[e.Path] = merged
		return
	}

	rootBase := prev.Base
	rootBase.Layer = layeredfs.LayerTrunk
	if rootBase.Kind == layeredfs.EntryAbsent && (e.Deleted || e.Kind == layeredfs.EntryAbsent) {
		delete(effectiveByPath, e.Path)
		return
	}

	merged := e
	merged.Base = rootBase
	merged.DirectoryReplaced = prev.DirectoryReplaced || e.DirectoryReplaced ||
		(!e.Deleted && layeredfs.ReplacesDirectory(rootBase.Kind, e.Kind))
	merged.CandidateBases = append(append([]layeredfs.BaseCapture(nil), prev.CandidateBases...), e.CandidateBases...)
	effectiveByPath[e.Path] = merged
}

func baseCaptureFromEntryFinal(e checkpoint.ManifestEntry) layeredfs.BaseCapture {
	if e.Deleted || e.Kind == layeredfs.EntryAbsent {
		return layeredfs.BaseCapture{
			Path:       e.Path,
			Layer:      layeredfs.LayerTrunk,
			Kind:       layeredfs.EntryAbsent,
			CapturedAt: time.Now().UTC(),
		}
	}
	return layeredfs.BaseCapture{
		Path:       e.Path,
		Layer:      layeredfs.LayerTrunk,
		Kind:       e.Kind,
		Mode:       e.Final.Mode,
		Size:       e.Final.Size,
		ModTime:    e.Final.ModTime,
		SHA256:     e.Final.SHA256,
		LinkTarget: e.Final.LinkTarget,
		Xattrs:     maps.Clone(e.Final.Xattrs),
		CapturedAt: time.Now().UTC(),
	}
}
