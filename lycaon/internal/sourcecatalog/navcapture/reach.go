package navcapture

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/litprefilter"
	"github.com/lycaon/lycaon/internal/repomap"
)

const embeddedGapReason = "embedded_gap"

// ReachRole names the syntactic role searched across a snapshot.
type ReachRole string

const (
	ReachRoleCall       ReachRole = "reference.call"
	ReachRoleDefinition ReachRole = "definition"
)

const reasonPathRule = "path_rule"

// PinnedFile binds one authorized file in a snapshot manifest to its pinned
// content identity and reader.
type PinnedFile struct {
	RootID        string
	RootPath      string
	Path          string // root-relative slash path
	Language      string // optional; resolved from Path via filekind when empty
	Size          int64
	Version       fspath.FileObservation
	ContentDigest string
	// OverlayBytes, when non-nil, supplies pinned in-memory overlay content
	// instead of reading from disk.
	OverlayBytes []byte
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
	IncompleteReason string
	Files            []PinnedFile
	// PathRules names the path rules that withheld files were marked by.
	PathRules string
}

// ReachRequest specifies a snapshot-bound reach query over a CaptureManifest.
type ReachRequest struct {
	Manifest       CaptureManifest
	Language       string
	TargetNames    []string
	Role           ReachRole
	ExcludeRootID  string
	ExcludePath    string
	ExcludeSubtree string
	// ExcludedDeclarations counts normalized names in authorized, already parsed
	// exclusions. These contribute to ambiguity, never call rows or cache keys.
	ExcludedDeclarations map[string]int
	MaxFileBytes         int64
	MaxParseFiles        int
	// MaxForegroundBytes bounds the uncached source one capped lookup parses in
	// all. Files beyond it stay pending; warm rows are unaffected.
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

// ReachCoverage accounts for every file in a snapshot without inventing
// remaining counts when the manifest is only partially enumerated.
type ReachCoverage struct {
	Complete            bool
	State               string // "complete" | "partial"
	ManifestEnumerated  bool
	EligibleFiles       int
	AnalyzedFiles       int
	PrefilterDischarged int
	PendingFiles        int
	SkippedFiles        int
	ExcludedFamilyFiles int
	PartialReason       string
	LanguageFamily      string
	Role                ReachRole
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

// ReachGap is embedded code that an analyzed file holds and reach could not
// read in full.
type ReachGap struct {
	RootID string
	Path   string
	repomap.EmbeddedGap
}

// embeddedCodeGaps selects the gaps that can hide a definition or call.
func embeddedCodeGaps(rootID, rel string, gaps []repomap.EmbeddedGap) []ReachGap {
	var out []ReachGap
	for _, gap := range gaps {
		if gap.HidesCode() {
			out = append(out, ReachGap{rootID, rel, gap})
		}
	}
	return out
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
	Gaps          []ReachGap
}

// LookupReach evaluates a bounded reach query against req.Manifest, reusing
// cached captures and (when sound) LiteralSearch blooms at exact pinned
// revisions.
func (idx *CaptureIndex) LookupReach(ctx context.Context, req ReachRequest) ReachResult {
	role := req.Role
	if role == "" {
		role = ReachRoleCall
	}
	family := filekind.LanguageFamily(req.Language)
	res := newInitialReachResult(req.Manifest, family, role)

	if role != ReachRoleCall && role != ReachRoleDefinition {
		res.Coverage.Complete = false
		res.Coverage.State = "partial"
		res.Coverage.PartialReason = "unsupported_role"
		return res
	}
	if family == "" {
		res.Coverage.Complete = false
		res.Coverage.State = "partial"
		res.Coverage.PartialReason = "unsupported_language"
		return res
	}

	if role == ReachRoleCall && !filekind.IsCallableLanguage(req.Language) {
		res.Coverage.NonCallableGrammar = true
		return completeManifestOnlyReach(res, req.Manifest)
	}

	normTargets := normalizeTargetNames(req.Language, req.TargetNames)
	if len(normTargets) == 0 {
		return completeManifestOnlyReach(res, req.Manifest)
	}

	maxFileBytes := req.MaxFileBytes
	if maxFileBytes <= 0 {
		maxFileBytes = defaultCaptureMaxFileBytes
	}
	prefilterReq := buildPrefilterRequirement(req.Language, req.TargetNames)

	selection := newReachSelection(role, normTargets)
	acc := &selection
	req.addExcludedDeclarations(acc.visibleDecls, normTargets)
	var partialReason string

	if !req.Manifest.Enumerated {
		partialReason = firstNonEmpty(req.Manifest.IncompleteReason, "manifest_incomplete")
	}

	queuedMisses, partialReason := idx.scanReachManifest(
		ctx, req, family, maxFileBytes, prefilterReq, &res, acc, partialReason,
	)

	partialReason = idx.foldQueuedReachMisses(ctx, req, maxFileBytes, queuedMisses, &res, acc, partialReason)

	partialReason = firstNonEmpty(partialReason, acc.gapReason())

	res.Rows, res.Gaps = acc.rows, acc.gaps
	sortReachRows(res.Rows)
	res.DistinctFiles = len(acc.seenFiles)
	res.DistinctSites = len(res.Rows)
	res.Ambiguity = computeAmbiguity(role, acc.visibleDecls, normTargets)

	complete := req.Manifest.Enumerated && res.Coverage.PendingFiles == 0 && res.Coverage.SkippedFiles == 0 && partialReason == ""
	res.Coverage.Complete = complete
	if complete {
		res.Coverage.State = "complete"
		res.Coverage.PartialReason = ""
	} else {
		res.Coverage.State = "partial"
		res.Coverage.PartialReason = firstNonEmpty(partialReason, "indexing")
	}
	return res
}

type queuedReachMiss struct {
	file      PinnedFile
	rel       string
	lang      string
	contentID string
}

// scanReachManifest performs phase 1 of LookupReach: discharging prefilter hits
// and folding warm cache hits before either queueing bounded cold misses
// (MaxParseFiles > 0) or parsing cold misses inline (MaxParseFiles <= 0).
func (idx *CaptureIndex) scanReachManifest(
	ctx context.Context,
	req ReachRequest,
	family string,
	maxFileBytes int64,
	prefilterReq litprefilter.Requirement,
	res *ReachResult,
	acc *reachSelection,
	partialReason string,
) ([]queuedReachMiss, string) {
	excludePath := filepath.ToSlash(strings.TrimSpace(req.ExcludePath))
	excludeSubtree := strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(req.ExcludeSubtree)), "/")

	var queuedMisses []queuedReachMiss
	var queuedBytes int64
	if req.MaxParseFiles > 0 {
		capHint := req.MaxParseFiles
		if len(req.Manifest.Files) < capHint {
			capHint = len(req.Manifest.Files)
		}
		queuedMisses = make([]queuedReachMiss, 0, capHint)
	}

	for i, file := range req.Manifest.Files {
		rel := filepath.ToSlash(strings.TrimSpace(file.Path))
		if rel == "" || isReachFileExcluded(file.RootID, rel, req.ExcludeRootID, excludePath, excludeSubtree) {
			continue
		}

		lang, eligible := classifyReachFile(ctx, file, rel, family)
		if !eligible {
			res.Coverage.ExcludedFamilyFiles++
			continue
		}
		res.Coverage.EligibleFiles++

		if ctx.Err() != nil {
			if req.Manifest.Enumerated {
				res.Coverage.PendingFiles += len(queuedMisses) + countRemainingEligible(ctx, req.Manifest.Files[i:], family, req.ExcludeRootID, excludePath, excludeSubtree)
			}
			return nil, firstNonEmpty(partialReason, ctxPartialReason(ctx))
		}

		if file.Withheld {
			res.Coverage.SkippedFiles++
			partialReason = firstNonEmpty(partialReason, reasonPathRule)
			continue
		}

		if effectiveFileSize(file) > maxFileBytes {
			res.Coverage.SkippedFiles++
			partialReason = firstNonEmpty(partialReason, "size_cap")
			continue
		}

		contentID, pinErr := pinnedContentIdentity(file)
		if pinErr != "" {
			res.Coverage.SkippedFiles++
			partialReason = firstNonEmpty(partialReason, pinErr)
			continue
		}

		if idx.canDischargeViaPrefilter(req.AllowPrefilter, prefilterReq, file, rel) {
			res.Coverage.AnalyzedFiles++
			res.Coverage.PrefilterDischarged++
			continue
		}

		// Files already parsed cost nothing and are counted outside the caps.
		cacheKey := captureCacheKey{
			scopeID:   req.Manifest.ScopeID,
			rootPath:  cleanAbs(file.RootPath),
			relPath:   rel,
			contentID: contentID,
		}
		if cached, hit := idx.lookupCached(cacheKey); hit {
			if cached.ParseIncomplete || cached.ParseFailed {
				res.Coverage.SkippedFiles++
				partialReason = firstNonEmpty(partialReason, "parse_failure")
				continue
			}
			res.Coverage.AnalyzedFiles++
			if lang != "" || cached.Language == "" || filekind.LanguageMatchesFamily(cached.Language, family) {
				acc.fold(file.RootID, rel, contentID, firstNonEmpty(cached.Language, lang), cached)
			}
			continue
		}

		// A capped request parses after all files already parsed are folded, so
		// a call that ends early keeps them.
		if req.MaxParseFiles > 0 {
			if len(queuedMisses) >= req.MaxParseFiles || (req.MaxForegroundBytes > 0 && queuedBytes+effectiveFileSize(file) > req.MaxForegroundBytes) {
				if req.Manifest.Enumerated {
					res.Coverage.PendingFiles++
				}
				partialReason = firstNonEmpty(partialReason, "indexing")
				continue
			}
			queuedBytes += effectiveFileSize(file)
			queuedMisses = append(queuedMisses, queuedReachMiss{
				file:      file,
				rel:       rel,
				lang:      lang,
				contentID: contentID,
			})
			continue
		}

		captured, skipReason, err := idx.fetchReachFileCapture(ctx, req, file, rel, contentID, maxFileBytes)
		if err != nil {
			if ctx.Err() != nil {
				if req.Manifest.Enumerated {
					res.Coverage.PendingFiles += countRemainingEligible(ctx, req.Manifest.Files[i:], family, req.ExcludeRootID, excludePath, excludeSubtree)
				}
				return nil, firstNonEmpty(partialReason, ctxPartialReason(ctx))
			}
			res.Coverage.SkippedFiles++
			partialReason = firstNonEmpty(partialReason, classifyCaptureError(err))
			continue
		}
		if skipReason != "" {
			res.Coverage.SkippedFiles++
			partialReason = firstNonEmpty(partialReason, skipReason)
			continue
		}

		res.Coverage.AnalyzedFiles++
		if lang != "" || captured.Language == "" || filekind.LanguageMatchesFamily(captured.Language, family) {
			acc.fold(file.RootID, rel, contentID, firstNonEmpty(captured.Language, lang), captured)
		}
	}

	return queuedMisses, partialReason
}

