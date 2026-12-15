package sourcenav

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
)

type writeCandidate struct {
	rank                  int // 0=removed, 1=signature_changed, 2=body_changed, 3=created
	rootID                string
	viewID                string
	path                  string
	lang                  string
	earliestLine          int
	changes               []repomap.CallableChange
	changedNames          []string
	remainingDeclarations map[string]int
	primaryChange         repomap.CallableChange
}

type collapsedWrite struct {
	write         guidance.SourceNavCommittedWrite
	discontinuous bool
}

func evaluateWriteCalls(
	parentCtx context.Context,
	evalCtx context.Context,
	in EvaluateInput,
	captures *navcapture.CaptureIndex,
	manifests ManifestProvider,
	publisher ReachPublisher,
	startBg func(navcapture.ReachRequest),
) (Note, bool) {
	collapsed := collapseCommittedWrites(in.Observation.Writes)
	if len(collapsed) == 0 {
		return Note{}, false
	}

	var best writeCandidate
	hasBest := false

	for _, entry := range collapsed {
		if evalCtx.Err() != nil {
			return Note{}, false
		}
		if entry.discontinuous {
			continue
		}
		cand, ok := analyzeCommittedWrite(evalCtx, entry.write)
		if !ok {
			continue
		}
		if !hasBest || writeCandidateLess(cand, best) {
			best = cand
			hasBest = true
		}
	}
	if !hasBest {
		return Note{}, false
	}

	return buildWriteCallsNote(parentCtx, evalCtx, in, best, len(collapsed) > 1, captures, manifests, publisher, startBg)
}

func collapseCommittedWrites(writes []guidance.SourceNavCommittedWrite) []collapsedWrite {
	if len(writes) == 0 {
		return nil
	}
	type key struct {
		rootID string
		viewID string
		path   string
	}
	idxByKey := make(map[key]int, len(writes))
	out := make([]collapsedWrite, 0, len(writes))
	for _, w := range writes {
		// Preserve exact path identity including whitespace; only normalize separators.
		if w.Path == "" {
			continue
		}
		rel := filepath.ToSlash(w.Path)
		w.Path = rel
		k := key{rootID: w.RootID, viewID: w.ViewID, path: rel}
		if idx, exists := idxByKey[k]; exists {
			prev := &out[idx]
			// Repeated writes to one path collapse only when revision continuity holds.
			if prev.discontinuous || prev.write.AfterRevision == "" || w.BeforeRevision == "" ||
				prev.write.AfterRevision != w.BeforeRevision {
				prev.discontinuous = true
				continue
			}
			prev.write.AfterRevision = w.AfterRevision
			prev.write.AfterAbsent = w.AfterAbsent
			prev.write.AfterBytes = w.AfterBytes
			continue
		}
		idxByKey[k] = len(out)
		out = append(out, collapsedWrite{write: w})
	}
	return out
}

func analyzeCommittedWrite(ctx context.Context, w guidance.SourceNavCommittedWrite) (writeCandidate, bool) {
	if w.AfterRevision == "" && !w.AfterAbsent {
		return writeCandidate{}, false
	}
	// Distinguish missing bytes (nil slice with Absent=false) from authorized empty
	// files (non-nil empty slice) and pinned absent revisions (Absent=true).
	if !w.BeforeAbsent && w.BeforeBytes == nil {
		return writeCandidate{}, false
	}
	if !w.AfterAbsent && w.AfterBytes == nil {
		return writeCandidate{}, false
	}
	if len(w.BeforeBytes) > MaxRevisionBytes || len(w.AfterBytes) > MaxRevisionBytes {
		return writeCandidate{}, false
	}
	grammar := filekind.GrammarForPath(w.Path)
	if grammar == nil || !filekind.IsCallableLanguage(grammar.Name) {
		return writeCandidate{}, false
	}
	lang := strings.ToLower(strings.TrimSpace(grammar.Name))

	var beforeCallables []repomap.CallableFact
	if !w.BeforeAbsent && len(w.BeforeBytes) > 0 {
		beforeOut := repomap.TagsFromBytes(ctx, w.Path, w.BeforeBytes)
		if beforeOut.Failure != nil {
			return writeCandidate{}, false
		}
		beforeCallables = beforeOut.Callables
	}

	var afterCallables []repomap.CallableFact
	var afterDefinitions []repomap.DefinitionSpan
	if !w.AfterAbsent && len(w.AfterBytes) > 0 {
		afterOut := repomap.TagsFromBytes(ctx, w.Path, w.AfterBytes)
		if afterOut.Failure != nil {
			return writeCandidate{}, false
		}
		afterCallables = afterOut.Callables
		afterDefinitions = afterOut.Definitions
	}

	changes := repomap.DiffCallables(lang, beforeCallables, afterCallables)
	if len(changes) == 0 {
		return writeCandidate{}, false
	}

	seen := make(map[string]struct{}, len(changes))
	names := make([]string, 0, len(changes))
	earliest := 0
	for _, ch := range changes {
		norm := filekind.NormalizeIdentifier(lang, ch.Name)
		if norm != "" {
			if _, dup := seen[norm]; !dup {
				seen[norm] = struct{}{}
				names = append(names, ch.Name)
			}
		}
		line := changeAnchorLine(ch)
		if line > 0 && (earliest == 0 || line < earliest) {
			earliest = line
		}
	}
	if len(names) == 0 {
		return writeCandidate{}, false
	}

	// Count only the committed revision. A removed or renamed declaration
	// contributes no stale ambiguity even when the manifest still has old bytes.
	remaining := make(map[string]int, len(names))
	for _, def := range afterDefinitions {
		norm := filekind.NormalizeIdentifier(lang, def.Name)
		if _, wanted := seen[norm]; wanted {
			remaining[norm]++
		}
	}
	return writeCandidate{
		remainingDeclarations: remaining,
		rank:                  changeKindRank(changes[0].Kind),
		rootID:                w.RootID,
		viewID:                w.ViewID,
		path:                  w.Path,
		lang:                  lang,
		earliestLine:          earliest,
		changes:               changes,
		changedNames:          names,
		primaryChange:         changes[0],
	}, true
}

