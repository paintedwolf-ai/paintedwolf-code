package cmddiag

import (
	"slices"
	"time"
)

func checkWEALandedPathMismatch(obs WEAObservation, now time.Time) (Finding, bool) {
	if len(obs.LandedPaths) == 0 || obs.RetentionGapped {
		return Finding{}, false
	}
	resultsByHandle := make(map[string]WEAWorkerResultFact, len(obs.WorkerResults))
	changedSets := make(map[string]map[string]struct{}, len(obs.WorkerResults))
	for _, res := range obs.WorkerResults {
		if res.ResultHandle == "" {
			continue
		}
		resultsByHandle[res.ResultHandle] = res
		set := make(map[string]struct{}, len(res.ChangedPaths))
		for _, p := range res.ChangedPaths {
			if norm := normalizePathKey(p); norm != "" {
				set[norm] = struct{}{}
			}
		}
		changedSets[res.ResultHandle] = set
	}

	var reasons, handles, workerIDs, jobIDs, pathDigests, sourceRefs []string
	var incompleteReasons, incompleteHandles, incompleteSources []string
	for _, lp := range obs.LandedPaths {
		if lp.RetentionPruned || (!obs.Settled && !lp.Settled) {
			continue
		}
		normPath := normalizePathKey(lp.Path)
		pathDigest := DigestReference(normPath)
		if lp.DiskChecked && !lp.PresentOnDisk {
			reasons = append(reasons, "landed_path_missing_on_disk")
			handles = append(handles, lp.ResultHandle)
			workerIDs = append(workerIDs, lp.WorkerID)
			jobIDs = append(jobIDs, lp.JobID)
			pathDigests = append(pathDigests, pathDigest)
			sourceRefs = append(sourceRefs, DigestReference(lp.SourceRef), pathDigest)
			continue
		}
		if lp.ResultHandle == "" {
			continue
		}
		res, ok := resultsByHandle[lp.ResultHandle]
		if !ok {
			if obs.Settled && lp.Settled {
				reasons = append(reasons, "landed_path_missing_worker_result")
				handles = append(handles, lp.ResultHandle)
				workerIDs = append(workerIDs, lp.WorkerID)
				jobIDs = append(jobIDs, lp.JobID)
				pathDigests = append(pathDigests, pathDigest)
				sourceRefs = append(sourceRefs, DigestReference(lp.SourceRef), pathDigest)
			}
			continue
		}
		if !res.Settled {
			// Healthy lag while worker result is not yet settled.
			continue
		}
		if res.Incomplete {
			incompleteReasons = append(incompleteReasons, "worker_result_changed_paths_unavailable")
			incompleteHandles = append(incompleteHandles, lp.ResultHandle)
			incompleteSources = append(incompleteSources, DigestReference(res.SourceRef), pathDigest)
			continue
		}
		if _, found := changedSets[lp.ResultHandle][normPath]; !found {
			if res.Truncated || obs.Truncated {
				incompleteReasons = append(incompleteReasons, "truncated_worker_result_paths")
				incompleteHandles = append(incompleteHandles, lp.ResultHandle)
				incompleteSources = append(incompleteSources, DigestReference(res.SourceRef), pathDigest)
				continue
			}
			reasons = append(reasons, "landed_path_absent_from_worker_result")
			handles = append(handles, lp.ResultHandle)
			workerIDs = append(workerIDs, lp.WorkerID, res.WorkerID)
			jobIDs = append(jobIDs, lp.JobID, res.JobID)
			pathDigests = append(pathDigests, pathDigest)
			sourceRefs = append(sourceRefs, DigestReference(lp.SourceRef), DigestReference(res.SourceRef), pathDigest)
		}
	}
	if len(reasons) > 0 {
		slices.Sort(reasons)
		reasons = slices.Compact(reasons)
		f := baseWEAFinding(obs, now, RuleWEALandedPathMismatch, DispositionContradiction)
		f.OperationIDs = handles
		f.SourceIDs = sourceRefs
		f.Reason = reasons[0]
		f.Expected = map[string]any{
			"landed_paths_in_committed_result": true,
			"landed_paths_present_on_disk":     true,
		}
		f.Observed = map[string]any{
			"mismatches":     reasons,
			"result_handles": handles,
			"worker_ids":     workerIDs,
			"job_ids":        jobIDs,
			"path_digests":   pathDigests,
		}
		return f, true
	}
	if len(incompleteReasons) > 0 {
		slices.Sort(incompleteReasons)
		incompleteReasons = slices.Compact(incompleteReasons)
		f := baseWEAFinding(obs, now, RuleWEALandedPathMismatch, DispositionIncomplete)
		f.OperationIDs = incompleteHandles
		f.SourceIDs = incompleteSources
		f.Reason = incompleteReasons[0]
		f.Expected = map[string]any{
			"complete_worker_result_changed_paths": true,
		}
		f.Observed = map[string]any{
			"incomplete_reasons": incompleteReasons,
			"result_handles":     incompleteHandles,
		}
		return f, true
	}
	return Finding{}, false
}

