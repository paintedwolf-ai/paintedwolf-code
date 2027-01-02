package observation

import (
	"sort"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// SnapshotScopeGeneration captures the tracker's source generations and watch epochs
// at the start of a verification check so overflows or changes while the check runs
// invalidate its binding.
func (v *VerificationTracker) SnapshotScopeGeneration(scopeRoots []string) ScopeGenerationSnapshot {
	t := v.tr
	t.mu.RLock()
	defer t.mu.RUnlock()

	roots := append([]string(nil), scopeRoots...)
	if len(roots) == 0 {
		for rID := range t.rootsByID {
			roots = append(roots, rID)
		}
		sort.Strings(roots)
	}

	rootGens := make(map[string]uint64, len(roots))
	rootEpochs := make(map[string]WatchEpoch, len(roots))
	for _, rID := range roots {
		rootGens[rID] = rootGenLocked(t, rID)
		if ep := watchEpochLocked(t, rID); ep.Valid() {
			rootEpochs[rID] = ep
		}
	}
	if len(rootEpochs) == 0 {
		rootEpochs = nil
	}
	return ScopeGenerationSnapshot{
		ScopeSourceGeneration: t.store.sourceGen,
		RootSourceGenerations: rootGens,
		RootWatchEpochs:       rootEpochs,
	}
}

// BindVerificationReceipt creates a VerificationBinding bound to checkpointID, current observed
// sources, effective read attribution completeness, and enclosing scope source generations.
func (v *VerificationTracker) BindVerificationReceipt(
	receiptID string,
	checkpointID string,
	scopeRoots []string,
) VerificationBinding {
	return v.BindVerificationReceiptAt(receiptID, checkpointID, scopeRoots, ScopeGenerationSnapshot{})
}

// BindVerificationReceiptAt creates a VerificationBinding using the source generations and watch
// epochs captured at check start when start is populated, falling back to current values otherwise.
func (v *VerificationTracker) BindVerificationReceiptAt(
	receiptID string,
	checkpointID string,
	scopeRoots []string,
	start ScopeGenerationSnapshot,
) VerificationBinding {
	t := v.tr
	t.mu.RLock()
	defer t.mu.RUnlock()

	observed := presentObservationsLocked(t)

	completeness := t.facts.AttributionCompleteness
	if completeness == "" {
		completeness = CompletenessUnknown
	}
	for _, obs := range observed {
		if obs.Layer == layeredfs.LayerTrunk && (obs.Completeness != CompletenessComplete || obs.Uncertain) {
			if completeness == CompletenessComplete {
				completeness = CompletenessPartialKernelCached
			}
			break
		}
	}

	roots := append([]string(nil), scopeRoots...)
	if len(roots) == 0 {
		for rID := range t.rootsByID {
			roots = append(roots, rID)
		}
		sort.Strings(roots)
	}

	scopeGen := t.store.sourceGen
	if start.ScopeSourceGeneration > 0 {
		scopeGen = start.ScopeSourceGeneration
	}
	rootGens := make(map[string]uint64, len(roots))
	rootEpochs := make(map[string]WatchEpoch, len(roots))
	for _, rID := range roots {
		switch {
		case start.RootSourceGenerations[rID] > 0:
			rootGens[rID] = start.RootSourceGenerations[rID]
		case start.ScopeSourceGeneration > 0:
			rootGens[rID] = start.ScopeSourceGeneration
		default:
			rootGens[rID] = rootGenLocked(t, rID)
		}
		if ep := start.RootWatchEpochs[rID]; ep.Valid() {
			rootEpochs[rID] = ep
		} else if ep := watchEpochLocked(t, rID); ep.Valid() {
			rootEpochs[rID] = ep
		}
	}
	if len(rootEpochs) == 0 {
		rootEpochs = nil
	}

	var changedSinceStart []layeredfs.QualifiedPath
	if start.ScopeSourceGeneration > 0 || len(start.RootSourceGenerations) > 0 {
		seenChanged := make(map[layeredfs.QualifiedPath]struct{})
		for _, obs := range observed {
			if obs.Layer != layeredfs.LayerTrunk {
				continue
			}
			qpath := normalizeQPath(obs.Path)
			if isPrivateOrRetainedPathLocked(t, qpath) {
				continue
			}
			startRootGen := start.RootSourceGenerations[qpath.RootID]
			if startRootGen == 0 {
				startRootGen = start.ScopeSourceGeneration
			}
			if startRootGen == 0 {
				continue
			}
			if st, ok := t.coherence.trunkState[qpath]; ok && st.generation > startRootGen {
				if _, dup := seenChanged[qpath]; !dup {
					seenChanged[qpath] = struct{}{}
					changedSinceStart = append(changedSinceStart, qpath)
				}
			}
		}
		sortQualifiedPaths(changedSinceStart)
	}

	return VerificationBinding{
		ReceiptID:                   receiptID,
		ViewID:                      t.viewID,
		CheckpointID:                checkpointID,
		ObservedSources:             observed,
		ReadAttributionCompleteness: completeness,
		EnclosingScopeRoots:         roots,
		ScopeSourceGeneration:       scopeGen,
		RootSourceGenerations:       rootGens,
		RootWatchEpochs:             rootEpochs,
		ChangedSinceStart:           changedSinceStart,
		BoundAt:                     t.clock(),
	}
}

// EvaluateReceiptFreshness evaluates whether trunk changes, watcher overflows, or incomplete
// read attribution invalidate a verification receipt.
func (v *VerificationTracker) EvaluateReceiptFreshness(
	binding VerificationBinding,
	currentCheckpointID string,
) ReceiptFreshnessResult {
	t := v.tr
	t.mu.RLock()
	defer t.mu.RUnlock()

	res := ReceiptFreshnessResult{
		ReceiptID:           binding.ReceiptID,
		CheckpointID:        binding.CheckpointID,
		EvaluatedGeneration: t.store.sourceGen,
	}

	if binding.CheckpointID != "" && currentCheckpointID != "" && binding.CheckpointID != currentCheckpointID {
		res.Stale = true
		res.StaleReason = StaleReasonCheckpointMismatch
		return res
	}

	invalidPathsMap := make(map[layeredfs.QualifiedPath]struct{})
	obsRefsMap := make(map[string]struct{})
	hasOverflow := false
	hasObservedChange := false

	for _, qpath := range binding.ChangedSinceStart {
		qpath = normalizeQPath(qpath)
		if isPrivateOrRetainedPathLocked(t, qpath) {
			continue
		}
		hasObservedChange = true
		invalidPathsMap[qpath] = struct{}{}
	}

	for _, obs := range binding.ObservedSources {
		qpath := normalizeQPath(obs.Path)
		if latestIdx, ok := t.store.obsByID[obs.ObservationID]; ok {
			obs = t.store.observations[latestIdx]
		}
		if obs.Layer != layeredfs.LayerTrunk || isPrivateOrRetainedPathLocked(t, qpath) {
			continue
		}
		if obs.Uncertain || obs.Provenance == ProvenanceUncertainOverflow {
			hasOverflow = true
			invalidPathsMap[qpath] = struct{}{}
			obsRefsMap[obs.ObservationID] = struct{}{}
			continue
		}
		if reason, stale := t.coherence.staleObsIDs[obs.ObservationID]; stale {
			if reason == StaleReasonWatcherOverflowUncertain {
				hasOverflow = true
				invalidPathsMap[qpath] = struct{}{}
				obsRefsMap[obs.ObservationID] = struct{}{}
				continue
			}
			// For live views, a change recorded at or before the check's start generation
			// is part of the start reference; only a later change invalidates this check.
			if t.facts.UntouchedVisibility != VisibilityFixed {
				if st, ok := t.coherence.trunkState[qpath]; ok && st.generation <= bindingRootGen(binding, qpath.RootID) {
					continue
				}
			}
			hasObservedChange = true
			invalidPathsMap[qpath] = struct{}{}
			obsRefsMap[obs.ObservationID] = struct{}{}
			continue
		}
		if trunkChangedSinceObservationLocked(t, qpath, obs, bindingRootGen(binding, qpath.RootID)) {
			hasObservedChange = true
			invalidPathsMap[qpath] = struct{}{}
			obsRefsMap[obs.ObservationID] = struct{}{}
		}
	}

	for _, rID := range effectiveScopeRootsLocked(t, binding) {
		if overflowGen := t.coherence.overflowGenByRoot[rID]; overflowGen > 0 && overflowGen > bindingRootGen(binding, rID) {
			hasOverflow = true
		}
		if openEp := t.coherence.openingEpochByRoot[rID]; openEp.Valid() {
			if boundEp := binding.RootWatchEpochs[rID]; boundEp.Before(openEp) {
				hasOverflow = true
			}
		}
	}

	if len(invalidPathsMap) > 0 {
		for p := range invalidPathsMap {
			res.InvalidatingPaths = append(res.InvalidatingPaths, p)
		}
		sortQualifiedPaths(res.InvalidatingPaths)
	}
	if len(obsRefsMap) > 0 {
		for ref := range obsRefsMap {
			res.ObservationRefs = append(res.ObservationRefs, ref)
		}
		sort.Strings(res.ObservationRefs)
	}
	res.UncertainOverflow = hasOverflow

	if hasObservedChange {
		res.Stale = true
		res.StaleReason = StaleReasonObservedDependencyChanged
		return res
	}
	if hasOverflow {
		res.Stale = true
		res.StaleReason = StaleReasonWatcherOverflowUncertain
		return res
	}
	if isAttributionIncomplete(binding) && scopeGenerationAdvancedLocked(t, binding) {
		res.Stale = true
		res.StaleReason = StaleReasonIncompleteAttributionScopeAdvanced
		return res
	}
	return res
}

func trunkChangedSinceObservationLocked(t *Tracker, qpath layeredfs.QualifiedPath, obs SourceObservation, boundRootGen uint64) bool {
	st, ok := t.coherence.trunkState[qpath]
	if !ok {
		return false
	}
	if t.facts.UntouchedVisibility == VisibilityFixed && st.generation > 1 {
		return true
	}
	if t.facts.UntouchedVisibility != VisibilityFixed && boundRootGen > 0 && st.generation <= boundRootGen {
		return false
	}
	if st.deleted {
		return true
	}
	if obs.SHA256 != "" && st.sha256 != "" {
		return obs.SHA256 != st.sha256
	}
	if obs.Ino != 0 && st.ino != 0 && obs.Ino != st.ino {
		return true
	}
	if obs.Size != st.size {
		return true
	}
	return st.generation > obs.SourceGeneration
}

func isAttributionIncomplete(binding VerificationBinding) bool {
	if binding.ReadAttributionCompleteness != CompletenessComplete {
		return true
	}
	if len(binding.ObservedSources) == 0 {
		return true
	}
	for _, obs := range binding.ObservedSources {
		if obs.Layer == layeredfs.LayerTrunk && (obs.Completeness != CompletenessComplete || obs.Uncertain) {
			return true
		}
	}
	return false
}

func effectiveScopeRootsLocked(t *Tracker, binding VerificationBinding) []string {
	if len(binding.EnclosingScopeRoots) > 0 {
		return binding.EnclosingScopeRoots
	}
	roots := make([]string, 0, len(t.store.rootGens))
	for rID := range t.store.rootGens {
		roots = append(roots, rID)
	}
	sort.Strings(roots)
	return roots
}

func bindingRootGen(binding VerificationBinding, rID string) uint64 {
	if g, ok := binding.RootSourceGenerations[rID]; ok && g > 0 {
		return g
	}
	return binding.ScopeSourceGeneration
}

// presentObservationsLocked returns the current (latest) observation per path and
// kind in chronological order. A newer complete read on a path supersedes earlier
// non-read observations on that path, while unrepeated reads on other paths stay
// included and earlier checks keep their own copied slices untouched.
func presentObservationsLocked(t *Tracker) []SourceObservation {
	if len(t.store.observations) == 0 {
		return nil
	}
	type pathKind struct {
		path layeredfs.QualifiedPath
		kind layeredfs.ObservationKind
	}
	latestByPathKind := make(map[pathKind]int, len(t.store.observations))
	latestCompleteReadByPath := make(map[layeredfs.QualifiedPath]int)
	for idx, obs := range t.store.observations {
		qpath := normalizeQPath(obs.Path)
		latestByPathKind[pathKind{path: qpath, kind: obs.Kind}] = idx
		if obs.Kind == layeredfs.ObserveRead && !obs.Uncertain && obs.Completeness == CompletenessComplete {
			if _, stale := t.coherence.staleObsIDs[obs.ObservationID]; !stale {
				latestCompleteReadByPath[qpath] = idx
			}
		}
	}
	keep := make([]int, 0, len(latestByPathKind))
	for pk, idx := range latestByPathKind {
		if pk.kind != layeredfs.ObserveRead {
			if readIdx, ok := latestCompleteReadByPath[pk.path]; ok && readIdx > idx {
				continue
			}
		}
		keep = append(keep, idx)
	}
	sort.Ints(keep)
	out := make([]SourceObservation, len(keep))
	for i, idx := range keep {
		out[i] = t.store.observations[idx]
	}
	return out
}

func scopeGenerationAdvancedLocked(t *Tracker, binding VerificationBinding) bool {
	if len(binding.EnclosingScopeRoots) == 0 {
		return t.store.sourceGen > binding.ScopeSourceGeneration
	}
	for _, rID := range binding.EnclosingScopeRoots {
		curRootGen := rootGenLocked(t, rID)
		if curRootGen > bindingRootGen(binding, rID) {
			return true
		}
	}
	return false
}
