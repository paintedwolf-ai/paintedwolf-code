package sourcenav

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/repomap"
)

type lineRange struct {
	first int
	last  int
}

type lineSet []lineRange

func (s lineSet) withRange(first, last int) lineSet {
	if first <= 0 || last < first {
		return s
	}
	return append(append(lineSet(nil), s...), lineRange{first: first, last: last})
}

func (s lineSet) contains(line int) bool {
	for _, r := range s {
		if line >= r.first && line <= r.last {
			return true
		}
	}
	return false
}

func (s lineSet) coversSpan(first, last int) bool {
	if first <= 0 || last < first {
		return false
	}
	cur := first
	for cur <= last {
		advanced := false
		for _, r := range s {
			if r.first <= cur && r.last >= cur {
				cur = r.last + 1
				advanced = true
				break
			}
		}
		if !advanced {
			return false
		}
	}
	return true
}

func (s lineSet) distinctLineCount() int {
	if len(s) == 0 {
		return 0
	}
	sorted := append([]lineRange(nil), s...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].first != sorted[j].first {
			return sorted[i].first < sorted[j].first
		}
		return sorted[i].last < sorted[j].last
	})
	total := 0
	curFirst := sorted[0].first
	curLast := sorted[0].last
	for _, r := range sorted[1:] {
		if r.first <= curLast+1 {
			if r.last > curLast {
				curLast = r.last
			}
			continue
		}
		total += curLast - curFirst + 1
		curFirst, curLast = r.first, r.last
	}
	total += curLast - curFirst + 1
	return total
}

type readCandidate struct {
	priority  int // 0 = missing_name, 1 = missing_boundary
	variant   string
	rootID    string
	viewID    string
	path      string
	revision  string
	firstLine int
	lastLine  int
	unit      repomap.StructuralUnit
	summary   string
	unitKey   turnUnitKey
}

type readParseKey struct {
	rootID   string
	viewID   string
	path     string
	revision string
}

func evaluateReadContext(
	ctx context.Context,
	in EvaluateInput,
	priorDelivered map[turnReadKey]lineSet,
	claimedReads map[turnUnitKey]struct{},
	preparsedOnly bool,
) (readCandidate, bool) {
	if len(in.Observation.Reads) == 0 {
		return readCandidate{}, false
	}
	var best readCandidate
	hasBest := false
	invParsed := make(map[readParseKey][]repomap.StructuralUnit)

	for _, w := range in.Observation.Reads {
		if !preparsedOnly && ctx.Err() != nil {
			return readCandidate{}, false
		}
		cand, ok := evaluateReadWindow(ctx, in, w, priorDelivered, claimedReads, invParsed, preparsedOnly)
		if !ok {
			continue
		}
		if !hasBest || readCandidateLess(cand, best) {
			best = cand
			hasBest = true
		}
	}
	return best, hasBest
}

func evaluateReadWindow(
	ctx context.Context,
	in EvaluateInput,
	w guidance.SourceNavReadWindow,
	priorDelivered map[turnReadKey]lineSet,
	claimedReads map[turnUnitKey]struct{},
	invParsed map[readParseKey][]repomap.StructuralUnit,
	preparsedOnly bool,
) (readCandidate, bool) {
	if w.Clipped || w.FirstLine < 1 || w.LastLine < w.FirstLine {
		return readCandidate{}, false
	}
	lineCount := w.LastLine - w.FirstLine + 1
	if lineCount < 1 || lineCount > MaxReadWindowLines {
		return readCandidate{}, false
	}
	if len(w.SourceBytes) == 0 || len(w.SourceBytes) > MaxRevisionBytes {
		return readCandidate{}, false
	}
	// Preserve exact path identity including whitespace; only normalize separators.
	if w.Path == "" || strings.TrimSpace(w.Revision) == "" {
		return readCandidate{}, false
	}
	rel := filepath.ToSlash(w.Path)

	units, ok := resolveReadWindowUnits(ctx, w, rel, invParsed, preparsedOnly)
	if !ok || len(units) == 0 {
		return readCandidate{}, false
	}

	unit, ok := selectInnermostUnit(units, w.FirstLine, w.LastLine)
	if !ok {
		return readCandidate{}, false
	}

	revKey := turnReadKey{
		sessionID: in.SessionID,
		turnID:    in.TurnID,
		callerID:  in.CallerID,
		rootID:    w.RootID,
		viewID:    w.ViewID,
		path:      rel,
		revision:  w.Revision,
	}
	union := priorDelivered[revKey].withRange(w.FirstLine, w.LastLine)

	// Full unit already covered: never climb to an outer ancestor to manufacture a note.
	if union.coversSpan(unit.FirstLine, unit.LastLine) {
		return readCandidate{}, false
	}

	unitKey := turnUnitKey{
		sessionID: in.SessionID,
		turnID:    in.TurnID,
		callerID:  in.CallerID,
		rootID:    w.RootID,
		viewID:    w.ViewID,
		path:      rel,
		revision:  w.Revision,
		firstLine: unit.FirstLine,
		lastLine:  unit.LastLine,
	}
	if _, already := claimedReads[unitKey]; already {
		return readCandidate{}, false
	}

	missingName := unit.Named && unit.NameLine > 0 && !union.contains(unit.NameLine)
	missingStart := !union.contains(unit.FirstLine)
	missingEnd := !union.contains(unit.LastLine)

	var variant string
	var priority int
	if missingName {
		variant = VariantMissingName
		priority = 0
	} else if missingStart || missingEnd {
		variant = VariantMissingBoundary
		priority = 1
	} else {
		return readCandidate{}, false
	}

	summary := formatReadContextSummary(rel, w.FirstLine, w.LastLine, unit, variant)
	if summary == "" {
		return readCandidate{}, false
	}

	return readCandidate{
		priority:  priority,
		variant:   variant,
		rootID:    w.RootID,
		viewID:    w.ViewID,
		path:      rel,
		revision:  w.Revision,
		firstLine: w.FirstLine,
		lastLine:  w.LastLine,
		unit:      unit,
		summary:   summary,
		unitKey:   unitKey,
	}, true
}