// 2. Edit read-basis: accepted write with stale or missing qualifying read basis.
func checkWEAEditStaleReadBasis(obs WEAObservation, now time.Time) (Finding, bool) {
	if len(obs.EditEffects) == 0 || obs.RetentionGapped {
		return Finding{}, false
	}
	if len(obs.ReadBases) == 0 && obs.ReadWitnessUnavailable {
		var effectIDs, sourceRefs []string
		for _, ed := range obs.EditEffects {
			if ed.RetentionPruned || !ed.Accepted || ed.Refused {
				continue
			}
			effectIDs = append(effectIDs, ed.EffectID)
			sourceRefs = append(sourceRefs, DigestReference(ed.SourceRef), DigestReference(normalizePathKey(ed.Path)))
		}
		if len(effectIDs) == 0 {
			return Finding{}, false
		}
		f := baseWEAFinding(obs, now, RuleWEAEditStaleReadBasis, DispositionIncomplete)
		f.ExecutionIDs = effectIDs
		f.SourceIDs = sourceRefs
		f.Reason = "read_basis_owner_witness_unavailable"
		f.Expected = map[string]any{"read_basis_owner_witness_present": true}
		f.Observed = map[string]any{"read_basis_owner_witness_present": false, "effect_ids": effectIDs}
		return f, true
	}

	hasQualifyingRead := func(sessionID, path, rev string) bool {
		if rev == "" || sessionID == "" {
			return false
		}
		normPath := normalizePathKey(path)
		for _, rb := range obs.ReadBases {
			if rb.RetentionPruned {
				return true
			}
			rbSession := firstNonEmpty(rb.SessionID, obs.SessionID)
			if rbSession == "" || rbSession != sessionID {
				continue
			}
			if normalizePathKey(rb.Path) != normPath {
				continue
			}
			if rb.Revision == rev && rb.Qualifying && rb.Active {
				return true
			}
		}
		return false
	}

	var reasons, effectIDs, versionIDs, workerIDs, sourceRefs []string
	for _, ed := range obs.EditEffects {
		if ed.RetentionPruned || !ed.Accepted || ed.Refused {
			continue
		}
		sessionID := firstNonEmpty(ed.SessionID, obs.SessionID)
		pathDigest := DigestReference(normalizePathKey(ed.Path))

		if ed.RebasedCleanly {
			basisRev := firstNonEmpty(ed.RebasedFromRevision, ed.ReadBasisRevision)
			if len(obs.ReadBases) > 0 && !hasQualifyingRead(sessionID, ed.Path, basisRev) {
				reasons = append(reasons, "rebased_edit_missing_qualifying_read_basis")
				effectIDs = append(effectIDs, ed.EffectID)
				versionIDs = append(versionIDs, ed.VersionID)
				workerIDs = append(workerIDs, ed.WorkerID)
				sourceRefs = append(sourceRefs, DigestReference(ed.SourceRef), pathDigest)
			}
			continue
		}

		stale := ed.CurrentRevision != "" && ed.ReadBasisRevision != "" && ed.ReadBasisRevision != ed.CurrentRevision
		missingBasis := ed.ReadBasisRevision == "" || (len(obs.ReadBases) > 0 && !hasQualifyingRead(sessionID, ed.Path, ed.ReadBasisRevision))
		if stale {
			reasons = append(reasons, "accepted_edit_stale_read_basis")
			effectIDs = append(effectIDs, ed.EffectID)
			versionIDs = append(versionIDs, ed.VersionID)
			workerIDs = append(workerIDs, ed.WorkerID)
			sourceRefs = append(sourceRefs, DigestReference(ed.SourceRef), pathDigest)
		} else if missingBasis {
			reasons = append(reasons, "accepted_edit_missing_qualifying_read_basis")
			effectIDs = append(effectIDs, ed.EffectID)
			versionIDs = append(versionIDs, ed.VersionID)
			workerIDs = append(workerIDs, ed.WorkerID)
			sourceRefs = append(sourceRefs, DigestReference(ed.SourceRef), pathDigest)
		}
	}

	if len(reasons) == 0 {
		return Finding{}, false
	}
	slices.Sort(reasons)
	reasons = slices.Compact(reasons)
	f := baseWEAFinding(obs, now, RuleWEAEditStaleReadBasis, DispositionContradiction)
	f.ExecutionIDs = effectIDs
	f.OperationIDs = versionIDs
	f.SourceIDs = sourceRefs
	f.Reason = reasons[0]
	f.Expected = map[string]any{
		"qualifying_read_basis_required": true,
	}
	f.Observed = map[string]any{
		"mismatches":  reasons,
		"effect_ids":  effectIDs,
		"version_ids": versionIDs,
		"worker_ids":  workerIDs,
	}
	return f, true
}

