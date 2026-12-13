package sourcecatalog

import (
	"context"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/litprefilter"
)

// ReachRole names the syntactic role searched across a snapshot.
type ReachRole string

const (
	ReachRoleCall       ReachRole = "reference.call"
	ReachRoleDefinition ReachRole = "definition"
)

// PinnedFile binds one authorized file in a snapshot manifest to its pinned
// content identity and reader.
type PinnedFile struct {
	RootID        string
	RootPath      string
	Path          string // root-relative slash path
	Language      string // optional; resolved from Path via filekind when empty
	Size          int64
	Entry         Entry
	Version       fspath.FileObservation
	ContentDigest string
	// OverlayBytes, when non-nil, supplies pinned in-memory overlay content
	// instead of reading from disk.
	OverlayBytes []byte
	// ReadBytes reads the pinned revision through the caller's read authority.
	ReadBytes func(ctx context.Context) ([]byte, error)
}

// CaptureManifest is an immutable snapshot manifest binding scope, view,
// revision, enumeration completeness, and authorized files.
type CaptureManifest struct {
	ScopeID          string
	ViewID           string
	Revision         uint64
	Enumerated       bool
	IncompleteReason string
	Files            []PinnedFile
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
	MaxFileBytes   int64
	MaxParseFiles  int
	AllowPrefilter bool
	Analyzer       CaptureAnalyzer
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

// ReachResult is one immutable atomic generation of snapshot-bound reach facts.
type ReachResult struct {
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

// LookupReach evaluates a bounded reach query against req.Manifest, reusing
// cached captures and (when sound) LiteralSearch blooms at exact pinned
// revisions.
func (idx *CaptureIndex) LookupReach(ctx context.Context, req ReachRequest) ReachResult {
	role := req.Role
	if role == "" {
		role = ReachRoleCall
	}
	family := filekind.LanguageFamily(req.Language)
	res := ReachResult{
		Generation: 1,
		ScopeID:    req.Manifest.ScopeID,
		ViewID:     req.Manifest.ViewID,
		Revision:   req.Manifest.Revision,
		Coverage: ReachCoverage{
			State:              "partial",
			ManifestEnumerated: req.Manifest.Enumerated,
			LanguageFamily:     family,
			Role:               role,
		},
		Ambiguity: ReachAmbiguity{
			VisibleDeclarations: make(map[string]int),
			MatchCriterion:      "same_name_call_sites",
		},
	}

	if role == ReachRoleCall && !filekind.IsCallableLanguage(req.Language) {
		res.Coverage.NonCallableGrammar = true
		res.Coverage.Complete = req.Manifest.Enumerated
		if res.Coverage.Complete {
			res.Coverage.State = "complete"
		} else {
			res.Coverage.PartialReason = defaultPartialReason(req.Manifest.IncompleteReason, "manifest_incomplete")
		}
		return res
	}

	normTargets := normalizeTargetNames(req.Language, req.TargetNames)
	if len(normTargets) == 0 || family == "" {
		res.Coverage.Complete = req.Manifest.Enumerated
		if res.Coverage.Complete {
			res.Coverage.State = "complete"
		} else {
			res.Coverage.PartialReason = defaultPartialReason(req.Manifest.IncompleteReason, "manifest_incomplete")
		}
		return res
	}

	maxFileBytes := req.MaxFileBytes
	if maxFileBytes <= 0 {
		maxFileBytes = defaultCaptureMaxFileBytes
	}
	prefilterReq := buildPrefilterRequirement(req.Language, req.TargetNames)

	type rowDedupKey struct {
		rootID    string
		path      string
		contentID string
		startByte int
		endByte   int
		name      string
	}
	seenRows := make(map[rowDedupKey]struct{})
	seenFiles := make(map[string]struct{})
	visibleDecls := make(map[string]int, len(normTargets))
	parsedCount := 0
	var partialReason string

	if !req.Manifest.Enumerated {
		partialReason = defaultPartialReason(req.Manifest.IncompleteReason, "manifest_incomplete")
	}

	excludePath := filepath.ToSlash(strings.TrimSpace(req.ExcludePath))
	excludeSubtree := strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(req.ExcludeSubtree)), "/")

	for i, file := range req.Manifest.Files {
		rel := filepath.ToSlash(strings.TrimSpace(file.Path))
		if rel == "" {
			continue
		}
		if req.ExcludeRootID != "" && file.RootID == req.ExcludeRootID {
			if excludePath != "" && rel == excludePath {
				continue
			}
			if excludeSubtree != "" && (rel == excludeSubtree || strings.HasPrefix(rel, excludeSubtree+"/")) {
				continue
			}
		} else if req.ExcludeRootID == "" {
			if excludePath != "" && rel == excludePath {
				continue
			}
			if excludeSubtree != "" && (rel == excludeSubtree || strings.HasPrefix(rel, excludeSubtree+"/")) {
				continue
			}
		}

		lang := strings.ToLower(strings.TrimSpace(file.Language))
		if lang == "" {
			if entry := filekind.GrammarForPath(rel); entry != nil {
				lang = strings.ToLower(entry.Name)
			}
		}
		if filekind.LanguageFamily(lang) != family {
			res.Coverage.ExcludedFamilyFiles++
			continue
		}
		res.Coverage.EligibleFiles++

		if ctx.Err() != nil {
			if req.Manifest.Enumerated {
				res.Coverage.PendingFiles += countRemainingEligible(req.Manifest.Files[i:], family, req.ExcludeRootID, excludePath, excludeSubtree)
			}
			if partialReason == "" {
				partialReason = "canceled"
			}
			break
		}

		size := file.Size
		if size <= 0 && len(file.OverlayBytes) > 0 {
			size = int64(len(file.OverlayBytes))
		}
		if size > maxFileBytes {
			res.Coverage.SkippedFiles++
			if partialReason == "" {
				partialReason = "size_cap"
			}
			continue
		}

		// Sound negative prefilter: only discharge when exact pinned revision
		// and all requested names are covered by LiteralSearch's bloom.
		if req.AllowPrefilter && idx != nil && idx.literals != nil && len(file.OverlayBytes) == 0 && !prefilterReq.Empty() && hasObservation(file.Version) {
			idx.prefilterChecked.Add(1)
			entry := file.Entry
			if entry.Path == "" {
				entry.Path = rel
			}
			if idx.literals.CanPruneBytes(file.RootPath, prefilterReq, entry, file.Version) {
				idx.prefilterPruned.Add(1)
				res.Coverage.AnalyzedFiles++
				res.Coverage.PrefilterDischarged++
				continue
			}
		}

		if req.MaxParseFiles > 0 && parsedCount >= req.MaxParseFiles {
			if req.Manifest.Enumerated {
				res.Coverage.PendingFiles += countRemainingEligible(req.Manifest.Files[i:], family, req.ExcludeRootID, excludePath, excludeSubtree)
			}
			if partialReason == "" {
				partialReason = "indexing"
			}
			break
		}

		if req.Analyzer == nil {
			res.Coverage.SkippedFiles++
			if partialReason == "" {
				partialReason = "analyzer_unavailable"
			}
			continue
		}

		contentID := pinnedContentIdentity(file)
		reader := file.ReadBytes
		if file.OverlayBytes != nil {
			pinned := append([]byte(nil), file.OverlayBytes...)
			reader = func(context.Context) ([]byte, error) { return pinned, nil }
		}
		if reader == nil {
			res.Coverage.SkippedFiles++
			if partialReason == "" {
				partialReason = "missing_pin"
			}
			continue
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
			captured, err = idx.lookupOrParse(ctx, key, reader, req.Analyzer)
		} else {
			var src []byte
			src, err = reader(ctx)
			if err == nil {
				captured, err = req.Analyzer(ctx, rel, src)
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				if req.Manifest.Enumerated {
					res.Coverage.PendingFiles += countRemainingEligible(req.Manifest.Files[i:], family, req.ExcludeRootID, excludePath, excludeSubtree)
				}
				if partialReason == "" {
					partialReason = "canceled"
				}
				break
			}
			res.Coverage.SkippedFiles++
			if partialReason == "" {
				partialReason = "missing_pin"
			}
			continue
		}
		if captured.ParseIncomplete || captured.ParseFailed {
			res.Coverage.SkippedFiles++
			if partialReason == "" {
				partialReason = "parse_failure"
			}
			continue
		}

		parsedCount++
		res.Coverage.AnalyzedFiles++

		effectiveLang := captured.Language
		if effectiveLang == "" {
			effectiveLang = lang
		}

		// Track visible declarations in the same language family for ambiguity.
		for _, def := range captured.Definitions {
			normDef := filekind.NormalizeIdentifier(effectiveLang, def.Name)
			if _, wanted := normTargets[normDef]; wanted {
				visibleDecls[normDef]++
			}
		}

		// Collect matching rows for the requested role.
		switch role {
		case ReachRoleCall:
			for _, call := range captured.Calls {
				normCall := filekind.NormalizeIdentifier(effectiveLang, call.Name)
				matched, wanted := normTargets[normCall]
				if !wanted {
					continue
				}
				dk := rowDedupKey{
					rootID:    file.RootID,
					path:      rel,
					contentID: contentID,
					startByte: call.StartByte,
					endByte:   call.EndByte,
					name:      call.Name,
				}
				if _, dup := seenRows[dk]; dup {
					continue
				}
				seenRows[dk] = struct{}{}
				seenFiles[file.RootID+"\x00"+rel] = struct{}{}
				res.Rows = append(res.Rows, ReachRow{
					RootID:      file.RootID,
					Path:        rel,
					Line:        call.Line,
					StartByte:   call.StartByte,
					EndByte:     call.EndByte,
					Name:        call.Name,
					Language:    effectiveLang,
					MatchedName: matched,
				})
			}
		case ReachRoleDefinition:
			for _, def := range captured.Definitions {
				normDef := filekind.NormalizeIdentifier(effectiveLang, def.Name)
				matched, wanted := normTargets[normDef]
				if !wanted {
					continue
				}
				dk := rowDedupKey{
					rootID:    file.RootID,
					path:      rel,
					contentID: contentID,
					startByte: def.StartByte,
					endByte:   def.EndByte,
					name:      def.Name,
				}
				if _, dup := seenRows[dk]; dup {
					continue
				}
				seenRows[dk] = struct{}{}
				seenFiles[file.RootID+"\x00"+rel] = struct{}{}
				line := def.NameLine
				if line <= 0 {
					line = def.FirstLine
				}
				res.Rows = append(res.Rows, ReachRow{
					RootID:      file.RootID,
					Path:        rel,
					Line:        line,
					StartByte:   def.StartByte,
					EndByte:     def.EndByte,
					Name:        def.Name,
					Language:    effectiveLang,
					MatchedName: matched,
				})
			}
		}
	}

	sort.Slice(res.Rows, func(i, j int) bool {
		a, b := res.Rows[i], res.Rows[j]
		if a.RootID != b.RootID {
			return a.RootID < b.RootID
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		if a.StartByte != b.StartByte {
			return a.StartByte < b.StartByte
		}
		return a.Name < b.Name
	})

	res.DistinctFiles = len(seenFiles)
	res.DistinctSites = len(res.Rows)

	res.Ambiguity.VisibleDeclarations = visibleDecls
	for normName, count := range visibleDecls {
		if count > 1 {
			res.Ambiguity.AmbiguousNames = append(res.Ambiguity.AmbiguousNames, normTargets[normName])
		}
	}
	sort.Strings(res.Ambiguity.AmbiguousNames)
	if len(res.Ambiguity.AmbiguousNames) > 0 {
		res.Ambiguity.Ambiguous = true
		res.Ambiguity.MatchCriterion = "same_name_call_sites_across_possible_declarations"
	}

	complete := req.Manifest.Enumerated && res.Coverage.PendingFiles == 0 && res.Coverage.SkippedFiles == 0 && partialReason == ""
	res.Coverage.Complete = complete
	if complete {
		res.Coverage.State = "complete"
		res.Coverage.PartialReason = ""
	} else {
		res.Coverage.State = "partial"
		res.Coverage.PartialReason = defaultPartialReason(partialReason, "indexing")
	}
	return res
}

func countRemainingEligible(files []PinnedFile, family, excludeRootID, excludePath, excludeSubtree string) int {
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
		lang := strings.ToLower(strings.TrimSpace(file.Language))
		if lang == "" {
			if entry := filekind.GrammarForPath(rel); entry != nil {
				lang = strings.ToLower(entry.Name)
			}
		}
		if filekind.LanguageFamily(lang) == family {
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

func defaultPartialReason(reason, fallback string) string {
	if strings.TrimSpace(reason) != "" {
		return reason
	}
	return fallback
}

// ReachPreparation coordinates one shared bounded background reach build per
// snapshot revision and cancels automatically when all subscribers leave.
type ReachPreparation struct {
	mu          sync.Mutex
	key         string
	scopeID     string
	index       *CaptureIndex
	subscribers int
	latest      ReachResult
	done        chan struct{}
	cancel      context.CancelFunc
	closed      bool
}

// StartPreparation starts or joins a shared bounded background reach build for
// req's pinned snapshot revision. Callers must call Unsubscribe when done.
func (idx *CaptureIndex) StartPreparation(ctx context.Context, req ReachRequest) *ReachPreparation {
	key := preparationKey(req)
	idx.mu.Lock()
	if existing := idx.preps[key]; existing != nil {
		existing.mu.Lock()
		if !existing.closed {
			existing.subscribers++
			existing.mu.Unlock()
			idx.mu.Unlock()
			return existing
		}
		existing.mu.Unlock()
	}

	buildCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	prep := &ReachPreparation{
		key:         key,
		scopeID:     req.Manifest.ScopeID,
		index:       idx,
		subscribers: 1,
		done:        make(chan struct{}),
		cancel:      cancel,
		latest: ReachResult{
			Generation: 0,
			ScopeID:    req.Manifest.ScopeID,
			ViewID:     req.Manifest.ViewID,
			Revision:   req.Manifest.Revision,
			Coverage: ReachCoverage{
				State:              "partial",
				ManifestEnumerated: req.Manifest.Enumerated,
				PartialReason:      "indexing",
				LanguageFamily:     filekind.LanguageFamily(req.Language),
				Role:               req.Role,
			},
		},
	}
	idx.preps[key] = prep
	idx.backgroundBuilds.Add(1)
	idx.mu.Unlock()

	go func() {
		defer close(prep.done)
		defer cancel()
		lane := req.Manifest.ScopeID
		if lane == "" {
			lane = "navigation"
		}
		release, err := idx.broker.Acquire(buildCtx, backgroundwork.Request{
			Key:       "nav:" + key,
			Lane:      lane,
			Priority:  backgroundwork.PriorityProactive,
			Resources: []backgroundwork.Resource{backgroundwork.ResourceCPU, backgroundwork.ResourceIO},
		})
		if err != nil {
			prep.mu.Lock()
			prep.latest.Generation++
			prep.latest.Coverage.PartialReason = "canceled"
			prep.mu.Unlock()
			return
		}
		defer release()

		result := idx.LookupReach(buildCtx, req)
		prep.mu.Lock()
		result.Generation = prep.latest.Generation + 1
		prep.latest = result
		prep.mu.Unlock()
	}()
	return prep
}

// Snapshot returns the latest atomic generation published by this preparation.
func (p *ReachPreparation) Snapshot() ReachResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.latest
	if len(out.Rows) > 0 {
		out.Rows = append([]ReachRow(nil), out.Rows...)
	}
	if len(out.Ambiguity.VisibleDeclarations) > 0 {
		m := make(map[string]int, len(out.Ambiguity.VisibleDeclarations))
		for k, v := range out.Ambiguity.VisibleDeclarations {
			m[k] = v
		}
		out.Ambiguity.VisibleDeclarations = m
	}
	if len(out.Ambiguity.AmbiguousNames) > 0 {
		out.Ambiguity.AmbiguousNames = append([]string(nil), out.Ambiguity.AmbiguousNames...)
	}
	return out
}

// Done closes when the shared preparation finishes or is canceled.
func (p *ReachPreparation) Done() <-chan struct{} { return p.done }

// Unsubscribe detaches one subscriber and cancels the preparation when no
// subscribers remain.
func (p *ReachPreparation) Unsubscribe() {
	p.mu.Lock()
	if p.subscribers > 0 {
		p.subscribers--
	}
	shouldCancel := p.subscribers == 0 && !p.closed
	if shouldCancel {
		p.closed = true
	}
	p.mu.Unlock()

	if shouldCancel {
		p.cancel()
		if p.index != nil {
			p.index.mu.Lock()
			if p.index.preps[p.key] == p {
				delete(p.index.preps, p.key)
			}
			p.index.mu.Unlock()
		}
	}
}

func preparationKey(req ReachRequest) string {
	names := make([]string, 0, len(req.TargetNames))
	for _, n := range req.TargetNames {
		if norm := filekind.NormalizeIdentifier(req.Language, n); norm != "" {
			names = append(names, norm)
		}
	}
	sort.Strings(names)
	return strings.Join([]string{
		req.Manifest.ScopeID,
		req.Manifest.ViewID,
		strconv.FormatUint(req.Manifest.Revision, 10),
		string(req.Role),
		filekind.LanguageFamily(req.Language),
		req.ExcludeRootID,
		req.ExcludePath,
		req.ExcludeSubtree,
		strings.Join(names, ","),
	}, "\x00")
}