func resolveReadWindowUnits(
	ctx context.Context,
	w guidance.SourceNavReadWindow,
	rel string,
	invParsed map[readParseKey][]repomap.StructuralUnit,
	preparsedOnly bool,
) ([]repomap.StructuralUnit, bool) {
	key := readParseKey{rootID: w.RootID, viewID: w.ViewID, path: rel, revision: w.Revision}
	if units, ok := invParsed[key]; ok {
		return units, true
	}
	if p := w.ParsedUnits; p != nil &&
		p.RootID == w.RootID &&
		p.ViewID == w.ViewID &&
		filepath.ToSlash(p.Path) == rel &&
		p.Revision == w.Revision {
		units := make([]repomap.StructuralUnit, len(p.Units))
		for i, u := range p.Units {
			units[i] = repomap.StructuralUnit{
				Kind:      u.Kind,
				Name:      u.Name,
				NameLine:  u.NameLine,
				FirstLine: u.FirstLine,
				LastLine:  u.LastLine,
				StartByte: u.StartByte,
				EndByte:   u.EndByte,
				Named:     u.Named,
			}
		}
		invParsed[key] = units
		return units, true
	}
	if preparsedOnly || ctx.Err() != nil {
		return nil, false
	}
	out := repomap.TagsFromBytes(ctx, rel, w.SourceBytes)
	if out.Failure != nil || ctx.Err() != nil {
		return nil, false
	}
	invParsed[key] = out.Units
	return out.Units, true
}

func selectInnermostUnit(units []repomap.StructuralUnit, firstLine, lastLine int) (repomap.StructuralUnit, bool) {
	var best repomap.StructuralUnit
	found := false
	for _, u := range units {
		if u.FirstLine <= 0 || u.LastLine < u.FirstLine {
			continue
		}
		if u.FirstLine > firstLine || u.LastLine < lastLine {
			continue
		}
		if !found || structuralUnitBetter(u, best) {
			best = u
			found = true
		}
	}
	return best, found
}

func structuralUnitBetter(a, b repomap.StructuralUnit) bool {
	spanA := a.LastLine - a.FirstLine
	spanB := b.LastLine - b.FirstLine
	if spanA != spanB {
		return spanA < spanB
	}
	if a.Named != b.Named {
		return a.Named
	}
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	if a.FirstLine != b.FirstLine {
		return a.FirstLine < b.FirstLine
	}
	return a.Name < b.Name
}

func readCandidateLess(a, b readCandidate) bool {
	if a.priority != b.priority {
		return a.priority < b.priority
	}
	if a.rootID != b.rootID {
		return a.rootID < b.rootID
	}
	if a.path != b.path {
		return a.path < b.path
	}
	if a.firstLine != b.firstLine {
		return a.firstLine < b.firstLine
	}
	return a.lastLine < b.lastLine
}

func formatReadContextSummary(path string, readFirst, readLast int, unit repomap.StructuralUnit, variant string) string {
	cleanPath := sanitizeDisplay(path)
	cleanKind := sanitizeDisplay(unit.Kind)
	cleanName := sanitizeDisplay(unit.Name)
	if cleanPath == "" || cleanKind == "" {
		return ""
	}
	if variant == VariantMissingName && cleanName != "" {
		full := fmt.Sprintf("Read %s:%d-%d is inside %s %s (lines %d-%d).",
			cleanPath, readFirst, readLast, cleanKind, cleanName, unit.FirstLine, unit.LastLine)
		shortEnd := fmt.Sprintf("Inside %s %s (%s:%d-%d).",
			cleanKind, cleanName, cleanPath, unit.FirstLine, unit.LastLine)
		shortBase := fmt.Sprintf("Inside %s %s (%s:%d).",
			cleanKind, cleanName, cleanPath, unit.NameLine)
		return fitBoundedNote(full, shortEnd, shortBase)
	}
	if unit.Named && cleanName != "" {
		full := fmt.Sprintf("Read %s:%d-%d covers part of %s %s (lines %d-%d).",
			cleanPath, readFirst, readLast, cleanKind, cleanName, unit.FirstLine, unit.LastLine)
		short := fmt.Sprintf("Read %s:%d-%d; %s %s spans %d-%d.",
			cleanPath, readFirst, readLast, cleanKind, cleanName, unit.FirstLine, unit.LastLine)
		minimal := fmt.Sprintf("%s %s spans %d-%d (read %d-%d).",
			cleanKind, cleanName, unit.FirstLine, unit.LastLine, readFirst, readLast)
		return fitBoundedNote(full, short, minimal)
	}
	full := fmt.Sprintf("Read %s:%d-%d covers part of %s at %s:%d-%d.",
		cleanPath, readFirst, readLast, cleanKind, cleanPath, unit.FirstLine, unit.LastLine)
	short := fmt.Sprintf("Read %d-%d of %s (%s:%d-%d).",
		readFirst, readLast, cleanKind, cleanPath, unit.FirstLine, unit.LastLine)
	minimal := fmt.Sprintf("%s spans %d-%d (read %d-%d).",
		cleanKind, unit.FirstLine, unit.LastLine, readFirst, readLast)
	return fitBoundedNote(full, short, minimal)
}