func (idx *CaptureIndex) foldQueuedReachMisses(
	ctx context.Context,
	req ReachRequest,
	maxFileBytes int64,
	queued []queuedReachMiss,
	res *ReachResult,
	acc *reachSelection,
	partialReason string,
) string {
	for j, miss := range queued {
		if ctx.Err() != nil {
			if req.Manifest.Enumerated {
				res.Coverage.PendingFiles += len(queued) - j
			}
			return firstNonEmpty(partialReason, ctxPartialReason(ctx))
		}

		captured, skipReason, err := idx.fetchReachFileCapture(ctx, req, miss.file, miss.rel, miss.contentID, maxFileBytes)
		if err != nil {
			if ctx.Err() != nil {
				if req.Manifest.Enumerated {
					res.Coverage.PendingFiles += len(queued) - j
				}
				return firstNonEmpty(partialReason, ctxPartialReason(ctx))
			}
			res.Coverage.SkippedFiles++
			partialReason = firstNonEmpty(partialReason, classifyCaptureError(err))
			continue
		}
		if skipReason != "" {
			res.Coverage.SkippedFiles++
			partialReason = firstNonEmpty(partialReason, skipReason)
			continue
		}

		res.Coverage.AnalyzedFiles++
		if miss.lang != "" || captured.Language == "" || filekind.LanguageMatchesFamily(captured.Language, res.Coverage.LanguageFamily) {
			acc.fold(miss.file.RootID, miss.rel, miss.contentID, firstNonEmpty(captured.Language, miss.lang), captured)
		}
	}
	return partialReason
}

