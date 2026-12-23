package promptcachesim

import (
	"fmt"
	"strings"
	"time"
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

// buildResidencyChunks builds cumulative prefix checkpoints.
// When blockSize > 0 and counter.CanSplitUnits(), every position is projected
// into one unified stream of semantically framed atomic units (preserving
// position index, FramingKey, and unit index) and grouped into exact
// blockSize-token blocks. This guarantees:
//   - identical first-block keys across 4-token vs 8-token positions,
//   - offset blocks spanning multiple positions, and
//   - zero false hits across role or tool_call_id changes.
//
// When counter does not expose exact sub-position units (e.g. arbitrary BPE),
// residency stays conservatively position-granular without assuming additivity.
func buildResidencyChunks(positions []WirePosition, cumTokens []int, cumDigests []string, counter UnitCounter, blockSize int) []prefixChunk {
	if blockSize <= 0 || !counter.CanSplitUnits() {
		chunks := make([]prefixChunk, len(positions))
		for i := range positions {
			chunks[i] = prefixChunk{cumTokens: cumTokens[i], digest: cumDigests[i]}
		}
		return chunks
	}

	var chunks []prefixChunk
	var blockBuf strings.Builder
	inBlock := 0
	running := 0
	prevDigest := ""

	flushBlock := func() {
		if inBlock == 0 {
			return
		}
		blockHash := sha256Hex([]byte(blockBuf.String()))
		prevDigest = sha256Hex([]byte(prevDigest + "|blk:" + blockHash))
		chunks = append(chunks, prefixChunk{cumTokens: running, digest: prevDigest})
		blockBuf.Reset()
		inBlock = 0
	}

	for posIdx, pos := range positions {
		framing := pos.FramingKey
		if framing == "" {
			framing = sha256Hex([]byte(string(pos.Section) + "|" + pos.BlockType))
		}
		units, ok := counter.SplitUnits(pos.RawText)
		if !ok || len(units) != pos.Tokens {
			// Fallback for non-splittable or opaque positions: emit opaque units bound to ContentHash.
			for u := 0; u < pos.Tokens; u++ {
				fmt.Fprintf(&blockBuf, "p=%d;f=%s;h=%s;u=%d|", posIdx, framing, pos.ContentHash, u)
				inBlock++
				running++
				if inBlock == blockSize {
					flushBlock()
				}
			}
			continue
		}
		for u, tokText := range units {
			fmt.Fprintf(&blockBuf, "p=%d;f=%s;u=%d;t=%x|", posIdx, framing, u, tokText)
			inBlock++
			running++
			if inBlock == blockSize {
				flushBlock()
			}
		}
	}
	return chunks
}