// 3. Edit author: durable file version whose recorded author disagrees with its effect.
func checkWEAEditWrongAuthor(obs WEAObservation, now time.Time) (Finding, bool) {
	if len(obs.EditEffects) == 0 || obs.RetentionGapped {
		return Finding{}, false
	}
	if len(obs.FileVersions) == 0 {
		if !obs.VersionWitnessUnavailable {
			return Finding{}, false
		}
		var effectIDs, sourceRefs []string
		for _, ed := range obs.EditEffects {
			if ed.RetentionPruned || !ed.Accepted || ed.Refused {
				continue
			}
			effectIDs = append(effectIDs, ed.EffectID)
			sourceRefs = append(sourceRefs, DigestReference(ed.SourceRef), DigestReference(normalizePathKey(ed.Path)))
		}
		if len(effectIDs) == 0 {
			return Finding{}, false
		}
		f := baseWEAFinding(obs, now, RuleWEAEditWrongAuthor, DispositionIncomplete)
		f.ExecutionIDs = effectIDs
		f.SourceIDs = sourceRefs
		f.Reason = "version_author_owner_witness_unavailable"
		f.Expected = map[string]any{"version_author_owner_witness_present": true}
		f.Observed = map[string]any{"version_author_owner_witness_present": false, "effect_ids": effectIDs}
		return f, true
	}

	versionByID := make(map[string]WEAFileVersionFact, len(obs.FileVersions))
	versionByEffect := make(map[string]WEAFileVersionFact, len(obs.FileVersions))
	for _, ver := range obs.FileVersions {
		if ver.VersionID != "" {
			versionByID[ver.VersionID] = ver
		}
		if ver.EffectID != "" {
			versionByEffect[ver.EffectID] = ver
		}
	}

	var reasons, effectIDs, versionIDs, workerIDs, sourceRefs []string
	for _, ed := range obs.EditEffects {
		if ed.RetentionPruned || !ed.Accepted || ed.Refused {
			continue
		}
		ver, hasVer := versionByID[ed.VersionID]
		if !hasVer && ed.EffectID != "" {
			ver, hasVer = versionByEffect[ed.EffectID]
		}
		if !hasVer {
			continue
		}
		authorMismatch := ed.AuthorID != "" && ver.AuthorID != "" && ed.AuthorID != ver.AuthorID
		kindMismatch := ed.AuthorKind != "" && ver.AuthorKind != "" && ed.AuthorKind != ver.AuthorKind
		if !authorMismatch && !kindMismatch {
			continue
		}
		if authorMismatch {
			reasons = append(reasons, "version_author_disagrees_with_effect")
		}
		if kindMismatch {
			reasons = append(reasons, "version_author_kind_disagrees_with_effect")
		}
		pathDigest := DigestReference(normalizePathKey(firstNonEmpty(ed.Path, ver.Path)))
		effectIDs = append(effectIDs, ed.EffectID)
		versionIDs = append(versionIDs, ver.VersionID)
		workerIDs = append(workerIDs, ed.WorkerID, ver.WorkerID)
		sourceRefs = append(sourceRefs, DigestReference(ed.SourceRef), DigestReference(ver.SourceRef), pathDigest)
	}

	if len(reasons) == 0 {
		return Finding{}, false
	}
	slices.Sort(reasons)
	reasons = slices.Compact(reasons)
	f := baseWEAFinding(obs, now, RuleWEAEditWrongAuthor, DispositionContradiction)
	f.ExecutionIDs = effectIDs
	f.OperationIDs = versionIDs
	f.SourceIDs = sourceRefs
	f.Reason = reasons[0]
	f.Expected = map[string]any{
		"version_author_matches_effect": true,
	}
	f.Observed = map[string]any{
		"mismatches":  reasons,
		"effect_ids":  effectIDs,
		"version_ids": versionIDs,
		"worker_ids":  workerIDs,
	}
	return f, true
}

// 4. Approval/grant authority: effect executed without a matching recorded
// approval plan or scoped grant. Never treats missing IDs or digests as wildcards;
// reports missing required facts as DispositionIncomplete.