func changeKindRank(k repomap.CallableChangeKind) int {
	switch k {
	case repomap.CallableRemoved:
		return 0
	case repomap.CallableSignatureChanged:
		return 1
	case repomap.CallableBodyChanged:
		return 2
	case repomap.CallableCreated:
		return 3
	default:
		return 4
	}
}

func changeAnchorLine(ch repomap.CallableChange) int {
	if ch.After != nil && ch.After.FirstLine > 0 {
		return ch.After.FirstLine
	}
	if ch.Before != nil && ch.Before.FirstLine > 0 {
		return ch.Before.FirstLine
	}
	return 0
}

func writeCandidateLess(a, b writeCandidate) bool {
	if a.rank != b.rank {
		return a.rank < b.rank
	}
	if a.rootID != b.rootID {
		return a.rootID < b.rootID
	}
	if a.path != b.path {
		return a.path < b.path
	}
	return a.earliestLine < b.earliestLine
}

func buildWriteCallsNote(
	parentCtx context.Context,
	evalCtx context.Context,
	in EvaluateInput,
	cand writeCandidate,
	multiFile bool,
	captures *navcapture.CaptureIndex,
	manifests ManifestProvider,
	publisher ReachPublisher,
	startBg func(navcapture.ReachRequest),
) (Note, bool) {
	if evalCtx.Err() != nil || parentCtx.Err() != nil {
		return Note{}, false
	}
	if captures == nil || manifests == nil {
		return Note{}, false
	}
	manifest, ok := manifests.SnapshotManifest(evalCtx, cand.rootID, cand.viewID)
	if !ok || evalCtx.Err() != nil {
		return Note{}, false
	}
	req := navcapture.ReachRequest{
		Manifest:             manifest,
		Language:             cand.lang,
		TargetNames:          cand.changedNames,
		Role:                 navcapture.ReachRoleCall,
		ExcludeRootID:        cand.rootID,
		ExcludePath:          cand.path,
		ExcludedDeclarations: cand.remainingDeclarations,
		MaxParseFiles:        defaultForegroundMaxParseFiles,
		AllowPrefilter:       true,
		Analyzer:             repomapCaptureAnalyzer,
	}
	res := captures.LookupReach(evalCtx, req)
	if parentCtx.Err() != nil {
		return Note{}, false
	}
	if !res.Coverage.Complete && !res.Coverage.NonCallableGrammar && len(manifest.Files) > 0 && startBg != nil {
		startBg(req)
	}
	if res.Coverage.Complete && res.DistinctSites == 0 {
		return Note{}, false
	}

	var pointer string
	if publisher != nil && evalCtx.Err() == nil {
		body := FormatReachList(ReachListInput{
			Policy:      PolicyWriteCalls,
			TargetPath:  cand.path,
			TargetNames: cand.changedNames,
			Result:      res,
		})
		if ptr, published := publisher.PublishReach(evalCtx, ReachPublishRequest{
			SessionID:        in.SessionID,
			ProjectID:        in.ProjectID,
			SessionOutputDir: in.SessionOutputDir,
			Policy:           PolicyWriteCalls,
			ScopeID:          res.ScopeID,
			ViewID:           res.ViewID,
			Generation:       res.Generation,
			Body:             body,
		}); published && evalCtx.Err() == nil {
			pointer = sanitizeDisplay(ptr)
		}
	}
	if parentCtx.Err() != nil {
		return Note{}, false
	}

	summary := formatWriteCallsSummary(cand, multiFile, res, pointer)
	if summary == "" {
		return Note{}, false
	}
	return Note{
		Policy:           PolicyWriteCalls,
		Variant:          VariantWriteCalls,
		Summary:          summary,
		Pointer:          pointer,
		Path:             cand.path,
		DedupKey:         fmt.Sprintf("%s|%s|%s|%s", cand.rootID, cand.viewID, cand.path, strings.Join(cand.changedNames, ",")),
		DistinctFiles:    res.DistinctFiles,
		DistinctSites:    res.DistinctSites,
		CoverageComplete: res.Coverage.Complete,
		Ambiguous:        res.Ambiguity.Ambiguous,
	}, true
}

