package promptcachesim

import "time"

func (s *Simulator) simulateAutomaticPrefix(
	res *SimResult,
	ns Namespace,
	profile ResolvedProfile,
	parsed *ParsedRequest,
	cumTokens []int,
	cumDigests []string,
	timing RequestTiming,
) {
	if profile.Residency == nil {
		res.ResidencyAssumption = "unspecified"
		res.Bins = BillingBins{TotalInput: parsed.TotalTokens, Uncached: parsed.TotalTokens}
		if parsed.TotalTokens > 0 {
			res.Intervals = append(res.Intervals, IntervalRecord{
				StartTokens:  0,
				EndTokens:    parsed.TotalTokens,
				Bin:          "uncached",
				PrimaryCause: CauseResidencyUnmodeled,
			})
		}
		return
	}
	scen := profile.Residency
	if scen.StickyAffinity && profile.Policy.AffinityHeader != "" && parsed.AffinityValue == "" {
		res.Bins = BillingBins{TotalInput: parsed.TotalTokens, Uncached: parsed.TotalTokens}
		if parsed.TotalTokens > 0 {
			res.Intervals = append(res.Intervals, IntervalRecord{
				StartTokens:  0,
				EndTokens:    parsed.TotalTokens,
				Bin:          "uncached",
				PrimaryCause: CauseAffinityMiss,
			})
		}
		return
	}
	s.simulateResidencyPrefix(res, ns, profile, parsed, cumTokens, cumDigests, timing, scen.ColdAfter, scen.BlockSizeTokens)
}

func (s *Simulator) simulateLocalKV(
	res *SimResult,
	ns Namespace,
	profile ResolvedProfile,
	parsed *ParsedRequest,
	cumTokens []int,
	cumDigests []string,
	timing RequestTiming,
) {
	if profile.Residency == nil {
		res.ResidencyAssumption = "unspecified"
		res.Bins = BillingBins{TotalInput: parsed.TotalTokens, Uncached: parsed.TotalTokens}
		if parsed.TotalTokens > 0 {
			res.Intervals = append(res.Intervals, IntervalRecord{
				StartTokens:  0,
				EndTokens:    parsed.TotalTokens,
				Bin:          "uncached",
				PrimaryCause: CauseResidencyUnmodeled,
			})
		}
		return
	}
	scen := profile.Residency
	s.simulateResidencyPrefix(res, ns, profile, parsed, cumTokens, cumDigests, timing, scen.ColdAfter, scen.BlockSizeTokens)
}

func (s *Simulator) simulateResidencyPrefix(
	res *SimResult,
	ns Namespace,
	profile ResolvedProfile,
	parsed *ParsedRequest,
	cumTokens []int,
	cumDigests []string,
	timing RequestTiming,
	coldAfter time.Duration,
	blockSize int,
) {
	nsKey := ns.Key()
	bestHitTokens := 0
	var bestEntry *CacheEntry
	var missCause EntryCause = CauseCold

	for q := len(parsed.Positions) - 1; q >= 0; q-- {
		if profile.Bounds.Known && profile.Bounds.MinEligible > 0 && cumTokens[q] < profile.Bounds.MinEligible {
			continue
		}
		entry, cause := s.store.Lookup(nsKey, cumDigests[q], timing.Start)
		if entry != nil {
			bestHitTokens = cumTokens[q]
			if blockSize > 0 {
				bestHitTokens = (bestHitTokens / blockSize) * blockSize
			}
			bestEntry = entry
			break
		}
		if missCause == CauseCold && cause != CauseCold {
			missCause = cause
		}
	}
	if bestEntry != nil {
		s.store.Renew(bestEntry, timing.Access)
	}

	for q := range parsed.Positions {
		if profile.Bounds.Known && profile.Bounds.MinEligible > 0 && cumTokens[q] < profile.Bounds.MinEligible {
			continue
		}
		if cumTokens[q] > bestHitTokens {
			s.store.Put(ns, cumDigests[q], cumTokens[q], coldAfter, timing.Publish)
		}
	}

	bins := BillingBins{
		TotalInput: parsed.TotalTokens,
		Read:       bestHitTokens,
		Uncached:   parsed.TotalTokens - bestHitTokens,
	}
	if bestHitTokens > 0 {
		res.Intervals = append(res.Intervals, IntervalRecord{
			StartTokens:  0,
			EndTokens:    bestHitTokens,
			Bin:          "read",
			TTL:          coldAfter,
			PrimaryCause: CauseCacheHit,
		})
	}
	if bins.Uncached > 0 {
		res.Intervals = append(res.Intervals, IntervalRecord{
			StartTokens:  bestHitTokens,
			EndTokens:    parsed.TotalTokens,
			Bin:          "uncached",
			PrimaryCause: missCause,
		})
	}
	res.Bins = bins
}
