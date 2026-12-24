package checkpoint

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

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

	baseStart, baseEnd int
}

// LineReplacement decides the target's lines from StartLine to EndLine.
type LineReplacement struct {
	StartLine, EndLine int
	Content            string
}

// ErrUnresolvedLines reports overlapping changes that no replacement decides.
var ErrUnresolvedLines = errors.New("overlapping changes are left undecided")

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
		from, to := patch.startIdx, patch.endIdx
		if patch.conflict {
			// The hunk that names the conflict may be wider than the change.
			hunk := merge.hunkOver(patch.baseStart, patch.baseEnd)
			from, to = hunk.StartLine-1, hunk.EndLine
		}
		// An empty file has no lines to compare: what replaces it decides all of it.
		if len(decided) > 0 && len(merge.target) == 0 ||
			slices.ContainsFunc(decided, func(by lineEdit) bool { return by.startIdx < to && from < by.endIdx }) {
			continue
		}
		if patch.conflict {
			return nil, fmt.Errorf("%w: lines %d-%d", ErrUnresolvedLines, from+1, to)
		}
		edits = append(edits, patch.lineEdit)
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
	encoding            string
	limits              textfile.Limits
	base, target        []string
	targetEdits, worker []lineEdit
	patches             []linePatch
}

// openLineMerge compares the lines of three texts. Both sides have to be text in
// one encoding, whose byte-order mark is no part of the text.
func openLineMerge(base, target, worker FileVersion) (*lineMerge, ConflictKind) {
	limits := textfile.LimitsForRaw(int64(len(base.Body)) + int64(len(target.Body)) + int64(len(worker.Body)) + 1)
	open := func(version FileVersion) ([]string, string, bool) {
		text, detection, err := textfile.Decode(version.Body, limits)
		return splitLinesKeepTerm(text), detection.Encoding, err == nil
	}
	baseLines, _, baseOK := open(base)
	targetLines, targetEncoding, targetOK := open(target)
	workerLines, workerEncoding, workerOK := open(worker)
	switch {
	case !baseOK || !targetOK || !workerOK:
		return nil, ConflictNotText
	case len(target.Body) == 0:
		targetEncoding = workerEncoding
	case len(worker.Body) > 0 && targetEncoding != workerEncoding:
		return nil, ConflictEncodingChanged
	}
	merge := &lineMerge{
		encoding: targetEncoding, limits: limits, base: baseLines, target: targetLines,
		targetEdits: diffLines(baseLines, targetLines), worker: diffLines(baseLines, workerLines),
	}
	settleSharedEdits(merge.targetEdits, merge.worker)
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

// hunks lists the conflicts so that no two name the same line.
func (m *lineMerge) hunks() []MergeHunk {
	var out []MergeHunk
	for _, patch := range m.patches {
		if !patch.conflict {
			continue
		}
		hunk := m.hunkOver(patch.baseStart, patch.baseEnd)
		for len(out) > 0 && hunk.StartLine <= out[len(out)-1].EndLine {
			last := out[len(out)-1]
			hunk = m.hunkOver(min(last.baseStart, hunk.baseStart), max(last.baseEnd, hunk.baseEnd))
			out = out[:len(out)-1]
		}
		out = append(out, hunk)
	}
	return out
}

// hunkOver shows what became of a range of base lines, widened until it cuts no
// change in two and the target holds a line of it.
func (m *lineMerge) hunkOver(from, to int) MergeHunk {
	for {
		for grown := true; grown; {
			grown = false
			for _, edit := range slices.Concat(m.targetEdits, m.worker) {
				if edit.startIdx < to && from < edit.endIdx && (edit.startIdx < from || edit.endIdx > to) {
					from, to, grown = min(from, edit.startIdx), max(to, edit.endIdx), true
				}
			}
		}
		held := editedLines(m.base, m.targetEdits, from, to)
		if len(held) == 0 && from > 0 {
			from--
			continue
		}
		if len(held) == 0 && to < len(m.base) {
			to++
			continue
		}
		start := from
		for _, edit := range m.targetEdits {
			if edit.startIdx < from {
				start += len(edit.repl) - (edit.endIdx - edit.startIdx)
			}
		}
		return MergeHunk{
			StartLine: start + 1, EndLine: start + max(1, len(held)),
			Base: strings.Join(m.base[from:to], ""), Target: strings.Join(held, ""),
			Worker:    strings.Join(editedLines(m.base, m.worker, from, to), ""),
			baseStart: from, baseEnd: to,
		}
	}
}

// replace turns replacements into edits of the target's lines, with the line
// endings of the lines they replace.
func (m *lineMerge) replace(replacements []LineReplacement) ([]lineEdit, error) {
	sorted := slices.Clone(replacements)
	slices.SortStableFunc(sorted, func(a, b LineReplacement) int { return a.StartLine - b.StartLine })
	out := make([]lineEdit, 0, len(sorted))
	if len(m.target) == 0 && len(sorted) == 1 && sorted[0].StartLine == 1 && sorted[0].EndLine == 1 {
		// An empty file is shown as one line.
		return []lineEdit{{repl: splitLinesKeepTerm(sorted[0].Content)}}, nil
	}
	for i, r := range sorted {
		if r.StartLine < 1 || r.EndLine < r.StartLine || r.EndLine > len(m.target) {
			return nil, fmt.Errorf("lines %d-%d are outside the file's %d lines", r.StartLine, r.EndLine, len(m.target))
		}
		if i > 0 && r.StartLine <= sorted[i-1].EndLine {
			return nil, fmt.Errorf("lines %d-%d overlap lines %d-%d", r.StartLine, r.EndLine, sorted[i-1].StartLine, sorted[i-1].EndLine)
		}
		content, last := r.Content, m.target[r.EndLine-1]
		if content != "" && !strings.HasSuffix(content, "\n") && strings.HasSuffix(last, "\n") {
			content += "\n"
		}
		eol := "lf"
		if strings.HasSuffix(m.target[r.StartLine-1], "\r\n") {
			eol = "crlf"
		}
		out = append(out, lineEdit{startIdx: r.StartLine - 1, endIdx: r.EndLine, repl: splitLinesKeepTerm(textfile.SerializeEOL(content, eol))})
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
	return textfile.EncodeBounded(text.String(), m.encoding, m.limits)
}
