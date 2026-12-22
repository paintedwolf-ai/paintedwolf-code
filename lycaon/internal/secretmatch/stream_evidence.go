package secretmatch

import (
	"context"
	"math"
	"strings"

	gconfig "github.com/zricethezav/gitleaks/v8/config"
)

// streamEvidence snapshots source-owned immutable values and charges only the
// per-screen copied descriptors, serializer scratch, and retained needle index.
func (m *Matcher) streamEvidence(ctx context.Context, memory *streamMemory) ([]streamNeedle, error) {
	local, _ := ctx.Value(screeningValuesKey{}).([]Remembered)
	var source []HarvestedValue
	if m.harvestSource != nil {
		source = m.harvestSource(ctx)
	}
	if err := memory.take(int64(len(source)+len(local)) * 512); err != nil {
		return nil, err
	}
	values := make([]HarvestedValue, 0, len(source)+len(local))
	current := make(map[string]bool, len(local))
	for _, v := range local {
		current[v.Secret] = true
	}
	for _, v := range source {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if IsManagedRule(v.RuleID) && current[v.Secret] {
			continue
		}
		values = append(values, v)
	}
	for _, v := range local {
		if m.fingerprinter != nil {
			values = append(values, HarvestedValue{Secret: v.Secret, Name: v.Name, Container: v.Origin, RuleID: v.RuleID, Title: v.Title, Source: v.Source, Reference: v.Reference, Retired: v.Retired, NonDisclosable: v.NonDisclosable, Fingerprint: m.fingerprinter.Fingerprint(v.Secret)})
		}
	}
	var out []streamNeedle
	for _, v := range values {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(v.Secret) > MaxSecretBytes {
			return nil, &StreamLimitError{"secret_bytes", MaxSecretBytes, int64(len(v.Secret))}
		}
		// Reserve the bound on every spelling before using the serializers;
		// duplicates can only reduce the retained index.
		allowance := needleBound(v.Secret, MinNeedleRunes(v.NonDisclosable), 512)
		if err := memory.take(allowance); err != nil {
			return nil, err
		}
		needles := harvestNeedles(v.Secret, MinNeedleRunes(v.NonDisclosable))
		retained := int64(len(needles)) * 512
		for _, n := range needles {
			retained += int64(len(n.text))
		}
		if retained > allowance {
			return nil, &StreamLimitError{"screen_memory_bytes", memory.maximum, memory.used + retained - allowance}
		}
		if err := memory.take(int64(len(out)+len(needles)) * 512); err != nil {
			return nil, err
		}
		next := make([]streamNeedle, 0, len(out)+len(needles))
		next = append(next, out...)
		for _, n := range needles {
			next = append(next, streamNeedle{needle: n, value: v})
		}
		memory.release(int64(cap(out)) * 512)
		out = next
		memory.release(allowance - retained)
	}
	memory.release(int64(cap(values)) * 512)
	return out, nil
}