func newInitialReachResult(manifest CaptureManifest, family string, role ReachRole) ReachResult {
	criterion := "same_name_call_sites"
	if role == ReachRoleDefinition {
		criterion = "same_name_definitions"
	}
	return ReachResult{
		Generation: 1,
		ScopeID:    manifest.ScopeID,
		ViewID:     manifest.ViewID,
		Revision:   manifest.Revision,
		Coverage: ReachCoverage{
			State:              "partial",
			ManifestEnumerated: manifest.Enumerated,
			LanguageFamily:     family,
			Role:               role,
		},
		Ambiguity: ReachAmbiguity{
			VisibleDeclarations: make(map[string]int),
			MatchCriterion:      criterion,
		},
	}
}

func completeManifestOnlyReach(res ReachResult, manifest CaptureManifest) ReachResult {
	res.Coverage.Complete = manifest.Enumerated
	if res.Coverage.Complete {
		res.Coverage.State = "complete"
	} else {
		res.Coverage.PartialReason = firstNonEmpty(manifest.IncompleteReason, "manifest_incomplete")
	}
	return res
}

func isReachFileExcluded(rootID, rel, excludeRootID, excludePath, excludeSubtree string) bool {
	if excludeRootID != "" && rootID != excludeRootID {
		return false
	}
	if excludePath != "" && rel == excludePath {
		return true
	}
	return excludeSubtree != "" && (rel == excludeSubtree || strings.HasPrefix(rel, excludeSubtree+"/"))
}

