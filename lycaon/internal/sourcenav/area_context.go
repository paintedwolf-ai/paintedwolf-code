package sourcenav

import (
	"context"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/optionalwork"
)

type areaFileKey struct {
	path     string
	revision string
}

type areaCandidate struct {
	key           claim
	observedLines int
	unrangedLines int
	fileSpans     map[areaFileKey]lineSet
	list          func(context.Context) guidance.SourceNavDirectory
	directory     guidance.SourceNavDirectory
}

func (c *areaCandidate) addObservation(ar guidance.SourceNavAreaRead) {
	if ar.FirstLine > 0 && ar.LastLine >= ar.FirstLine && ar.Path != "" {
		if c.fileSpans == nil {
			c.fileSpans = make(map[areaFileKey]lineSet)
		}
		fk := areaFileKey{path: filepath.ToSlash(ar.Path), revision: ar.Revision}
		c.fileSpans[fk] = c.fileSpans[fk].withRange(ar.FirstLine, ar.LastLine)
	} else {
		c.unrangedLines += ar.ObservedLines
	}
	if c.list == nil {
		c.list = ar.Directory
	}
}

func (c *areaCandidate) finalizeObservedLines() {
	total := c.unrangedLines
	for _, spans := range c.fileSpans {
		total += spans.distinctLineCount()
	}
	c.observedLines = total
}

func evaluateAreaContext(
	ctx context.Context,
	in EvaluateInput,
	available int,
	claimed map[claim]struct{},
) (Note, claim, bool) {
	if !in.EnabledPolicies[PolicyAreaContext] || len(in.Observation.AreaReads) == 0 {
		return Note{}, claim{}, false
	}

	agg := make(map[claim]*areaCandidate, len(in.Observation.AreaReads))
	for _, ar := range in.Observation.AreaReads {
		if ar.Generated || (ar.ObservedLines <= 0 && (ar.FirstLine <= 0 || ar.LastLine < ar.FirstLine)) || ar.Dir == "" {
			continue
		}
		dir := strings.TrimSuffix(filepath.ToSlash(ar.Dir), "/")
		if dir == "" {
			continue
		}
		k := claim{
			policy:    PolicyAreaContext,
			sessionID: in.SessionID,
			rootID:    ar.RootID,
			viewID:    ar.ViewID,
			path:      dir,
		}
		if _, seen := claimed[k]; seen {
			continue
		}
		entry := agg[k]
		if entry == nil {
			entry = &areaCandidate{key: k}
			agg[k] = entry
		}
		entry.addObservation(ar)
	}

	ranked := make([]*areaCandidate, 0, len(agg))
	for _, cand := range agg {
		cand.finalizeObservedLines()
		if cand.observedLines > 0 {
			ranked = append(ranked, cand)
		}
	}
	sort.Slice(ranked, func(i, j int) bool { return areaCandidateBetter(ranked[i], ranked[j]) })
	var best *areaCandidate
	for _, cand := range ranked {
		if cand.list != nil {
			cand.directory, _ = optionalwork.Do(ctx, "source_nav.directory", func() guidance.SourceNavDirectory { return cand.list(ctx) })
		}
		if ctx.Err() != nil {
			return Note{}, claim{}, false
		}
		if cand.directory.Known || len(cand.directory.NearestGuides) > 0 {
			best = cand
			break
		}
	}
	if best == nil {
		return Note{}, claim{}, false
	}

	summary := formatAreaContextSummary(ctx, best, available)
	if summary == "" {
		return Note{}, claim{}, false
	}
	return Note{Policy: PolicyAreaContext, Variant: VariantAreaContext, Summary: summary, Path: best.key.path}, best.key, true
}

func areaCandidateBetter(a, b *areaCandidate) bool {
	if a.observedLines != b.observedLines {
		return a.observedLines > b.observedLines
	}
	if a.key.rootID != b.key.rootID {
		return a.key.rootID < b.key.rootID
	}
	return a.key.path < b.key.path
}

func formatAreaContextSummary(ctx context.Context, cand *areaCandidate, available int) string {
	dir := sanitizeDisplay(cand.key.path)
	if dir == "" {
		return ""
	}
	var guides []string
	for _, g := range cand.directory.NearestGuides {
		if clean := sanitizeDisplay(g); clean != "" {
			guides = append(guides, clean)
		}
	}
	var layouts []map[string]any
	if len(guides) > 0 {
		layouts = append(layouts, map[string]any{"counts": cand.directory.Known, "guides": strings.Join(guides, ", ")})
	}
	if cand.directory.Known {
		layouts = append(layouts, map[string]any{"counts": true})
	}
	return fitSummary(ctx, PolicyAreaContext, "source-nav/area", map[string]any{
		"options":   layouts,
		"dir":       dir,
		"truncated": cand.directory.Truncated,
		"files":     cand.directory.Files,
		"dirs":      cand.directory.Dirs,
	}, available)
}
