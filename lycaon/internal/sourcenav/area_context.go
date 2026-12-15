package sourcenav

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
)

type areaFileKey struct {
	path     string
	revision string
}

type areaCandidate struct {
	key               sessionAreaKey
	observedLines     int
	unrangedLines     int
	fileSpans         map[areaFileKey]lineSet
	directFiles       int
	directDirs        int
	countsKnown       bool
	countsTruncated   bool
	sampleNames       []string
	seenSamples       map[string]struct{}
	nearestGuides     []string
	seenGuides        map[string]struct{}
	language          string
	declaredCallables []string
	seenCallables     map[string]struct{}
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
	if ar.DirectFiles > c.directFiles {
		c.directFiles = ar.DirectFiles
	}
	if ar.DirectDirs > c.directDirs {
		c.directDirs = ar.DirectDirs
	}
	if ar.CountsKnown || ar.DirectFiles > 0 || ar.DirectDirs > 0 || ar.CountsTruncated {
		c.countsKnown = true
	}
	c.countsTruncated = c.countsTruncated || ar.CountsTruncated
	for _, s := range ar.SampleNames {
		if s == "" || len(c.sampleNames) >= 6 {
			continue
		}
		if c.seenSamples == nil {
			c.seenSamples = make(map[string]struct{})
		}
		if _, dup := c.seenSamples[s]; !dup {
			c.seenSamples[s] = struct{}{}
			c.sampleNames = append(c.sampleNames, s)
		}
	}
	for _, g := range ar.NearestGuides {
		if g == "" || len(c.nearestGuides) >= 2 {
			continue
		}
		if c.seenGuides == nil {
			c.seenGuides = make(map[string]struct{})
		}
		if _, dup := c.seenGuides[g]; !dup {
			c.seenGuides[g] = struct{}{}
			c.nearestGuides = append(c.nearestGuides, g)
		}
	}
	lang := strings.ToLower(strings.TrimSpace(ar.Language))
	if lang != "" && (c.language == "" || (!filekind.IsCallableLanguage(c.language) && filekind.IsCallableLanguage(lang))) {
		c.language = lang
	}
	if len(ar.DeclaredCallables) > 0 && (lang == "" || strings.EqualFold(lang, c.language)) {
		if c.seenCallables == nil {
			c.seenCallables = make(map[string]struct{})
		}
		for _, name := range ar.DeclaredCallables {
			norm := filekind.NormalizeIdentifier(c.language, name)
			if norm == "" {
				continue
			}
			if _, dup := c.seenCallables[norm]; !dup {
				c.seenCallables[norm] = struct{}{}
				c.declaredCallables = append(c.declaredCallables, name)
			}
		}
	}
}

// declarationCounts counts each delivered file once regardless of overlapping
// windows. Reuse the authorized parse for multiple declarations in one file.
// The candidate already restricts the reads to one root, view and directory.
func (c *areaCandidate) declarationCounts(obs *guidance.SourceNavObservation) map[string]int {
	counts := make(map[string]int, len(c.seenCallables))
	seen := make(map[string]bool)
	for i := len(obs.AreaReads) - 1; i >= 0; i-- {
		ar := obs.AreaReads[i]
		if ar.Generated || ar.RootID != c.key.rootID || ar.ViewID != c.key.viewID || strings.TrimSuffix(filepath.ToSlash(ar.Dir), "/") != c.key.dir || !strings.EqualFold(ar.Language, c.language) || seen[ar.Path] {
			continue
		}
		if ar.ObservedLines <= 0 && (ar.FirstLine <= 0 || ar.LastLine < ar.FirstLine) {
			continue
		}
		seen[ar.Path] = true
		_, parsed, _ := obs.LookupReadCache(ar.RootID, ar.ViewID, ar.Path, ar.Revision)
		if parsed != nil && parsed.DeclarationCounts != nil {
			for name, n := range parsed.DeclarationCounts {
				if _, wanted := c.seenCallables[name]; wanted {
					counts[name] += n
				}
			}
			continue
		}
		for _, name := range ar.DeclaredCallables {
			counts[filekind.NormalizeIdentifier(c.language, name)]++
		}
	}
	return counts
}

func (c *areaCandidate) finalizeObservedLines() {
	total := c.unrangedLines
	for _, spans := range c.fileSpans {
		total += spans.distinctLineCount()
	}
	c.observedLines = total
}

