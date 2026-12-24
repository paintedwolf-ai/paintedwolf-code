package checkpoint

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/internal/textfile"
)

// FileVersion is what one side holds at a place: a regular file's bytes, or no file.
type FileVersion struct {
	Exists bool
	Body   []byte
}

// Equal reports whether two versions hold the same. No file differs from an empty one.
func (v FileVersion) Equal(other FileVersion) bool {
	return v.Exists == other.Exists && bytes.Equal(v.Body, other.Body)
}

// FileMerge is what landing one changed file leaves, or why it does not land.
type FileMerge struct {
	Result   FileVersion
	Conflict ConflictKind
	// Hunks are the places where both sides changed the same lines differently.
	Hunks []MergeHunk
}

// MergeHunk is one place where both sides changed the same lines. Its lines are
// numbered from 1 as the target has them, and name at least one line.
type MergeHunk struct {
	StartLine, EndLine   int
	Base, Target, Worker string
}

// LineReplacement decides the target's lines from StartLine to EndLine.
type LineReplacement struct {
	StartLine, EndLine int
	Content            string
}

// ErrUnresolvedLines reports changes that the replacements leave undecided.
var ErrUnresolvedLines = errors.New("changes are left undecided")

// MergeFile lands the worker's change from base onto target. It is the only merge
// of file content: what judges a result and what lands it both call it.
func MergeFile(base, target, worker FileVersion) FileMerge {
	switch {
	case target.Equal(worker):
		return FileMerge{Result: target}
	case target.Equal(base):
		return FileMerge{Result: worker}
	case !target.Exists || !worker.Exists:
		return FileMerge{Conflict: ConflictModifyDelete}
	case worker.Equal(base):
		return FileMerge{Result: target}
	}
	merge, conflict := openLineMerge(base, target, worker)
	if conflict != "" {
		return FileMerge{Conflict: conflict}
	}
	if hunks := merge.hunks(); len(hunks) > 0 {
		kind := ConflictContentOverlap
		if !base.Exists {
			kind = ConflictAddAddDifference
		}
		return FileMerge{Conflict: kind, Hunks: hunks}
	}
	body, err := merge.encode(merge.patches)
	if err != nil {
		return FileMerge{Conflict: ConflictNotText}
	}
	return FileMerge{Result: FileVersion{Exists: true, Body: body}}
}

// ResolveFile merges as MergeFile does, with some of the target's lines decided
// by replacements. The worker's changes to other lines land too.
func ResolveFile(base, target, worker FileVersion, replacements []LineReplacement) ([]byte, error) {
	if !target.Exists {
		return nil, errors.New("there is no file to replace lines of")
	}
	if !worker.Exists {
		worker = target
	}
	merge, conflict := openLineMerge(base, target, worker)
	if conflict != "" {
		return nil, fmt.Errorf("%s: only whole content can replace this file", conflict)
	}
	decided, err := merge.replace(replacements)
	if err != nil {
		return nil, err
	}
	edits := slices.Clone(decided)
	for _, patch := range merge.patches {
		changed := hunkRange{start: patch.startIdx, end: patch.endIdx}
		if patch.conflict {
			// The hunk that names the conflict may be wider than the change.
			changed = merge.hunkOver(patch.baseStart, patch.baseEnd)
		}
		from, to := changed.start, changed.end
		first, last := changed.lines()
		next := sort.Search(len(decided), func(i int) bool { return decided[i].endIdx > from })
		inside := from == to && next < len(decided) && decided[next].startIdx < from
		taken := 0
		for ; next < len(decided) && decided[next].startIdx < to; next++ {
			taken += min(to, decided[next].endIdx) - max(from, decided[next].startIdx)
		}
		switch {
		case len(merge.target) == 0 && len(decided) > 0, inside:
			// What replaces an empty file or the lines around an insertion decides it too.
		case patch.conflict && taken == 0:
			return nil, fmt.Errorf("%w: both sides changed lines %d-%d", ErrUnresolvedLines, first, last)
		case !patch.conflict && taken == 0:
			edits = append(edits, patch.lineEdit)
		case !patch.conflict && taken < to-from:
			return nil, fmt.Errorf("%w: the worker changed lines %d-%d together, and only some of them are replaced", ErrUnresolvedLines, first, last)
		}
	}
	slices.SortFunc(edits, func(a, b lineEdit) int { return cmp.Or(a.startIdx-b.startIdx, a.endIdx-b.endIdx) })
	patches := make([]linePatch, len(edits))
	for i, edit := range edits {
		patches[i] = linePatch{lineEdit: edit}
	}
	return merge.encode(patches)
}

// linePatch changes a range of the target's lines to what the worker made of them.
type linePatch struct {
	lineEdit
	// conflict means that the target changed the same lines, base[baseStart:baseEnd], otherwise.
	conflict           bool
	baseStart, baseEnd int
}

