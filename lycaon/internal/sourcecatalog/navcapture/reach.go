package navcapture

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/litprefilter"
)

// PinnedFile binds one authorized file in a snapshot manifest to its pinned
// content identity and reader.
type PinnedFile struct {
	RootID   string
	RootPath string
	Path     string // root-relative slash path
	Size     int64
	Version  fspath.FileObservation
	// Withheld marks a file a person's path rule keeps from the reader. It is
	// counted as skipped; its content and its cached captures are never used.
	Withheld bool
	// ReadBytes reads the pinned revision through the caller's read authority.
	ReadBytes func(ctx context.Context) ([]byte, error)
}

// CaptureManifest is an immutable snapshot manifest binding scope, root, view,
// revision, enumeration completeness, and authorized files.
type CaptureManifest struct {
	BindingSession   string
	AwaitFirst       func(context.Context) (CaptureManifest, bool)
	RootPath         string
	ScopeID          string
	RootID           string
	ViewID           string
	Revision         uint64
	Enumerated       bool
	IncompleteReason PartialReason
	Files            []PinnedFile
	// PathRules names the path rules that withheld files were marked by.
	PathRules string
}

// ReachRequest specifies a snapshot-bound reach query over a CaptureManifest.
type ReachRequest struct {
	Manifest       CaptureManifest
	Language       string
	TargetNames    []string
	ExcludeRootID  string
	ExcludePath    string
	ExcludeSubtree string
	// ExcludedDeclarations counts normalized names in authorized, already parsed
	// exclusions. These contribute to ambiguity, never call rows or cache keys.
	ExcludedDeclarations map[string]int
	MaxFileBytes         int64
	// MaxParseFiles and MaxForegroundBytes bound the uncached files one lookup
	// parses. Files beyond either stay pending; a preparation reads them all.
	MaxParseFiles      int
	MaxForegroundBytes int64
	AllowPrefilter     bool
	Analyzer           CaptureAnalyzer
}

// ReachRow is one confirmed syntactic match in a pinned snapshot.
type ReachRow struct {
	RootID      string
	Path        string
	Line        int
	StartByte   int
	EndByte     int
	Name        string
	Language    string
	MatchedName string
}

// ReachCoverage accounts for every file of the target's language family. In a
// complete manifest each eligible file is analyzed, skipped or pending. In an
// incomplete one only the files already settled are eligible.
type ReachCoverage struct {
	Complete            bool
	ManifestEnumerated  bool
	EligibleFiles       int
	AnalyzedFiles       int
	PrefilterDischarged int
	PendingFiles        int
	SkippedFiles        int
	PartialReason       PartialReason
	LanguageFamily      string
	NonCallableGrammar  bool
}

// ReachAmbiguity reports visible same-name declarations in the same language
// family across the covered snapshot.
type ReachAmbiguity struct {
	VisibleDeclarations map[string]int
	AmbiguousNames      []string
	Ambiguous           bool
	MatchCriterion      string
}

// ReachResult is one immutable atomic generation of snapshot-bound reach facts.
type ReachResult struct {
	Finished      bool
	Generation    uint64
	ScopeID       string
	ViewID        string
	Revision      uint64
	Coverage      ReachCoverage
	Ambiguity     ReachAmbiguity
	DistinctFiles int
	DistinctSites int
	Rows          []ReachRow
}

// settle states the coverage of a selection. A file nobody has settled yet is
// pending, so the counts add up however the work ended.
func (c *ReachCoverage) settle(eligible int, finished bool, reason PartialReason) {
	if !c.ManifestEnumerated {
		eligible = c.AnalyzedFiles + c.SkippedFiles
	}
	c.EligibleFiles = eligible
	c.PendingFiles = eligible - c.AnalyzedFiles - c.SkippedFiles
	c.Complete = finished && c.ManifestEnumerated && c.PendingFiles == 0 && c.SkippedFiles == 0 && reason == ""
	c.PartialReason = ""
	if !c.Complete {
		c.PartialReason = reason.or(ReasonIndexing)
	}
}

func (m CaptureManifest) incompleteReason() PartialReason {
	if m.Enumerated {
		return ""
	}
	return m.IncompleteReason.or(ReasonManifestIncomplete)
}

// eligibleFile is one manifest file that can hold calls of the target's family.
// The language of a file without an extension is unknown until it is parsed.
type eligibleFile struct {
	file *PinnedFile
	rel  string
	lang string
}

type reachExclusion struct{ rootID, path, subtree string }

func (req ReachRequest) exclusion() reachExclusion {
	return reachExclusion{
		rootID:  req.ExcludeRootID,
		path:    filepath.ToSlash(strings.TrimSpace(req.ExcludePath)),
		subtree: strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(req.ExcludeSubtree)), "/"),
	}
}

