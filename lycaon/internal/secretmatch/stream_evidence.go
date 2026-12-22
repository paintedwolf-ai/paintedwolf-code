package secretmatch

import (
	"context"
	"math"
	"strings"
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
// yet be certified safe before EOF:
//   - For harvested/registered needles: exact linear KMP proper-prefix-suffix
//     length O(|needle| + |tail|).
//   - For managed encoded echoes: any trailing base64 run when managed needles
//     are active, bounded by screenOverlap.
//   - For catalog detectors: any unclosed PEM block or incomplete trailing line
//     (bytes after the last newline), bounded by screenOverlap.
//
// It reuses the bounded needle snapshot loaded by ScreenBytes, charges scratch
// memory and detector work against s.memory and s.bounds.DetectorWork, and
// honors ctx cancellation.
func (s *streamScreen) streamUncertainSuffix(ctx context.Context, text string) (int, error) {
	if len(text) == 0 {
		return 0, nil
	}
	origin := max(int(s.inputOrigin-s.base), 0)
	if origin >= len(text) {
		return 0, nil
	}
	body := text[origin:]
	overlap := s.matcher.screenOverlap()

	// Check whether a full match already covers the very end of the stream.
	streamEnd := s.base + int64(len(s.buffer))
	endCovered := false
	for _, hit := range s.hits.values {
		if hit.end >= streamEnd {
			endCovered = true
			break
		}
	}

	longest := 0
	if !endCovered && len(s.needles) > 0 {
		var work int64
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
	}

	// Managed encoded echoes: hold any trailing base64 run (bounded by overlap)
	// when managed needles exist so a chunk-split encoded echo cannot leak.
	if s.policy.ManagedEchoes && !endCovered {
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
			if b64Tail >= 2 && b64Tail > longest {
				longest = b64Tail
			}
		}
	}

	// Catalog detector uncertainty: without EOF, an incomplete trailing line or
	// an unclosed PEM block within the trailing overlap window can still
	// complete into a catalog secret match on the next chunk.
	if s.matcher.detector != nil {
		tail := body
		if len(tail) > overlap {
			tail = tail[len(tail)-overlap:]
		}
		if nl := strings.LastIndexByte(tail, '\n'); nl < 0 {
			if len(tail) > longest {
				longest = len(tail)
			}
		} else if rem := len(tail) - (nl + 1); rem > longest {
			longest = rem
		}
		if beginIdx := strings.LastIndex(tail, "-----BEGIN "); beginIdx >= 0 {
			if !strings.Contains(tail[beginIdx:], "-----END ") {
				if pemLen := len(tail) - beginIdx; pemLen > longest {
					longest = pemLen
				}
			}
		}
	}

	return min(longest, len(body)), nil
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