func evaluateAreaContext(
	parentCtx context.Context,
	evalCtx context.Context,
	in EvaluateInput,
	claimedAreas map[sessionAreaKey]struct{},
	captures *navcapture.CaptureIndex,
	manifests ManifestProvider,
	publisher ReachPublisher,
	startBg func(navcapture.ReachRequest),
) (Note, sessionAreaKey, bool) {
	if len(in.Observation.AreaReads) == 0 {
		return Note{}, sessionAreaKey{}, false
	}

	agg := make(map[sessionAreaKey]*areaCandidate, len(in.Observation.AreaReads))
	for _, ar := range in.Observation.AreaReads {
		if ar.Generated || (ar.ObservedLines <= 0 && (ar.FirstLine <= 0 || ar.LastLine < ar.FirstLine)) || ar.Dir == "" {
			continue
		}
		dir := strings.TrimSuffix(filepath.ToSlash(ar.Dir), "/")
		if dir == "" {
			continue
		}
		k := sessionAreaKey{
			sessionID: in.SessionID,
			rootID:    ar.RootID,
			viewID:    ar.ViewID,
			dir:       dir,
		}
		if _, seen := claimedAreas[k]; seen {
			continue
		}
		entry := agg[k]
		if entry == nil {
			entry = &areaCandidate{key: k}
			agg[k] = entry
		}
		entry.addObservation(ar)
	}

	var best *areaCandidate
	for _, cand := range agg {
		cand.finalizeObservedLines()
		if cand.observedLines <= 0 {
			continue
		}
		if !cand.countsKnown && len(cand.nearestGuides) == 0 && len(cand.declaredCallables) == 0 {
			continue // suppress empty guidance
		}
		if best == nil || areaCandidateBetter(cand, best) {
			best = cand
		}
	}
	if best == nil {
		return Note{}, sessionAreaKey{}, false
	}

	var reachRes navcapture.ReachResult
	var hasReach bool
	if evalCtx.Err() != nil || parentCtx.Err() != nil {
		return Note{}, sessionAreaKey{}, false
	}
	if captures != nil && manifests != nil && len(best.declaredCallables) > 0 && filekind.IsCallableLanguage(best.language) {
		if manifest, ok := manifests.SnapshotManifest(evalCtx, best.key.rootID, best.key.viewID); ok && evalCtx.Err() == nil {
			req := navcapture.ReachRequest{
				Manifest:             manifest,
				Language:             best.language,
				TargetNames:          best.declaredCallables,
				Role:                 navcapture.ReachRoleCall,
				ExcludeRootID:        best.key.rootID,
				ExcludeSubtree:       best.key.dir,
				ExcludedDeclarations: best.declarationCounts(&in.Observation),
				MaxParseFiles:        defaultForegroundMaxParseFiles,
				AllowPrefilter:       true,
				Analyzer:             repomapCaptureAnalyzer,
			}
			reachRes = captures.LookupReach(evalCtx, req)
			hasReach = true
			if !reachRes.Coverage.Complete && !reachRes.Coverage.NonCallableGrammar && len(manifest.Files) > 0 && parentCtx.Err() == nil && startBg != nil {
				startBg(req)
			}
		} else if evalCtx.Err() != nil {
			return Note{}, sessionAreaKey{}, false
		}
	}
	if parentCtx.Err() != nil {
		return Note{}, sessionAreaKey{}, false
	}

	var pointer string
	if publisher != nil && hasReach && evalCtx.Err() == nil {
		body := FormatReachList(ReachListInput{
			Policy:          PolicyAreaContext,
			AreaDir:         best.key.dir,
			TargetNames:     best.declaredCallables,
			Result:          reachRes,
			DirectFiles:     best.directFiles,
			DirectDirs:      best.directDirs,
			CountsKnown:     best.countsKnown,
			CountsTruncated: best.countsTruncated,
			SampleNames:     best.sampleNames,
			NearestGuides:   best.nearestGuides,
		})
		if ptr, published := publisher.PublishReach(evalCtx, ReachPublishRequest{
			SessionID:        in.SessionID,
			ProjectID:        in.ProjectID,
			SessionOutputDir: in.SessionOutputDir,
			Policy:           PolicyAreaContext,
			ScopeID:          reachRes.ScopeID,
			ViewID:           reachRes.ViewID,
			Generation:       reachRes.Generation,
			Body:             body,
		}); published && evalCtx.Err() == nil {
			pointer = sanitizeDisplay(ptr)
		}
	}
	if parentCtx.Err() != nil {
		return Note{}, sessionAreaKey{}, false
	}

	summary := formatAreaContextSummary(best, reachRes, hasReach, pointer)
	if summary == "" {
		return Note{}, sessionAreaKey{}, false
	}
	return Note{
		Policy:           PolicyAreaContext,
		Variant:          VariantAreaContext,
		Summary:          summary,
		Pointer:          pointer,
		Path:             best.key.dir,
		DedupKey:         fmt.Sprintf("%s|%s|%s", best.key.rootID, best.key.viewID, best.key.dir),
		DistinctFiles:    reachRes.DistinctFiles,
		DistinctSites:    reachRes.DistinctSites,
		CoverageComplete: reachRes.Coverage.Complete,
		Ambiguous:        reachRes.Ambiguity.Ambiguous,
	}, best.key, true
}