func (e reachExclusion) covers(rootID, rel string) bool {
	if e.rootID != "" && rootID != e.rootID {
		return false
	}
	if e.path != "" && rel == e.path {
		return true
	}
	return e.subtree != "" && (rel == e.subtree || strings.HasPrefix(rel, e.subtree+"/"))
}

func (m CaptureManifest) eligibleFiles(family string, exclude reachExclusion) []eligibleFile {
	var out []eligibleFile
	for i := range m.Files {
		file := &m.Files[i]
		rel := filepath.ToSlash(strings.TrimSpace(file.Path))
		if rel == "" || exclude.covers(file.RootID, rel) {
			continue
		}
		lang := ""
		if entry := filekind.GrammarForPath(rel); entry != nil {
			lang = strings.ToLower(entry.Name)
		}
		if lang == "" && filepath.Ext(filepath.Base(rel)) != "" {
			continue
		}
		if lang == "" || filekind.LanguageMatchesFamily(lang, family) {
			out = append(out, eligibleFile{file: file, rel: rel, lang: lang})
		}
	}
	return out
}

// LookupReach evaluates a bounded reach query against req.Manifest, reusing
// cached captures and (when sound) LiteralSearch blooms at exact pinned
// revisions. Files already parsed are all counted before any file is read, so a
// call that ends early keeps them.
func (idx *CaptureIndex) LookupReach(ctx context.Context, req ReachRequest) ReachResult {
	family := filekind.LanguageFamily(req.Language)
	res := newReachResult(req.Manifest, family)
	if family == "" {
		res.Coverage.PartialReason = ReasonUnsupportedLanguage
		return res
	}
	normTargets := normalizeTargetNames(req.Language, req.TargetNames)
	res.Coverage.NonCallableGrammar = !filekind.IsCallableLanguage(req.Language)
	if res.Coverage.NonCallableGrammar || len(normTargets) == 0 {
		res.Coverage.settle(0, true, req.Manifest.incompleteReason())
		return res
	}

	lookup := reachLookup{
		idx: idx, req: req, family: family, maxFileBytes: req.maxFileBytes(),
		selection: newReachSelection(normTargets), coverage: &res.Coverage, reason: req.Manifest.incompleteReason(),
	}
	req.addExcludedDeclarations(lookup.selection.visibleDecls, normTargets)
	files := req.Manifest.eligibleFiles(family, req.exclusion())
	lookup.parse(ctx, lookup.foldParsed(ctx, files))
	res.Coverage.settle(len(files), true, lookup.reason)

	res.Rows = lookup.selection.rows
	sortReachRows(res.Rows)
	res.DistinctFiles = len(lookup.selection.seenFiles)
	res.DistinctSites = len(res.Rows)
	res.Ambiguity = computeAmbiguity(lookup.selection.visibleDecls, normTargets)
	return res
}

func (req ReachRequest) maxFileBytes() int64 {
	if req.MaxFileBytes > 0 {
		return req.MaxFileBytes
	}
	return defaultCaptureMaxFileBytes
}

// reachLookup is one tool call's pass over the eligible files.
type reachLookup struct {
	idx          *CaptureIndex
	req          ReachRequest
	family       string
	maxFileBytes int64
	selection    reachSelection
	coverage     *ReachCoverage
	reason       PartialReason
}

type queuedReachMiss struct {
	eligibleFile
	contentID string
}

func (l *reachLookup) skip(reason PartialReason) {
	l.coverage.SkippedFiles++
	l.reason = l.reason.or(reason)
}

func (l *reachLookup) fold(f eligibleFile, contentID string, captured FileCapture) {
	if captured.ParseFailed {
		l.skip(ReasonParseFailure)
		return
	}
	l.coverage.AnalyzedFiles++
	if lang, ok := captured.languageIn(f.lang, l.family); ok {
		l.selection.accept(l.selection.match(f.file.RootID, f.rel, contentID, lang, captured))
	}
}

