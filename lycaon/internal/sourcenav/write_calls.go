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
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
)

type writeCandidate struct {
	boundSites            bool
	targets               []graph.CallTarget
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
	publish stageReach,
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

	return buildWriteCallsNote(parentCtx, evalCtx, in, best, len(collapsed) > 1, captures, manifests, publish)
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
		beforeOut, err := AnalyzeSource(ctx, w.Path, w.BeforeBytes)
		if err != nil {
			return writeCandidate{}, false
		}
		beforeCallables = beforeOut.Callables
	}

	var afterCallables []repomap.CallableFact
	var afterDefinitions []repomap.DefinitionSpan
	if !w.AfterAbsent && len(w.AfterBytes) > 0 {
		afterOut, err := AnalyzeSource(ctx, w.Path, w.AfterBytes)
		if err != nil {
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
		targets:               committedTargets(w.Path, lang, w.AfterBytes, changes, afterDefinitions),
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
	publish stageReach,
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
		MaxParseFiles:        DefaultForegroundMaxParseFiles,
		MaxForegroundBytes:   MaxRevisionBytes,
		ColdParseReserve:     in.coldParseReserve,
		AllowPrefilter:       true,
		Analyzer:             repomapCaptureAnalyzer,
	}
	if in.coldParseReserve > 0 && len(cand.targets) != 0 && manifest.Authorize != nil {
		// A spelling prefilter cannot discharge aliases or imported calls.
		req.BindCalls = true
		req.AllowPrefilter = false
	}
	res := captures.LookupReach(evalCtx, req)
	if parentCtx.Err() != nil {
		return Note{}, false
	}
	list := ReachListInput{targets: cand.targets, Policy: PolicyWriteCalls, TargetPath: cand.path, TargetNames: cand.changedNames, Result: res}
	list.selectWarm(evalCtx, captures, req)
	res = list.Result
	if res.Coverage.Complete && res.DistinctSites == 0 && !list.hasSites() {
		return Note{}, false
	}

	var view PublishedReach
	if publish != nil && evalCtx.Err() == nil {
		view = publish(req, list)
	}
	if evalCtx.Err() != nil || parentCtx.Err() != nil {
		return Note{}, false
	}

	// A resolved alias is useful independently of its spelling. It needs
	// a delivered pointer, never an inline zero or a promise of future work.
	cand.boundSites = view.Path != "" && list.hasSites()
	if res.DistinctSites == 0 && !cand.boundSites && !view.canProgress(manifest, res) {
		return Note{}, false
	}
	summary := formatWriteCallsSummary(evalCtx, cand, multiFile, res, view)
	if summary == "" || (view.Path == "" && !currentSummary(evalCtx, manifests, captures, manifest, res)) {
		return Note{}, false
	}
	return Note{
		Policy:           PolicyWriteCalls,
		Variant:          VariantWriteCalls,
		Summary:          summary,
		Pointer:          view.Path,
		Path:             cand.path,
		DedupKey:         fmt.Sprintf("%s|%s|%s|%s", cand.rootID, cand.viewID, cand.path, strings.Join(cand.changedNames, ",")),
		DistinctFiles:    res.DistinctFiles,
		DistinctSites:    res.DistinctSites,
		CoverageComplete: res.Coverage.Complete,
		Ambiguous:        res.Ambiguity.Ambiguous,
	}, true
}

func formatWriteCallsSummary(ctx context.Context, cand writeCandidate, multiFile bool, res navcapture.ReachResult, view PublishedReach) string {
	cleanName := sanitizeDisplay(cand.primaryChange.Name)
	cleanPath := sanitizeDisplay(cand.path)
	if cleanName == "" || cleanPath == "" {
		return ""
	}

	data := map[string]any{
		"name": cleanName, "more": len(cand.changedNames) - 1,
		"indexing":    !res.Coverage.Complete && res.DistinctSites == 0,
		"bound_sites": cand.boundSites,
		"complete":    res.Coverage.Complete, "ambiguous": res.Ambiguity.Ambiguous,
		"sites": res.DistinctSites, "files": res.DistinctFiles,
	}
	if multiFile {
		data["path"] = cleanPath
	}
	// Only a completed selection establishes the visible collision count.
	full := map[string]any{"full": true}
	var layouts []map[string]any
	if res.Coverage.Complete && !res.Ambiguity.Ambiguous && view.Path != "" && len(res.Rows) > 0 {
		full["example"] = sanitizeDisplay(res.Rows[0].Path)
		data["line"] = res.Rows[0].Line
		layouts = append(layouts, full)
		full = map[string]any{}
	}
	layouts = append(layouts, full, map[string]any{"small": true})
	return view.fit(ctx, "source-nav/write", data, layouts...)
}

func repomapCaptureAnalyzer(ctx context.Context, path string, src []byte) (navcapture.FileCapture, error) {
	if ctx.Err() != nil {
		return navcapture.FileCapture{}, ctx.Err()
	}
	out, err := analyzeRevision(ctx, path, src, repomap.DefaultWalkMaxFileBytes)
	if err != nil {
		return navcapture.FileCapture{}, fmt.Errorf("parse %s: %w", path, err)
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