func areaCandidateBetter(a, b *areaCandidate) bool {
	if a.observedLines != b.observedLines {
		return a.observedLines > b.observedLines
	}
	if a.key.rootID != b.key.rootID {
		return a.key.rootID < b.key.rootID
	}
	return a.key.dir < b.key.dir
}

func formatAreaContextSummary(cand *areaCandidate, reach navcapture.ReachResult, hasReach bool, pointer string) string {
	dir := sanitizeDisplay(cand.key.dir)
	if dir == "" {
		return ""
	}
	guideText := ""
	if len(cand.nearestGuides) > 0 {
		clean := make([]string, 0, len(cand.nearestGuides))
		for _, g := range cand.nearestGuides {
			if s := sanitizeDisplay(g); s != "" {
				clean = append(clean, s)
			}
		}
		if len(clean) > 0 {
			guideText = "guides: " + strings.Join(clean, ", ")
		}
	}

	reachText := ""
	if hasReach {
		if !reach.Coverage.Complete && reach.DistinctSites == 0 {
			reachText = "external calls: indexing"
		} else if reach.DistinctSites > 0 {
			scope := "complete"
			if !reach.Coverage.Complete {
				scope = "partial"
			}
			if reach.Ambiguity.Ambiguous {
				scope += ", same-name calls across possible declarations"
			}
			reachText = fmt.Sprintf("%d external call %s (%s)",
				reach.DistinctFiles, pluralWord(reach.DistinctFiles, "file", "files"), scope)
		}
	}
	ptrPart := ""
	if pointer != "" {
		ptrPart = " (" + pointer + ")"
	}

	if !cand.countsKnown {
		if guideText == "" && reachText == "" && ptrPart == "" {
			return ""
		}
		var parts []string
		if guideText != "" {
			parts = append(parts, guideText)
		}
		if reachText != "" {
			parts = append(parts, reachText)
		}
		prefix := fmt.Sprintf("Area %s", dir)
		if len(parts) > 0 {
			full := prefix + ": " + strings.Join(parts, "; ") + ptrPart + "."
			noGuides := prefix
			if reachText != "" {
				noGuides += ": " + reachText
			}
			noGuides += ptrPart + "."
			return fitBoundedNote(full, noGuides)
		}
		return fitBoundedNote(prefix + ptrPart + ".")
	}

	var base string
	if cand.countsTruncated {
		base = fmt.Sprintf("Area %s: %d+ %s, %d+ %s",
			dir, cand.directFiles, pluralWord(cand.directFiles, "file", "files"),
			cand.directDirs, pluralWord(cand.directDirs, "subdir", "subdirs"))
	} else {
		base = fmt.Sprintf("Area %s: %d %s, %d %s",
			dir, cand.directFiles, pluralWord(cand.directFiles, "file", "files"),
			cand.directDirs, pluralWord(cand.directDirs, "subdir", "subdirs"))
	}
	guidePart := ""
	if guideText != "" {
		guidePart = "; " + guideText
	}
	reachPart := ""
	if reachText != "" {
		reachPart = "; " + reachText
	}

	full := base + guidePart + reachPart + ptrPart + "."
	noGuides := base + reachPart + ptrPart + "."
	minimal := base + ptrPart + "."
	return fitBoundedNote(full, noGuides, minimal)
}