// foldParsed settles every file that needs no parse and returns the ones this
// call may parse.
func (l *reachLookup) foldParsed(ctx context.Context, files []eligibleFile) []queuedReachMiss {
	prefilter := buildPrefilterRequirement(l.req.Language, l.req.TargetNames)
	var queued []queuedReachMiss
	var queuedBytes int64
	for _, f := range files {
		if ctx.Err() != nil {
			l.reason = l.reason.or(contextReason(ctx))
			return nil
		}
		contentID, reason := f.file.pinnedIdentity(l.maxFileBytes)
		if reason != "" {
			l.skip(reason)
			continue
		}
		if l.req.AllowPrefilter && l.idx.canDischargeViaPrefilter(prefilter, f) {
			l.coverage.AnalyzedFiles++
			l.coverage.PrefilterDischarged++
			continue
		}
		if cached, hit := l.idx.lookupCached(captureKey(l.req.Manifest.ScopeID, f, contentID)); hit {
			l.fold(f, contentID, cached)
			continue
		}
		if len(queued) >= l.req.MaxParseFiles || queuedBytes+f.file.Size > l.req.MaxForegroundBytes {
			l.reason = l.reason.or(ReasonIndexing)
			continue
		}
		queuedBytes += f.file.Size
		queued = append(queued, queuedReachMiss{eligibleFile: f, contentID: contentID})
	}
	return queued
}

func (l *reachLookup) parse(ctx context.Context, queued []queuedReachMiss) {
	for _, f := range queued {
		if ctx.Err() != nil {
			l.reason = l.reason.or(contextReason(ctx))
			return
		}
		captured, err := l.idx.lookupOrParse(ctx, nil, captureKey(l.req.Manifest.ScopeID, f.eligibleFile, f.contentID),
			verifiedPinnedReader(f.file, f.rel, l.maxFileBytes), l.req.Analyzer)
		if err != nil && ctx.Err() != nil {
			l.reason = l.reason.or(contextReason(ctx))
			return
		}
		if err != nil {
			l.skip(captureErrorReason(err))
			continue
		}
		l.fold(f.eligibleFile, f.contentID, captured)
	}
}

func newReachResult(manifest CaptureManifest, family string) ReachResult {
	return ReachResult{
		Generation: 1,
		ScopeID:    manifest.ScopeID,
		ViewID:     manifest.ViewID,
		Revision:   manifest.Revision,
		Coverage:   ReachCoverage{ManifestEnumerated: manifest.Enumerated, LanguageFamily: family},
		Ambiguity:  ReachAmbiguity{VisibleDeclarations: make(map[string]int), MatchCriterion: criterionSameName},
	}
}

func captureKey(scopeID string, f eligibleFile, contentID string) captureCacheKey {
	return captureCacheKey{scopeID: scopeID, rootPath: cleanAbs(f.file.RootPath), relPath: f.rel, contentID: contentID}
}

// languageIn returns the language of a parsed file, and whether its calls belong
// to family. Only a file without an extension can turn out not to.
func (c FileCapture) languageIn(byPath, family string) (string, bool) {
	if c.Language == "" {
		return byPath, true
	}
	return c.Language, byPath != "" || filekind.LanguageMatchesFamily(c.Language, family)
}

// canDischargeViaPrefilter performs a sound negative prefilter check for an
// exact pinned revision.
func (idx *CaptureIndex) canDischargeViaPrefilter(prefilterReq litprefilter.Requirement, f eligibleFile) bool {
	if idx.literals == nil || prefilterReq.Empty() || f.file.Version.Size == 0 {
		return false
	}
	idx.prefilterChecked.Add(1)
	if idx.literals.CanPrunePath(f.file.RootPath, prefilterReq, f.rel, f.file.Version) {
		idx.prefilterPruned.Add(1)
		return true
	}
	return false
}

func (req ReachRequest) addExcludedDeclarations(counts map[string]int, targets map[string]string) {
	if req.ExcludePath == "" && req.ExcludeSubtree == "" {
		return
	}
	for name, count := range req.ExcludedDeclarations {
		if _, ok := targets[name]; ok && count > 0 {
			counts[name] = count
		}
	}
}

func normalizeTargetNames(lang string, names []string) map[string]string {
	out := make(map[string]string, len(names))
	for _, raw := range names {
		norm := filekind.NormalizeIdentifier(lang, raw)
		if norm == "" {
			continue
		}
		if _, exists := out[norm]; !exists {
			out[norm] = strings.TrimSpace(raw)
		}
	}
	return out
}

func buildPrefilterRequirement(lang string, names []string) litprefilter.Requirement {
	fold := isCaseInsensitivePrefilter(lang)
	var clause litprefilter.Clause
	seen := make(map[string]struct{}, len(names))
	for _, raw := range names {
		norm := filekind.NormalizeIdentifier(lang, raw)
		if norm == "" {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		clause = append(clause, litprefilter.Literal{Bytes: []byte(norm), Fold: fold})
	}
	if len(clause) == 0 {
		return litprefilter.Requirement{}
	}
	return litprefilter.Requirement{Clauses: []litprefilter.Clause{clause}}
}

func isCaseInsensitivePrefilter(lang string) bool {
	return filekind.SameIdentifier(lang, "Abc", lang, "abc")
}