func resolvePinnedFileLanguage(rel, declared string) string {
	lang := strings.ToLower(strings.TrimSpace(declared))
	if lang != "" {
		return lang
	}
	if entry := filekind.GrammarForPath(rel); entry != nil {
		return strings.ToLower(entry.Name)
	}
	return ""
}

// classifyReachFile resolves whether file can belong to targetFamily using the
// shared filekind owner. Extensionless files without a declared language stay
// eligible, with no language, unless pinned overlay bytes already settle their
// grammar.
func classifyReachFile(ctx context.Context, file PinnedFile, rel, family string) (lang string, eligible bool) {
	lang = resolvePinnedFileLanguage(rel, file.Language)
	if lang != "" {
		return lang, filekind.LanguageMatchesFamily(lang, family)
	}
	if filepath.Ext(filepath.Base(rel)) != "" {
		return "", false
	}
	if file.OverlayBytes != nil {
		res := filekind.Detect(ctx, filekind.DetectReq{
			Filename:   rel,
			HeadSample: file.OverlayBytes,
			Mode:       filekind.DepthDeep,
		})
		if res.Grammar != nil {
			detected := strings.ToLower(res.Grammar.Name)
			return detected, filekind.LanguageMatchesFamily(detected, family)
		}
		return "", false
	}
	return "", true
}