type lineMerge struct {
	encoding string
	// eol is the ending of a line that the target did not have.
	eol                 string
	base, target        []string
	targetEdits, worker []lineEdit
	// shifts is how many more lines the target has than the base after each of its edits.
	shifts  []int
	patches []linePatch
}

// bytesAsStored stands for a text whose encoding does not say itself. Its lines
// merge as the bytes they are.
const bytesAsStored = ""

func decodeVersion(version FileVersion, limits textfile.Limits) (text, encoding string, ok bool) {
	text, detection, err := textfile.Decode(version.Body, limits)
	if errors.Is(err, textfile.ErrUnsupported) && !bytes.ContainsRune(version.Body, 0) {
		return string(version.Body), bytesAsStored, true
	}
	return text, detection.Encoding, err == nil
}

// sharedEncoding is the one in which the lines of both texts can stand in one file.
func sharedEncoding(target, targetEncoding, worker, workerEncoding string) (string, bool) {
	switch {
	case targetEncoding == workerEncoding, worker == "":
		return targetEncoding, true
	case target == "":
		return workerEncoding, true
	case targetEncoding == bytesAsStored && workerEncoding == textfile.UTF8 && isASCII(worker),
		workerEncoding == bytesAsStored && targetEncoding == textfile.UTF8 && isASCII(target):
		return bytesAsStored, true
	}
	return "", false
}

func isASCII(text string) bool {
	return !strings.ContainsFunc(text, func(r rune) bool { return r > unicode.MaxASCII })
}

// openLineMerge compares the lines of three texts. Both sides have to be text in
// one encoding, whose byte-order mark is no part of the text.
func openLineMerge(base, target, worker FileVersion) (*lineMerge, ConflictKind) {
	limits := textfile.LimitsForRaw(int64(len(base.Body)) + int64(len(target.Body)) + int64(len(worker.Body)) + 1)
	baseText, _, baseOK := decodeVersion(base, limits)
	targetText, targetEncoding, targetOK := decodeVersion(target, limits)
	workerText, workerEncoding, workerOK := decodeVersion(worker, limits)
	if !baseOK || !targetOK || !workerOK {
		return nil, ConflictNotText
	}
	encoding, shared := sharedEncoding(targetText, targetEncoding, workerText, workerEncoding)
	if !shared {
		return nil, ConflictEncodingChanged
	}
	merge := &lineMerge{encoding: encoding, eol: textfile.EOLOf(targetText), base: splitLinesKeepTerm(baseText), target: splitLinesKeepTerm(targetText)}
	merge.targetEdits, merge.worker = diffLines(merge.base, merge.target), diffLines(merge.base, splitLinesKeepTerm(workerText))
	settleSharedEdits(merge.targetEdits, merge.worker)
	merge.shifts = make([]int, len(merge.targetEdits))
	shift := 0
	for i, edit := range merge.targetEdits {
		shift += len(edit.repl) - (edit.endIdx - edit.startIdx)
		merge.shifts[i] = shift
	}
	merge.combine()
	return merge, ""
}

// combine lists what the worker changed as patches of the target, in order.
// Changes that touch each other become one patch.
func (m *lineMerge) combine() {
	t, w, shift := 0, 0, 0
	for t < len(m.targetEdits) || w < len(m.worker) {
		tFrom, wFrom := t, w
		if w == len(m.worker) || t < len(m.targetEdits) && m.targetEdits[t].startIdx <= m.worker[w].startIdx {
			t++
		} else {
			w++
		}
		for grown := true; grown; {
			grown = false
			if t < len(m.targetEdits) && w > wFrom && editsOverlap(m.targetEdits[t], m.worker[w-1]) {
				t, grown = t+1, true
			}
			if w < len(m.worker) && t > tFrom && editsOverlap(m.targetEdits[t-1], m.worker[w]) {
				w, grown = w+1, true
			}
		}
		start, end := spanOf(m.targetEdits[tFrom:t], m.worker[wFrom:w])
		held := editedLines(m.base, m.targetEdits[tFrom:t], start, end)
		if w > wFrom {
			made := editedLines(m.base, m.worker[wFrom:w], start, end)
			if !slices.Equal(held, made) {
				m.patches = append(m.patches, linePatch{
					lineEdit: lineEdit{startIdx: start + shift, endIdx: start + shift + len(held), repl: made},
					conflict: t > tFrom, baseStart: start, baseEnd: end,
				})
			}
		}
		shift += len(held) - (end - start)
	}
}

// hunkRange is a range of base lines, and target[start:end] is what became of it.
type hunkRange struct{ from, to, start, end int }

// lines are the target's lines that the range is shown as, counted from 1. An
// empty file is shown as one line.
func (r hunkRange) lines() (first, last int) { return r.start + 1, max(r.start+1, r.end) }

