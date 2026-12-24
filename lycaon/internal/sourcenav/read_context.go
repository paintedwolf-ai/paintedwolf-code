package sourcenav

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/optionalwork"
	"github.com/lycaon/lycaon/internal/repomap"
)

type lineRange struct {
	first int
	last  int
}

type lineSet []lineRange

// withRange returns the set with [first, last] added. Ranges stay sorted and
// apart, so a set grows with the gaps between reads and not with their number.
func (s lineSet) withRange(first, last int) lineSet {
	if first <= 0 || last < first {
		return s
	}
	out := make(lineSet, 0, len(s)+1)
	added := lineRange{first: first, last: last}
	i := 0
	for ; i < len(s) && s[i].last < added.first-1; i++ {
		out = append(out, s[i])
	}
	for ; i < len(s) && s[i].first <= added.last+1; i++ {
		added.first = min(added.first, s[i].first)
		added.last = max(added.last, s[i].last)
	}
	return append(append(out, added), s[i:]...)
}

func (s lineSet) contains(line int) bool { return s.coversSpan(line, line) }

func (s lineSet) coversSpan(first, last int) bool {
	if first <= 0 || last < first {
		return false
	}
	for _, r := range s {
		if r.first <= first && r.last >= last {
			return true
		}
	}
	return false
}

func (s lineSet) distinctLineCount() int {
	total := 0
	for _, r := range s {
		total += r.last - r.first + 1
	}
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
	claim     claim
}

type readParseKey struct {
	rootID   string
	viewID   string
	path     string
	revision string
}

type readParseCacheEntry struct {
	units     []repomap.StructuralUnit
	truncated bool
}

func evaluateReadContext(
	ctx context.Context,
	in EvaluateInput,
	available int,
	priorDelivered map[turnReadKey]lineSet,
	claimed map[claim]struct{},
) (Note, claim, bool) {
	if !in.EnabledPolicies[PolicyReadContext] || len(in.Observation.Reads) == 0 {
		return Note{}, claim{}, false
	}
	var best readCandidate
	hasBest := false
	invParsed := make(map[readParseKey]readParseCacheEntry)

	for _, w := range in.Observation.Reads {
		if ctx.Err() != nil {
			return Note{}, claim{}, false
		}
		cand, ok := evaluateReadWindow(ctx, in, w, available, priorDelivered, claimed, invParsed)
		if !ok {
			continue
		}
		if !hasBest || readCandidateLess(cand, best) {
			best = cand
			hasBest = true
		}
	}
	return Note{Policy: PolicyReadContext, Variant: best.variant, Summary: best.summary, Path: best.path}, best.claim, hasBest
}

func evaluateReadWindow(
	ctx context.Context,
	in EvaluateInput,
	w guidance.SourceNavReadWindow,
	available int,
	priorDelivered map[turnReadKey]lineSet,
	claimed map[claim]struct{},
	invParsed map[readParseKey]readParseCacheEntry,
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

	units, truncated, ok := resolveReadWindowUnits(ctx, w, rel, invParsed)
	if !ok || truncated || len(units) == 0 {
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

	about := claim{
		policy:    PolicyReadContext,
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
	if _, already := claimed[about]; already {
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

	summary := formatReadContextSummary(ctx, rel, w.FirstLine, w.LastLine, unit, variant, available)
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
		claim:     about,
	}, true
}

func resolveReadWindowUnits(
	ctx context.Context,
	w guidance.SourceNavReadWindow,
	rel string,
	invParsed map[readParseKey]readParseCacheEntry,
) ([]repomap.StructuralUnit, bool, bool) {
	key := readParseKey{rootID: w.RootID, viewID: w.ViewID, path: rel, revision: w.Revision}
	if cached, ok := invParsed[key]; ok {
		return cached.units, cached.truncated, true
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
		invParsed[key] = readParseCacheEntry{units: units, truncated: p.UnitsTruncated}
		return units, p.UnitsTruncated, true
	}
	out, ran := optionalwork.Do(ctx, "source_nav.read_parse", func() repomap.FileTagOutcome {
		return repomap.TagsFromBytes(ctx, rel, w.SourceBytes)
	})
	if !ran || out.Failure != nil {
		return nil, false, false
	}
	invParsed[key] = readParseCacheEntry{units: out.Units, truncated: out.UnitsTruncated}
	return out.Units, out.UnitsTruncated, true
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

func formatReadContextSummary(ctx context.Context, path string, readFirst, readLast int, unit repomap.StructuralUnit, variant string, available int) string {
	cleanPath := sanitizeDisplay(path)
	cleanKind := sanitizeDisplay(unit.Kind)
	cleanName := sanitizeDisplay(unit.Name)
	if cleanPath == "" || cleanKind == "" {
		return ""
	}
	return fitSummary(ctx, PolicyReadContext, "source-nav/read", map[string]any{
		"path": cleanPath, "kind": cleanKind, "name": cleanName,
		"missing_name": variant == VariantMissingName && cleanName != "",
		"named":        unit.Named && cleanName != "",
		"read_first":   readFirst, "read_last": readLast,
		"first": unit.FirstLine, "last": unit.LastLine, "name_line": unit.NameLine,
	}, available)
}