// streamUncertainSuffix computes the trailing byte count of text that cannot
// yet be certified safe before EOF, strictly from the owning detectors' actual
// contracts (zero line/marker heuristics):
//   - Harvested/registered needles: exact linear KMP proper-prefix-suffix length.
//   - Managed encoded echoes: any trailing base64 run when managed needles are
//     active, bounded by screenOverlap.
//   - Catalog detector: when every active rule is provably prefix-gated
//     (every match starts with a literal in detectorPrefixLiterals) and
//     MaxDecodeDepth == 0, holds back from the earliest unredacted prefix
//     literal or proper prefix in the trailing screenOverlap window; whenever
//     any active rule can match sensitive bytes before its required literal
//     (keywordless, contains/interior/trailing literal, unbounded prefix, or
//     MaxDecodeDepth > 0), fails closed to the proven conservative
//     screenOverlap bound.
//
// It charges scratch memory and detector work against s.memory and
// s.bounds.DetectorWork, and honors ctx cancellation.
func (s *streamScreen) streamUncertainSuffix(ctx context.Context, text string) (int, error) {
	if len(text) == 0 {
		return 0, nil
	}
	origin := max(int(s.inputOrigin-s.base), 0)
	if origin >= len(text) {
		return 0, nil
	}
	// Evaluate uncertainty over the full unredacted retained raw suffix from
	// origin (never clamping to lastHitEnd): a completed shorter inner match
	// can sit inside a longer still-partial candidate whose preceding prefix
	// would otherwise be exposed. Callers map the earliest uncertain raw offset
	// to rendered output coordinates via mapInputOffsetToOutput after flush.
	body := text[origin:]
	overlap := s.matcher.screenOverlap()

	var work int64
	longest := 0
	for i := range s.needles {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		needle := s.needles[i].needle.text
		m := len(needle) - 1 // strictly proper prefix
		if m <= longest || m <= 0 {
			continue
		}
		if m > math.MaxInt32 {
			return 0, &StreamLimitError{"secret_bytes", MaxSecretBytes, int64(len(needle))}
		}
		tailLen := min(len(body), m)
		if tailLen <= longest {
			continue
		}
		stepWork := int64(m + tailLen)
		work += stepWork
		if work > s.bounds.DetectorWork {
			return 0, &StreamLimitError{"screen_work_units", s.bounds.DetectorWork, work}
		}
		lpsCharge := int64(m) * 4 // matches make([]int32, m) exactly on 32- and 64-bit hosts
		if err := s.memory.take(lpsCharge); err != nil {
			return 0, err
		}
		matched := kmpProperPrefixSuffixLen(needle[:m], body[len(body)-tailLen:])
		s.memory.release(lpsCharge)
		if matched > longest {
			longest = matched
		}
	}

	// Managed encoded echoes: hold any trailing base64 run (bounded by overlap)
	// when managed needles are active so a chunk-split encoded echo cannot leak.
	if s.policy.ManagedEchoes {
		hasManaged := false
		for i := range s.needles {
			if IsManagedRule(s.needles[i].value.RuleID) && s.needles[i].needle.whole && s.needles[i].needle.text == s.needles[i].value.Secret {
				hasManaged = true
				break
			}
		}
		if hasManaged {
			b64Tail := 0
			limit := min(len(body), overlap)
			for b64Tail < limit {
				ch := body[len(body)-1-b64Tail]
				if !base64Byte(ch) && ch != '=' {
					break
				}
				b64Tail++
			}
			if b64Tail > longest {
				longest = b64Tail
			}
		}
	}

	// Catalog detector uncertainty derived directly from the detector's own
	// prefix-gate proof and overlap window.
	if s.matcher.detector != nil {
		tail := body
		if len(tail) > overlap {
			tail = tail[len(tail)-overlap:]
		}
		if s.matcher.hasNonPrefixRules || s.matcher.detector.MaxDecodeDepth > 0 || len(s.matcher.detectorPrefixLiterals) == 0 {
			if len(tail) > longest {
				longest = len(tail)
			}
		} else {
			folded := gconfig.FoldKeyword(tail)
			if len(folded) != len(tail) {
				// Non-byte-length-preserving fold: fall back to conservative overlap bound.
				if len(tail) > longest {
					longest = len(tail)
				}
			} else {
				for _, lit := range s.matcher.detectorPrefixLiterals {
					if err := ctx.Err(); err != nil {
						return 0, err
					}
					stepWork := int64(len(lit) + len(folded))
					work += stepWork
					if work > s.bounds.DetectorWork {
						return 0, &StreamLimitError{"screen_work_units", s.bounds.DetectorWork, work}
					}
					if idx := strings.Index(folded, lit); idx >= 0 {
						if rem := len(folded) - idx; rem > longest {
							longest = rem
						}
					}
					if m := len(lit) - 1; m > longest {
						tailLen := min(len(folded), m)
						if tailLen > longest {
							lpsCharge := int64(m) * 4
							if err := s.memory.take(lpsCharge); err != nil {
								return 0, err
							}
							matched := kmpProperPrefixSuffixLen(lit[:m], folded[len(folded)-tailLen:])
							s.memory.release(lpsCharge)
							if matched > longest {
								longest = matched
							}
						}
					}
				}
			}
		}
	}

	return min(longest, len(body)), nil
}

