package promptcachesim

import "time"

func (s *Simulator) simulateExplicit(
	res *SimResult,
	ns Namespace,
	profile ResolvedProfile,
	parsed *ParsedRequest,
	cumTokens []int,
	cumDigests []string,
	timing RequestTiming,
) {
	markers := collectEffectiveMarkers(parsed)
	nsKey := ns.Key()

	bestHitTokens := 0
	var bestHitEntry *CacheEntry
	var hitEntries []*CacheEntry
	markerCause := make(map[int]EntryCause, len(markers))
	eligibleMarkers := make([]WireMarker, 0, len(markers))
	var ineligibleCause EntryCause

	for _, m := range markers {
		pIdx := m.PositionIndex
		if pIdx < 0 || pIdx >= len(parsed.Positions) {
			continue
		}
		toks := cumTokens[pIdx]
		if profile.Bounds.Known && profile.Bounds.MinEligible > 0 && toks < profile.Bounds.MinEligible {
			markerCause[pIdx] = CauseBelowMinimum
			ineligibleCause = CauseBelowMinimum
			continue
		}
		if profile.Bounds.Known && profile.Bounds.MaxEligible > 0 && toks > profile.Bounds.MaxEligible {
			markerCause[pIdx] = CauseAboveMaximum
			ineligibleCause = CauseAboveMaximum
			continue
		}
		eligibleMarkers = append(eligibleMarkers, m)

		hitEntry, hitPos, cause := s.lookupExplicitMarker(nsKey, profile, parsed.Positions, cumDigests, pIdx, timing.Start)
		markerCause[pIdx] = cause
		if hitEntry != nil {
			hitEntries = append(hitEntries, hitEntry)
			if cumTokens[hitPos] > bestHitTokens {
				bestHitTokens = cumTokens[hitPos]
				bestHitEntry = hitEntry
			}
		}
	}

	// Read renewal extends ExpiresAt on every matched resident entry.
	for _, entry := range hitEntries {
		s.store.Renew(entry, timing.Access)
	}

	bins := BillingBins{
		TotalInput: parsed.TotalTokens,
		Read:       bestHitTokens,
		WriteByTTL: make(map[time.Duration]int),
	}
	if bestHitTokens > 0 {
		res.Intervals = append(res.Intervals, IntervalRecord{
			StartTokens:  0,
			EndTokens:    bestHitTokens,
			Bin:          "read",
			TTL:          bestHitEntry.TTL,
			PrimaryCause: CauseCacheHit,
		})
	}

	covered := bestHitTokens
	for _, m := range eligibleMarkers {
		pIdx := m.PositionIndex
		mTokens := cumTokens[pIdx]
		if mTokens <= covered {
			continue
		}
		writeLen := mTokens - covered
		bins.WriteByTTL[m.TTL] += writeLen
		s.store.Put(ns, cumDigests[pIdx], mTokens, m.TTL, timing.Publish)
		cause := markerCause[pIdx]
		if cause == "" || cause == CauseCacheHit {
			cause = CauseCold
		}
		res.Intervals = append(res.Intervals, IntervalRecord{
			StartTokens:  covered,
			EndTokens:    mTokens,
			Bin:          "write",
			TTL:          m.TTL,
			PrimaryCause: cause,
		})
		covered = mTokens
	}

	if parsed.TotalTokens > covered {
		bins.Uncached = parsed.TotalTokens - covered
		tailCause := CauseUncachedTail
		if len(eligibleMarkers) == 0 && ineligibleCause != "" {
			tailCause = ineligibleCause
		}
		res.Intervals = append(res.Intervals, IntervalRecord{
			StartTokens:  covered,
			EndTokens:    parsed.TotalTokens,
			Bin:          "uncached",
			PrimaryCause: tailCause,
		})
	}
	res.Bins = bins
}

func (s *Simulator) lookupExplicitMarker(
	nsKey string,
	profile ResolvedProfile,
	positions []WirePosition,
	cumDigests []string,
	pIdx int,
	start time.Time,
) (*CacheEntry, int, EntryCause) {
	if profile.Lookup == LookupExplicitExact {
		entry, cause := s.store.Lookup(nsKey, cumDigests[pIdx], start)
		if entry != nil {
			return entry, pIdx, CauseCacheHit
		}
		return nil, -1, cause
	}
	// LookupExplicitLookback: inclusive LookbackLimit backward search in
	// collapsed provider positions (distance 0..LookbackLimit-1 hits; >= LookbackLimit misses).
	startCollapsed := positions[pIdx].CollapsedIndex
	var exactCause EntryCause
	for q := pIdx; q >= 0; q-- {
		dist := startCollapsed - positions[q].CollapsedIndex
		if dist >= profile.LookbackLimit {
			if older, _ := s.store.Lookup(nsKey, cumDigests[q], start); older != nil {
				return nil, -1, CauseLookbackExceeded
			}
			continue
		}
		entry, cause := s.store.Lookup(nsKey, cumDigests[q], start)
		if q == pIdx {
			exactCause = cause
		}
		if entry != nil {
			return entry, q, CauseCacheHit
		}
	}
	if exactCause == "" {
		exactCause = CauseCold
	}
	return nil, -1, exactCause
}