func formatWriteCallsSummary(cand writeCandidate, multiFile bool, res navcapture.ReachResult, pointer string) string {
	cleanName := sanitizeDisplay(cand.primaryChange.Name)
	cleanPath := sanitizeDisplay(cand.path)
	if cleanName == "" || cleanPath == "" {
		return ""
	}

	label := cleanName
	if len(cand.changedNames) > 1 {
		label = fmt.Sprintf("%s (+%d)", cleanName, len(cand.changedNames)-1)
	}
	fileSuffix := ""
	if multiFile {
		fileSuffix = " in " + cleanPath
	}

	if !res.Coverage.Complete && res.DistinctSites == 0 {
		ptrPart := ""
		if pointer != "" {
			ptrPart = " -> " + pointer
		}
		full := fmt.Sprintf("Calls named %s%s: indexing (partial)%s.", label, fileSuffix, ptrPart)
		short := fmt.Sprintf("Calls named %s: indexing%s.", cleanName, ptrPart)
		return fitBoundedNote(full, short)
	}

	scope := "complete"
	if !res.Coverage.Complete {
		scope = "partial"
	}
	ptrPart := ""
	if pointer != "" {
		ptrPart = " (" + pointer + ")"
	}

	siteWord := pluralWord(res.DistinctSites, "site", "sites")
	fileWord := pluralWord(res.DistinctFiles, "file", "files")

	if res.Ambiguity.Ambiguous {
		// Same-name ambiguity rule: suppress inline example paths and label explicitly.
		full := fmt.Sprintf("Same-name calls named %s%s: %d %s in %d %s (%s, multiple declarations)%s.",
			label, fileSuffix, res.DistinctSites, siteWord, res.DistinctFiles, fileWord, scope, ptrPart)
		short := fmt.Sprintf("Same-name calls %s: %d %s/%d %s (%s)%s.",
			cleanName, res.DistinctSites, siteWord, res.DistinctFiles, fileWord, scope, ptrPart)
		return fitBoundedNote(full, short)
	}

	examplePart := ""
	// Only a completed selection establishes the visible collision count.
	// Keep an example subordinate to the published list.
	if res.Coverage.Complete && pointer != "" && len(res.Rows) > 0 {
		row := res.Rows[0]
		examplePart = fmt.Sprintf(" e.g. %s:%d", sanitizeDisplay(row.Path), row.Line)
	}
	withExample := fmt.Sprintf("Calls named %s%s: %d %s in %d %s (%s)%s%s.",
		label, fileSuffix, res.DistinctSites, siteWord, res.DistinctFiles, fileWord, scope, examplePart, ptrPart)
	withoutExample := fmt.Sprintf("Calls named %s%s: %d %s in %d %s (%s)%s.",
		label, fileSuffix, res.DistinctSites, siteWord, res.DistinctFiles, fileWord, scope, ptrPart)
	minimal := fmt.Sprintf("Calls named %s: %d %s/%d %s (%s)%s.",
		cleanName, res.DistinctSites, siteWord, res.DistinctFiles, fileWord, scope, ptrPart)
	return fitBoundedNote(withExample, withoutExample, minimal)
}

func pluralWord(n int, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}

func repomapCaptureAnalyzer(ctx context.Context, path string, src []byte) (navcapture.FileCapture, error) {
	if ctx.Err() != nil {
		return navcapture.FileCapture{}, ctx.Err()
	}
	out := repomap.TagsFromBytes(ctx, path, src)
	if out.Failure != nil {
		return navcapture.FileCapture{}, fmt.Errorf("parse %s: %s", path, out.Failure.Reason)
	}
	fc := navcapture.FileCapture{
		Language:    out.Language,
		Definitions: make([]navcapture.CaptureDefinition, 0, len(out.Definitions)),
		Calls:       make([]navcapture.CaptureCall, 0, len(out.Calls)),
	}
	for _, d := range out.Definitions {
		fc.Definitions = append(fc.Definitions, navcapture.CaptureDefinition{
			Kind:      d.Kind,
			Name:      d.Name,
			NameLine:  d.NameLine,
			FirstLine: d.FirstLine,
			LastLine:  d.LastLine,
			StartByte: d.StartByte,
			EndByte:   d.EndByte,
		})
	}
	for _, c := range out.Calls {
		fc.Calls = append(fc.Calls, navcapture.CaptureCall{
			Name:      c.Name,
			Line:      c.Line,
			StartByte: c.StartByte,
			EndByte:   c.EndByte,
		})
	}
	return fc, nil
}