// hunks lists the conflicts so that no two name the same line.
func (m *lineMerge) hunks() []MergeHunk {
	var ranges []hunkRange
	for _, patch := range m.patches {
		if !patch.conflict {
			continue
		}
		next := m.hunkOver(patch.baseStart, patch.baseEnd)
		for len(ranges) > 0 {
			last := ranges[len(ranges)-1]
			first, _ := next.lines()
			if _, shown := last.lines(); first > shown {
				break
			}
			next = m.hunkOver(min(last.from, next.from), max(last.to, next.to))
			ranges = ranges[:len(ranges)-1]
		}
		ranges = append(ranges, next)
	}
	out := make([]MergeHunk, len(ranges))
	for i, at := range ranges {
		first, last := at.lines()
		out[i] = MergeHunk{
			StartLine: first, EndLine: last,
			Base: strings.Join(m.base[at.from:at.to], ""), Target: strings.Join(m.target[at.start:at.end], ""),
			Worker: strings.Join(editedLines(m.base, m.worker, at.from, at.to), ""),
		}
	}
	return out
}

// hunkOver widens a range of base lines until it cuts no change in two and the
// target holds a line of it.
func (m *lineMerge) hunkOver(from, to int) hunkRange {
	for {
		for {
			targetFrom, targetTo := wholeEdits(m.targetEdits, from, to)
			workerFrom, workerTo := wholeEdits(m.worker, targetFrom, targetTo)
			if workerFrom == from && workerTo == to {
				break
			}
			from, to = workerFrom, workerTo
		}
		start := from + m.shiftBefore(from, false)
		end := to + m.shiftBefore(to, true)
		switch {
		case start < end || from == 0 && to == len(m.base):
			return hunkRange{from: from, to: to, start: start, end: end}
		case from > 0:
			from--
		default:
			to++
		}
	}
}

// shiftBefore is how many more lines the target has than the base before a base
// line. It counts what the target inserted right there only if asked to.
func (m *lineMerge) shiftBefore(line int, insertions bool) int {
	at := sort.Search(len(m.targetEdits), func(i int) bool {
		edit := m.targetEdits[i]
		return edit.startIdx > line || edit.startIdx == line && !(insertions && edit.endIdx == line)
	})
	if at == 0 {
		return 0
	}
	return m.shifts[at-1]
}

// replace turns replacements into edits of the target's lines. A line that stays
// keeps its ending, and a new one takes that of the lines it replaces.
func (m *lineMerge) replace(replacements []LineReplacement) ([]lineEdit, error) {
	sorted := slices.Clone(replacements)
	slices.SortStableFunc(sorted, func(a, b LineReplacement) int { return a.StartLine - b.StartLine })
	out := make([]lineEdit, 0, len(sorted))
	for i, r := range sorted {
		if m.encoding == bytesAsStored && !isASCII(r.Content) {
			return nil, errors.New("the file's encoding is not known: only ASCII text can replace its lines")
		}
		if len(m.target) == 0 && len(sorted) == 1 && r.StartLine == 1 && r.EndLine == 1 {
			// An empty file is shown as one line.
			return []lineEdit{{repl: splitLinesKeepTerm(r.Content)}}, nil
		}
		if r.StartLine < 1 || r.EndLine < r.StartLine || r.EndLine > len(m.target) {
			return nil, fmt.Errorf("lines %d-%d are outside the file's %d lines", r.StartLine, r.EndLine, len(m.target))
		}
		if i > 0 && r.StartLine <= sorted[i-1].EndLine {
			return nil, fmt.Errorf("lines %d-%d overlap lines %d-%d", r.StartLine, r.EndLine, sorted[i-1].StartLine, sorted[i-1].EndLine)
		}
		replaced, content := strings.Join(m.target[r.StartLine-1:r.EndLine], ""), r.Content
		// Whether the file's last line ends is up to the file.
		if ends := strings.HasSuffix(replaced, "\n"); !ends {
			content = strings.TrimSuffix(strings.TrimSuffix(content, "\n"), "\r")
		} else if content != "" && !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		eol := m.eol
		if strings.Contains(replaced, "\n") {
			eol = textfile.EOLOf(replaced)
		}
		text, _, err := textfile.SerializePreservingMixedEOL(replaced, content, eol)
		if err != nil {
			return nil, fmt.Errorf("lines %d-%d: %w", r.StartLine, r.EndLine, err)
		}
		out = append(out, lineEdit{startIdx: r.StartLine - 1, endIdx: r.EndLine, repl: splitLinesKeepTerm(text)})
	}
	return out, nil
}

func (m *lineMerge) encode(patches []linePatch) ([]byte, error) {
	var text strings.Builder
	at := 0
	write := func(lines []string) {
		for _, line := range lines {
			text.WriteString(line)
		}
	}
	for _, patch := range patches {
		write(m.target[at:patch.startIdx])
		write(patch.repl)
		at = patch.endIdx
	}
	write(m.target[at:])
	if m.encoding == bytesAsStored {
		return []byte(text.String()), nil
	}
	return textfile.EncodeBounded(text.String(), m.encoding, textfile.LimitsForRaw(2*int64(text.Len())+4))
}
