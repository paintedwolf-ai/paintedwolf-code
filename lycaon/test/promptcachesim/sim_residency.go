package promptcachesim

import (
	"fmt"
	"time"
	"unicode/utf8"
)

func (s *Simulator) simulateAutomaticPrefix(
	res *SimResult,
	ns Namespace,
	profile ResolvedProfile,
	counter UnitCounter,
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
				StartTokens: 0, EndTokens: parsed.TotalTokens, Bin: "uncached", PrimaryCause: CauseResidencyUnmodeled,
			})
		}
		return
	}
	scen := profile.Residency
	if scen.StickyAffinity && profile.Policy.AffinityHeader != "" && parsed.AffinityValue == "" {
		res.Bins = BillingBins{TotalInput: parsed.TotalTokens, Uncached: parsed.TotalTokens}
		if parsed.TotalTokens > 0 {
			res.Intervals = append(res.Intervals, IntervalRecord{
				StartTokens: 0, EndTokens: parsed.TotalTokens, Bin: "uncached", PrimaryCause: CauseAffinityMiss,
			})
		}
		return
	}
	s.simulateResidencyPrefix(res, ns, profile, counter, parsed, cumTokens, cumDigests, timing, scen.ColdAfter, scen.BlockSizeTokens)
}

func (s *Simulator) simulateLocalKV(
	res *SimResult,
	ns Namespace,
	profile ResolvedProfile,
	counter UnitCounter,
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
				StartTokens: 0, EndTokens: parsed.TotalTokens, Bin: "uncached", PrimaryCause: CauseResidencyUnmodeled,
			})
		}
		return
	}
	scen := profile.Residency
	s.simulateResidencyPrefix(res, ns, profile, counter, parsed, cumTokens, cumDigests, timing, scen.ColdAfter, scen.BlockSizeTokens)
}

type prefixChunk struct {
	cumTokens int
	digest    string
}

func (s *Simulator) simulateResidencyPrefix(
	res *SimResult,
	ns Namespace,
	profile ResolvedProfile,
	counter UnitCounter,
	parsed *ParsedRequest,
	cumTokens []int,
	cumDigests []string,
	timing RequestTiming,
	coldAfter time.Duration,
	blockSize int,
) {
	chunks := buildResidencyChunks(parsed.Positions, cumTokens, cumDigests, counter, blockSize)
	nsKey := ns.Key()
	bestHitTokens := 0
	var bestEntry *CacheEntry
	missCause := CauseCold

	minElig := 0
	maxElig := 0
	if profile.Bounds.Known {
		minElig = profile.Bounds.MinEligible
		maxElig = profile.Bounds.MaxEligible
	}

	for i := len(chunks) - 1; i >= 0; i-- {
		toks := chunks[i].cumTokens
		if minElig > 0 && toks < minElig {
			continue
		}
		if maxElig > 0 && toks > maxElig {
			continue
		}
		entry, cause := s.store.Lookup(nsKey, chunks[i].digest, timing.Start)
		if entry != nil {
			bestHitTokens = toks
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

	for _, ch := range chunks {
		if minElig > 0 && ch.cumTokens < minElig {
			continue
		}
		if maxElig > 0 && ch.cumTokens > maxElig {
			continue
		}
		if ch.cumTokens > bestHitTokens {
			s.store.Put(ns, ch.digest, ch.cumTokens, coldAfter, timing.Publish)
		}
	}

	bins := BillingBins{
		TotalInput: parsed.TotalTokens,
		Read:       bestHitTokens,
		Uncached:   parsed.TotalTokens - bestHitTokens,
	}
	if bestHitTokens > 0 {
		res.Intervals = append(res.Intervals, IntervalRecord{
			StartTokens: 0, EndTokens: bestHitTokens, Bin: "read", TTL: coldAfter, PrimaryCause: CauseCacheHit,
		})
	}
	if bins.Uncached > 0 {
		cause := missCause
		if maxElig > 0 && parsed.TotalTokens > maxElig && bestHitTokens == maxElig {
			cause = CauseAboveMaximum
		} else if minElig > 0 && parsed.TotalTokens < minElig {
			cause = CauseBelowMinimum
		}
		res.Intervals = append(res.Intervals, IntervalRecord{
			StartTokens: bestHitTokens, EndTokens: parsed.TotalTokens, Bin: "uncached", PrimaryCause: cause,
		})
	}
	res.Bins = bins
}

// buildResidencyChunks builds cumulative prefix checkpoints. When blockSize > 0,
// long positions with RawText are split into exact blockSize-token sub-chunks
// so a mutation after a common full block still reuses all leading full blocks.
func buildResidencyChunks(positions []WirePosition, cumTokens []int, cumDigests []string, counter UnitCounter, blockSize int) []prefixChunk {
	if blockSize <= 0 {
		chunks := make([]prefixChunk, len(positions))
		for i := range positions {
			chunks[i] = prefixChunk{cumTokens: cumTokens[i], digest: cumDigests[i]}
		}
		return chunks
	}
	var chunks []prefixChunk
	running := 0
	prevDigest := ""
	for _, pos := range positions {
		if pos.Tokens <= blockSize || pos.RawText == "" || counter.countFn == nil {
			running += pos.Tokens
			prevDigest = sha256Hex([]byte(prevDigest + "|" + pos.ContentHash))
			chunks = append(chunks, prefixChunk{cumTokens: running, digest: prevDigest})
			continue
		}
		rem := pos.RawText
		remTokens := pos.Tokens
		partIdx := 0
		for remTokens > blockSize && len(rem) > 0 {
			splitByte, chunkToks := findTokenSplit(rem, counter, blockSize)
			if splitByte <= 0 || splitByte >= len(rem) || chunkToks <= 0 {
				break
			}
			piece := rem[:splitByte]
			running += chunkToks
			pieceHash := sha256Hex([]byte(fmt.Sprintf("%s:%s:blk%d:%s", pos.Section, pos.BlockType, partIdx, piece)))
			prevDigest = sha256Hex([]byte(prevDigest + "|" + pieceHash))
			chunks = append(chunks, prefixChunk{cumTokens: running, digest: prevDigest})
			rem = rem[splitByte:]
			remTokens -= chunkToks
			partIdx++
		}
		if remTokens > 0 {
			running += remTokens
			tailHash := sha256Hex([]byte(fmt.Sprintf("%s:%s:blk%d:%s", pos.Section, pos.BlockType, partIdx, rem)))
			prevDigest = sha256Hex([]byte(prevDigest + "|" + tailHash))
			chunks = append(chunks, prefixChunk{cumTokens: running, digest: prevDigest})
		}
	}
	return chunks
}

func findTokenSplit(text string, counter UnitCounter, target int) (int, int) {
	// Binary search over UTF-8 rune start offsets for the shortest prefix with Count >= target.
	offsets := make([]int, 0, utf8.RuneCountInString(text)+1)
	for i := range text {
		offsets = append(offsets, i)
	}
	offsets = append(offsets, len(text))
	lo, hi := 1, len(offsets)-1
	for lo < hi {
		mid := (lo + hi) / 2
		n, err := counter.Count(text[:offsets[mid]])
		if err != nil {
			return 0, 0
		}
		if n >= target {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	cut := offsets[lo]
	n, err := counter.Count(text[:cut])
	if err != nil {
		return 0, 0
	}
	return cut, n
}