// mapInputOffsetToOutput maps an input byte offset (relative to inputOrigin)
// into exact rendered output byte coordinates using prunedSpanShift and the
// ordered replacement spans emitted since s.base. If inputOff falls strictly
// inside a replacement span, it snaps conservatively to sp.OutputStart so a
// replacement token is never split.
func mapInputOffsetToOutput(inputOff, prunedShift int64, spans []StreamSpan) int64 {
	shift := prunedShift
	for _, sp := range spans {
		if sp.InputEnd <= inputOff {
			shift += (sp.OutputEnd - sp.OutputStart) - (sp.InputEnd - sp.InputStart)
			continue
		}
		if sp.InputStart < inputOff {
			return sp.OutputStart
		}
		break
	}
	out := inputOff + shift
	if out < 0 {
		return 0
	}
	return out
}

// kmpProperPrefixSuffixLen returns the length of the longest prefix of pat that
// is a suffix of tail, in strictly linear O(len(pat) + len(tail)) time using
// 4-byte int32 elements matching the reserved scratch charge.
func kmpProperPrefixSuffixLen(pat, tail string) int {
	m := len(pat)
	if m == 0 || len(tail) == 0 {
		return 0
	}
	lps := make([]int32, m)
	for i, k := 1, int32(0); i < m; i++ {
		for k > 0 && pat[i] != pat[k] {
			k = lps[k-1]
		}
		if pat[i] == pat[k] {
			k++
			lps[i] = k
		}
	}
	k := int32(0)
	for i := 0; i < len(tail); i++ {
		for k > 0 && tail[i] != pat[k] {
			k = lps[k-1]
		}
		if tail[i] == pat[k] {
			k++
			if int(k) == m && i+1 < len(tail) {
				k = lps[k-1]
			}
		}
	}
	return int(k)
}

func (m *Matcher) streamHarvest(ctx context.Context, text string, base, until int64, eof bool, needles []streamNeedle, hits *streamHits) error {
	for i := range needles {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := &needles[i]
		if !n.value.NonDisclosable && n.occurrences >= maxHarvestOccurrences {
			n.cursor = until
			continue
		}
		begin := max(n.cursor, base)
		if begin >= until {
			continue
		}
		// A candidate beginning before until has complete right boundary context.
		// needleMatchesVisit is shared with whole-input screening; its cursor and
		// occurrence count live across windows in this adapter.
		state := needleCursor{byteAt: int(begin - base), occurrences: n.occurrences, ctx: ctx}
		transient := int64(len(n.needle.plain))*96 + 1024
		if err := hits.memory.take(transient); err != nil {
			return err
		}
		err := m.needleMatchesVisit(text, n.needle, n.value, &state, int(until-base), func(hit Match, start, end int) error {
			return hits.add(streamMatch{hit: hit, start: base + int64(start), end: base + int64(end)})
		})
		hits.memory.release(transient)
		if err != nil {
			return err
		}
		n.cursor = base + int64(state.byteAt)
		n.occurrences = state.occurrences
		if !eof && n.cursor < until {
			n.cursor = until
		}
	}
	return nil
}

// streamCatalog calls only the selected bounded detector entry point. Its meter
// borrows from the same pool as retained input and pending evidence.
func (m *Matcher) streamCatalog(ctx context.Context, text string, base int64, memory *streamMemory, hits *streamHits, work int64) error {
	if m.detector == nil {
		return nil
	}
	var borrowed int64
	reserve := func(n int64) error {
		if err := memory.take(n); err != nil {
			return err
		}
		borrowed += n
		return nil
	}
	defer func() { memory.release(borrowed) }()
	findings, err := m.boundedFindings(ctx, text, memory.available(), work, reserve, func(n int64) { borrowed -= n; memory.release(n) })
	if err != nil {
		return err
	}
	for i := range findings {
		if err := ctx.Err(); err != nil {
			return err
		}
		// GenericShape can inspect all matched runes even though its output is short.
		transient := int64(len(findings[i].Secret)+len(findings[i].Match))*96 + 1024
		if err := memory.take(transient); err != nil {
			return err
		}
		hit, ok := findingToMatch(text, &findings[i], m)
		memory.release(transient)
		if ok {
			f := &findings[i]
			if err := hits.add(streamMatch{hit, base + int64(f.SecretStart), base + int64(f.SecretEnd)}); err != nil {
				return err
			}
		}
		findings[i].Secret = ""
		findings[i].Match = ""
		findings[i].Line = ""
		findings[i].Fragment = nil
	}
	return nil
}
