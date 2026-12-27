package checkpoint

import (
	"fmt"
	"slices"
	"strings"
)

// LineRangeReplacement replaces the 1-based inclusive line range [StartLine, EndLine]
// of the target text with Content.
type LineRangeReplacement struct {
	StartLine int
	EndLine   int
	Content   string
}

// ResolveLineRanges replaces the stated 1-based target line ranges and merges every
// worker edit that touches none of those ranges using the same 3-way line merge.
// Any collision not covered by a stated range stays open (clean=false).
// Unchosen bytes and line endings stay intact; when a replacement omits a trailing
// line ending, the last chosen line's ending is carried over.
func ResolveLineRanges(base, target, worker []byte, ranges []LineRangeReplacement) ([]byte, []ConflictSection, bool, error) {
	if len(ranges) == 0 {
		merged, sections, clean := MergeLines(base, target, worker)
		return merged, sections, clean, nil
	}
	bLines := splitLinesKeepTerm(string(base))
	tLines := splitLinesKeepTerm(string(target))
	wLines := splitLinesKeepTerm(string(worker))

	sorted := slices.Clone(ranges)
	slices.SortFunc(sorted, func(a, b LineRangeReplacement) int {
		if a.StartLine != b.StartLine {
			return a.StartLine - b.StartLine
		}
		return a.EndLine - b.EndLine
	})
	for i, r := range sorted {
		if r.StartLine < 1 || r.EndLine < r.StartLine || r.StartLine > len(tLines) || r.EndLine > len(tLines) {
			return nil, nil, false, fmt.Errorf("line range %d-%d is outside the %d-line target", r.StartLine, r.EndLine, len(tLines))
		}
		if i > 0 && r.StartLine <= sorted[i-1].EndLine {
			return nil, nil, false, fmt.Errorf("line range %d-%d overlaps %d-%d", r.StartLine, r.EndLine, sorted[i-1].StartLine, sorted[i-1].EndLine)
		}
	}

	chosen := make([]targetRange, len(sorted))
	for i, r := range sorted {
		text := r.Content
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += lineEnding(tLines[r.EndLine-1])
		}
		var repl []string
		if text != "" {
			repl = splitLinesKeepTerm(text)
		}
		chosen[i] = targetRange{start: r.StartLine - 1, end: r.EndLine, repl: repl}
	}

	tEdits := diffLines(bLines, tLines)
	wEdits := diffLines(bLines, wLines)
	settleSharedEdits(tEdits, wEdits)

	mergedTEdits, chosenFlags := applyChosenTargetRanges(tLines, tEdits, chosen)
	var filteredW []lineEdit
	for _, we := range wEdits {
		touched := false
		for i, te := range mergedTEdits {
			if chosenFlags[i] && editsOverlap(te, we) {
				touched = true
				break
			}
		}
		if !touched {
			filteredW = append(filteredW, we)
		}
	}

	patchedTarget := buildPatchedTargetLines(tLines, chosen)
	merged, sections, clean := combineLineEdits(bLines, patchedTarget, wLines, mergedTEdits, filteredW)
	return merged, sections, clean, nil
}

type targetRange struct {
	start int
	end   int
	repl  []string
}

func lineEnding(line string) string {
	if strings.HasSuffix(line, "\r\n") {
		return "\r\n"
	}
	if strings.HasSuffix(line, "\n") {
		return "\n"
	}
	return ""
}

func buildPatchedTargetLines(tLines []string, chosen []targetRange) []string {
	var out []string
	pos := 0
	for _, c := range chosen {
		out = append(out, tLines[pos:c.start]...)
		out = append(out, c.repl...)
		pos = c.end
	}
	out = append(out, tLines[pos:]...)
	return out
}

func tEditTouchesRange(ts, te, cs, ce int) bool {
	if ts < te {
		return ts < ce && cs < te
	}
	return cs < ts && ts < ce
}

func applyChosenTargetRanges(tLines []string, tEdits []lineEdit, chosen []targetRange) ([]lineEdit, []bool) {
	type targetSpan struct{ start, end int }
	tSpans := make([]targetSpan, len(tEdits))
	shift := 0
	for i, e := range tEdits {
		ts := e.startIdx + shift
		te := ts + len(e.repl)
		tSpans[i] = targetSpan{start: ts, end: te}
		shift += len(e.repl) - (e.endIdx - e.startIdx)
	}

	var merged []lineEdit
	var flags []bool
	ti, ci, shift := 0, 0, 0
	for ti < len(tEdits) || ci < len(chosen) {
		if ti < len(tEdits) && (ci >= len(chosen) || (tSpans[ti].end <= chosen[ci].start && !tEditTouchesRange(tSpans[ti].start, tSpans[ti].end, chosen[ci].start, chosen[ci].end))) {
			merged = append(merged, tEdits[ti])
			flags = append(flags, false)
			shift += len(tEdits[ti].repl) - (tEdits[ti].endIdx - tEdits[ti].startIdx)
			ti++
			continue
		}
		c0, c1 := ci, ci+1
		t0, t1 := ti, ti
		for {
			grew := false
			for t1 < len(tEdits) && tEditTouchesRange(tSpans[t1].start, tSpans[t1].end, chosen[c1-1].start, chosen[c1-1].end) {
				t1++
				grew = true
			}
			for c1 < len(chosen) && t1 > t0 && tEditTouchesRange(tSpans[t1-1].start, tSpans[t1-1].end, chosen[c1].start, chosen[c1].end) {
				c1++
				grew = true
			}
			if !grew {
				break
			}
		}
		expTStart := chosen[c0].start
		bStart := expTStart - shift
		earliest := bStart
		if t1 > t0 {
			if tSpans[t0].start < expTStart {
				expTStart = tSpans[t0].start
				bStart = tEdits[t0].startIdx
			}
			for k := t0; k < t1; k++ {
				earliest = min(earliest, tEdits[k].earliest)
				shift += len(tEdits[k].repl) - (tEdits[k].endIdx - tEdits[k].startIdx)
			}
		}
		expTEnd := chosen[c1-1].end
		bEnd := expTEnd - shift
		if t1 > t0 && tSpans[t1-1].end > expTEnd {
			expTEnd = tSpans[t1-1].end
			bEnd = tEdits[t1-1].endIdx
		}
		var repl []string
		pos := expTStart
		for k := c0; k < c1; k++ {
			repl = append(repl, tLines[pos:chosen[k].start]...)
			repl = append(repl, chosen[k].repl...)
			pos = chosen[k].end
		}
		repl = append(repl, tLines[pos:expTEnd]...)
		merged = append(merged, lineEdit{startIdx: bStart, endIdx: bEnd, repl: repl, earliest: earliest})
		flags = append(flags, true)
		ti, ci = t1, c1
	}
	return merged, flags
}
