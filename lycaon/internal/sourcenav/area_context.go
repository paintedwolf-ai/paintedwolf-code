package sourcenav

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
)

type areaCandidate struct {
	key               sessionAreaKey
	observedLines     int
	directFiles       int
	directDirs        int
	sampleNames       []string
	nearestGuides     []string
	language          string
	declaredCallables []string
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
		if ar.Generated || ar.ObservedLines <= 0 || ar.Dir == "" {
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
			entry = &areaCandidate{
				key:               k,
				directFiles:       ar.DirectFiles,
				directDirs:        ar.DirectDirs,
				sampleNames:       ar.SampleNames,
				nearestGuides:     ar.NearestGuides,
				language:          ar.Language,
				declaredCallables: ar.DeclaredCallables,
			}
			agg[k] = entry
		}
		entry.observedLines += ar.ObservedLines
	}

	var best *areaCandidate
	for _, cand := range agg {
		if cand.directFiles <= 0 && cand.directDirs <= 0 && len(cand.nearestGuides) == 0 && len(cand.declaredCallables) == 0 {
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
				Manifest:       manifest,
				Language:       best.language,
				TargetNames:    best.declaredCallables,
				Role:           navcapture.ReachRoleCall,
				ExcludeRootID:  best.key.rootID,
				ExcludeSubtree: best.key.dir,
				MaxParseFiles:  defaultForegroundMaxParseFiles,
				AllowPrefilter: true,
				Analyzer:       repomapCaptureAnalyzer,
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
			Policy:        PolicyAreaContext,
			AreaDir:       best.key.dir,
			TargetNames:   best.declaredCallables,
			Result:        reachRes,
			DirectFiles:   best.directFiles,
			DirectDirs:    best.directDirs,
			SampleNames:   best.sampleNames,
			NearestGuides: best.nearestGuides,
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
	base := fmt.Sprintf("Area %s: %d %s, %d %s",
		dir, cand.directFiles, pluralWord(cand.directFiles, "file", "files"),
		cand.directDirs, pluralWord(cand.directDirs, "subdir", "subdirs"))

	guidePart := ""
	if len(cand.nearestGuides) > 0 {
		clean := make([]string, 0, len(cand.nearestGuides))
		for _, g := range cand.nearestGuides {
			if s := sanitizeDisplay(g); s != "" {
				clean = append(clean, s)
			}
		}
		if len(clean) > 0 {
			guidePart = "; guides: " + strings.Join(clean, ", ")
		}
	}

	reachPart := ""
	if hasReach {
		if !reach.Coverage.Complete && reach.DistinctSites == 0 {
			reachPart = "; external calls: indexing"
		} else if reach.DistinctSites > 0 {
			scope := "complete"
			if !reach.Coverage.Complete {
				scope = "partial"
			}
			reachPart = fmt.Sprintf("; %d external call %s (%s)",
				reach.DistinctFiles, pluralWord(reach.DistinctFiles, "file", "files"), scope)
		}
	}
	ptrPart := ""
	if pointer != "" {
		ptrPart = " (" + pointer + ")"
	}

	full := base + guidePart + reachPart + ptrPart + "."
	noGuides := base + reachPart + ptrPart + "."
	minimal := base + ptrPart + "."
	return fitBoundedNote(full, noGuides, minimal)
}
