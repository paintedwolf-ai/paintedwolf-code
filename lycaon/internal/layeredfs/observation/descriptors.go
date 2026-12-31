package observation

import (
	"fmt"
	"github.com/lycaon/lycaon/internal/fspath"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// enrichTrunkObservationLocked adds what is known about the path. A read keeps only what its reader
// reported, since the file at the path can be another one by now.
func enrichTrunkObservationLocked(t *Tracker, obs *SourceObservation) {
	if obs.Kind == layeredfs.ObserveRead || t.facts.UntouchedVisibility != VisibilityLive {
		return
	}
	if st, ok := t.coherence.trunkState[obs.Path]; ok && !st.deleted {
		if obs.Ino == 0 {
			obs.Ino = st.ino
		}
		if obs.ModTimeNS == 0 {
			obs.ModTimeNS = st.modTimeNS
		}
	}
	if t.core == nil {
		return
	}
	rootSpec, ok := t.rootsByID[obs.Path.RootID]
	if !ok || rootSpec.TrunkPath == "" {
		return
	}
	absPath := filepath.Join(rootSpec.TrunkPath, filepath.FromSlash(obs.Path.Rel))
	info, err := os.Lstat(absPath)
	if err != nil {
		return
	}
	if observed := fspath.ObserveFile(info); observed.Known && obs.Ino == 0 {
		obs.Ino = observed.Identity.Inode
	}
	if obs.ModTimeNS == 0 {
		obs.ModTimeNS = info.ModTime().UnixNano()
	}
}

func buildBaseObservationLocked(
	t *Tracker,
	qpath layeredfs.QualifiedPath,
	ev layeredfs.ObservationEvent,
) SourceObservation {
	t.store.nextObsSeq++
	obsID := fmt.Sprintf("obs-%s-%06d", t.viewID, t.store.nextObsSeq)
	layer := ev.Layer
	if layer == "" {
		layer = layeredfs.LayerTrunk
	}
	watchEpoch := watchEpochLocked(t, qpath.RootID)
	if ev.HasWatchEpoch || (ev.WatchEpochBootID != "" && ev.WatchEpochValue != 0) {
		watchEpoch = WatchEpoch{BootID: ev.WatchEpochBootID, Value: ev.WatchEpochValue}
	}
	obs := SourceObservation{
		ObservationID:    obsID,
		Path:             qpath,
		Layer:            layer,
		Kind:             ev.Kind,
		Provenance:       ProvenanceServerFSRequest,
		Completeness:     t.facts.AttributionCompleteness,
		SHA256:           ev.SHA256,
		Size:             ev.Size,
		ModTimeNS:        ev.ModTimeNS,
		Ino:              ev.Ino,
		SourceGeneration: rootGenLocked(t, qpath.RootID),
		WatchEpoch:       watchEpoch,
	}
	if layer == layeredfs.LayerTrunk {
		enrichTrunkObservationLocked(t, &obs)
	}
	if obs.Kind == layeredfs.ObserveRead && obs.SHA256 == "" {
		obs.Uncertain = true
	}
	if layer == layeredfs.LayerTrunk && !isPrivateOrRetainedPathLocked(t, qpath) {
		if openEp := t.coherence.openingEpochByRoot[qpath.RootID]; openEp.Valid() && obs.WatchEpoch.Before(openEp) {
			obs.Uncertain = true
			obs.Provenance = ProvenanceUncertainOverflow
			t.coherence.staleObsIDs[obs.ObservationID] = StaleReasonWatcherOverflowUncertain
		}
	}
	if layer == layeredfs.LayerTrunk {
		hasDigest := obs.Kind != layeredfs.ObserveRead || obs.SHA256 != ""
		obs.Completeness = effectiveObservationCompleteness(t.facts.AttributionCompleteness, hasDigest, obs.Uncertain)
	} else if obs.Completeness == "" {
		obs.Completeness = t.facts.AttributionCompleteness
	}
	return obs
}

func effectiveObservationCompleteness(
	adapterCompleteness AttributionCompleteness,
	hasDigest bool,
	uncertain bool,
) AttributionCompleteness {
	if adapterCompleteness == "" {
		adapterCompleteness = CompletenessUnknown
	}
	if adapterCompleteness != CompletenessComplete {
		return adapterCompleteness
	}
	if !hasDigest || uncertain {
		return CompletenessPartialKernelCached
	}
	return CompletenessComplete
}

func appendObservationLocked(t *Tracker, obs SourceObservation) SourceObservation {
	idx := len(t.store.observations)
	t.store.observations = append(t.store.observations, obs)
	t.store.obsByPath[obs.Path] = append(t.store.obsByPath[obs.Path], idx)
	t.store.obsByID[obs.ObservationID] = idx
	return obs
}