func effectiveFileSize(file PinnedFile) int64 {
	if file.OverlayBytes != nil {
		return int64(len(file.OverlayBytes))
	}
	return file.Size
}

func firstNonEmpty(primary, fallback string) string {
	if primary != "" {
		return primary
	}
	return fallback
}

// canDischargeViaPrefilter performs a sound negative prefilter check for an
// exact pinned disk revision (never an overlay, including empty []byte{}).
func (idx *CaptureIndex) canDischargeViaPrefilter(
	allow bool,
	prefilterReq litprefilter.Requirement,
	file PinnedFile,
	rel string,
) bool {
	if !allow || idx == nil || idx.literals == nil || file.OverlayBytes != nil || prefilterReq.Empty() || !hasObservation(file.Version) {
		return false
	}
	idx.prefilterChecked.Add(1)
	if idx.literals.CanPrunePath(file.RootPath, prefilterReq, rel, file.Version) {
		idx.prefilterPruned.Add(1)
		return true
	}
	return false
}

func (idx *CaptureIndex) fetchReachFileCapture(
	ctx context.Context,
	req ReachRequest,
	file PinnedFile,
	rel string,
	contentID string,
	maxFileBytes int64,
) (FileCapture, string, error) {
	if req.Analyzer == nil {
		return FileCapture{}, "analyzer_unavailable", nil
	}
	reader, ok := verifiedPinnedReader(file, rel, maxFileBytes)
	if !ok {
		return FileCapture{}, "missing_pin", nil
	}
	key := captureCacheKey{
		scopeID:   req.Manifest.ScopeID,
		rootPath:  cleanAbs(file.RootPath),
		relPath:   rel,
		contentID: contentID,
	}
	var (
		captured FileCapture
		err      error
	)
	if idx != nil {
		captured, err = idx.lookupOrParse(ctx, nil, key, reader, req.Analyzer)
	} else {
		var src []byte
		src, err = reader(ctx, nil)
		if err == nil {
			captured, err = req.Analyzer(ctx, rel, src)
			if err != nil && !isNonParseCaptureError(err) {
				err = fmt.Errorf("%w: %w", ErrParseFailed, err)
			}
		}
	}
	if err != nil {
		return FileCapture{}, "", err
	}
	if captured.ParseIncomplete || captured.ParseFailed {
		return FileCapture{}, "parse_failure", nil
	}
	return captured, "", nil
}

func ctxPartialReason(ctx context.Context) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "deadline_exceeded"
	}
	return "canceled"
}

func classifyCaptureError(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, ErrParseFailed):
		return "parse_failure"
	case errors.Is(err, ErrStalePin):
		return "stale_pin"
	case errors.Is(err, ErrSizeCapExceeded):
		return "size_cap"
	case errors.Is(err, errReadQuota):
		return "quota_cap"
	default:
		return "missing_pin"
	}
}

func (req ReachRequest) addExcludedDeclarations(counts map[string]int, targets map[string]string) {
	if (req.ExcludePath == "" && req.ExcludeSubtree == "") || (req.Role != "" && req.Role != ReachRoleCall) {
		return
	}
	for name, count := range req.ExcludedDeclarations {
		if _, ok := targets[name]; ok && count > 0 {
			counts[name] = count
		}
	}
}

func countRemainingEligible(ctx context.Context, files []PinnedFile, family, excludeRootID, excludePath, excludeSubtree string) int {
	n := 0
	for _, file := range files {
		rel := filepath.ToSlash(strings.TrimSpace(file.Path))
		if rel == "" {
			continue
		}
		if excludeRootID == "" || file.RootID == excludeRootID {
			if excludePath != "" && rel == excludePath {
				continue
			}
			if excludeSubtree != "" && (rel == excludeSubtree || strings.HasPrefix(rel, excludeSubtree+"/")) {
				continue
			}
		}
		if _, eligible := classifyReachFile(ctx, file, rel, family); eligible {
			n++
		}
	}
	return n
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
