package sourceapi

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/symbolsearch"
)

// symbolProjectWorkers bounds projects searched at once on one symbol leg.
const symbolProjectWorkers = 4

// SymbolLegBudget binds the context deadline and per-phase time allocations
// for one symbol leg. Nil in production, where SymbolExecutor enforces
// budget.Wall() and budget.SymbolAllocation(). Tests inject a controlled
// budget so assertions never depend on host speed.
type SymbolLegBudget func(ctx context.Context, budget search.SearchBudget) (context.Context, context.CancelFunc, search.SymbolAllocation)

// SymbolExecutor is search federation's symbol leg. In each project, content
// discovery nominates files, their cached outlines confirm declarations, and
// names rank by how they match, the pipeline Go to definition shares.
type SymbolExecutor struct {
	registry      project.Registry
	progress      symbolProgressCache
	legBudget     SymbolLegBudget
	beforeRetain  func()                   // nil in production; test hook between outline extraction and retention
	onRevalidated func(files int, b int64) // nil in production; test observer for bounded revalidation work
	onSliceDone   func(projectID string)   // nil in production; test observer for one project's part of a leg ending
}

// NewSymbolExecutor returns the symbol leg over the project registry.
func NewSymbolExecutor(registry project.Registry) *SymbolExecutor {
	return &SymbolExecutor{registry: registry}
}

func (e *SymbolExecutor) bindLegBudget(ctx context.Context, budget search.SearchBudget) (context.Context, context.CancelFunc, search.SymbolAllocation) {
	if e.legBudget != nil {
		return e.legBudget(ctx, budget)
	}
	legCtx, cancel := context.WithTimeout(ctx, budget.Wall())
	return legCtx, cancel, budget.SymbolAllocation()
}

func (e *SymbolExecutor) Source() string { return search.ExecutorSymbol }

// symbolProject is one project's roots on the leg, in plan order.
type symbolProject struct {
	id             string
	rootIDs        []string
	retainProgress bool
}

// symbolProjectResult is one project's answer.
type symbolProjectResult struct {
	hits                []search.Hit
	limited             bool
	coverage            projectsource.DeclarationCoverage
	filesOutlined       int
	err                 error
	completedEntry      *symbolProgressEntry
	completedGeneration uint64
}

// Run searches each project's roots concurrently under the leg's wall clock
// and keeps projects in plan order, so the origin project leads.
func (e *SymbolExecutor) Run(ctx context.Context, leg search.PlanLeg) (search.ExecutorReport, error) {
	if leg.Symbol == nil {
		return search.ExecutorReport{}, fmt.Errorf("symbol leg missing")
	}
	if e.registry == nil {
		return search.ExecutorReport{}, fmt.Errorf("project registry unavailable")
	}
	filter, err := search.CompileSymbolFilter(leg.Symbol)
	if err != nil {
		return search.ExecutorReport{}, err
	}
	defer sourcecatalog.Process().Trees.Foreground()()
	projects := symbolProjects(leg.Symbol.Roots)
	legCtx, cancel, allocation := e.bindLegBudget(ctx, leg.Symbol.Budget)
	defer cancel()

	deferCompletedReset := len(projects) > 1
	results := make([]symbolProjectResult, len(projects))
	sem := make(chan struct{}, symbolProjectWorkers)
	var wg sync.WaitGroup
	for i, p := range projects {
		select {
		case sem <- struct{}{}:
		case <-legCtx.Done():
			results[i].coverage.Gaps = []projectsource.DeclarationGap{{Reason: projectsource.DeclarationTimeBudget}, symbolProgressGap(p.retainProgress)}
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			results[i] = e.searchProjectSlice(legCtx, leg.Symbol, filter, p, allocation, deferCompletedReset)
			if e.onSliceDone != nil {
				e.onSliceDone(p.id)
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return search.ExecutorReport{}, err
	}
	if deferCompletedReset {
		e.settleFederatedProgress(legCtx, legCtx.Err() != nil, projects, results)
	}

	report := search.ExecutorReport{Symbol: search.SymbolLegReport{Projects: len(projects)}}
	limited := 0
	for i, result := range results {
		if result.err != nil {
			if legCtx.Err() != nil {
				sliceGap := symbolProgressGap(projects[i].retainProgress)
				report.Issues = append(report.Issues,
					search.Issue{Executor: search.ExecutorSymbol, Reason: search.IssueTimeBudget},
					search.Issue{Executor: search.ExecutorSymbol, Reason: search.IssueReason(sliceGap.Reason), Limit: sliceGap.Limit})
				continue
			}
			report.Issues = append(report.Issues, search.Issue{
				Executor: search.ExecutorSymbol,
				Reason:   search.IssueExecutorError,
				Message:  fmt.Sprintf("project %s: %v", projects[i].id, result.err),
			})
			continue
		}
		report.Hits = append(report.Hits, result.hits...)
		report.Symbol.FilesOutlined += result.filesOutlined
		if result.limited {
			limited++
		}
		for _, gap := range result.coverage.Gaps {
			report.Issues = append(report.Issues, search.Issue{Executor: search.ExecutorSymbol, Reason: search.IssueReason(gap.Reason), Count: gap.Count, Limit: gap.Limit, Message: gap.Message})
		}
	}
	report.Symbol.Declarations = len(report.Hits)
	if limited > 0 {
		report.Issues = append(report.Issues, search.Issue{
			Executor: search.ExecutorSymbol, Reason: search.IssueResultLimit, Limit: leg.Symbol.Cap, Count: limited,
		})
	}

	return report, nil
}

func (e *SymbolExecutor) settleFederatedProgress(ctx context.Context, legTimedOut bool, projects []symbolProject, results []symbolProjectResult) {
	for i, result := range results {
		if !projects[i].retainProgress {
			continue
		}
		if (result.err != nil && legTimedOut) || slices.ContainsFunc(result.coverage.Gaps, func(gap projectsource.DeclarationGap) bool { return gap.Reason.Retryable() }) {
			return
		}
	}
	for _, result := range results {
		result.completedEntry.resetIfCompleted(ctx, result.completedGeneration)
	}
}

func (e *SymbolExecutor) searchProjectSlice(ctx context.Context, leg *search.SymbolPlanLeg, filter search.SymbolFilter, target symbolProject, allocation search.SymbolAllocation, deferCompletedReset bool) symbolProjectResult {
	p, err := e.registry.Get(ctx, target.id)
	if err != nil {
		return symbolProjectResult{err: err}
	}
	entry, release, err := e.progress.acquire(ctx, p, leg, target.rootIDs, target.retainProgress)
	if err != nil {
		return symbolProjectResult{err: err}
	}
	defer release()
	// Every slice execution claims a fresh monotonic generation so an earlier
	// federated leg's deferred cleanup can never clear state that a later
	// request reset, advanced, or reused at the same source stamp.
	entry.generation++
	sliceGeneration := entry.generation
	rootFilters := make(map[string]search.SymbolFilter, len(p.Roots))
	for _, root := range p.Roots {
		rootFilters[root.ID] = filter.ForRoot(ctx, sourcecatalog.Process(), root.Path, leg.IncludeDependencies)
	}
	admits := func(rootID, path, name string) bool {
		rootFilter, known := rootFilters[rootID]
		return known && rootFilter.Admits(path, name)
	}
	started := time.Now()
	revalidateBudget := allocation.Outline
	if revalidateBudget <= 0 {
		revalidateBudget = symbolsearch.DiscoveryWall
	}
	revalidateCtx, cancelRevalidate := context.WithTimeout(ctx, revalidateBudget)
	revalFiles, revalBytes, deferredFiles := entry.revalidateRetainedMatches(revalidateCtx, p, symbolRevalidateByteLimit)
	cancelRevalidate()
	if e.onRevalidated != nil {
		e.onRevalidated(revalFiles, revalBytes)
	}
	outlineLeft := allocation.Outline
	if outlineLeft > 0 {
		outlineLeft = max(outlineLeft-time.Since(started), time.Nanosecond)
	}
	var indexedLookup symbolsearch.IndexedDeclarationLookup
	var pendingWarm []sourcecatalog.Root
	if !leg.IncludeDependencies {
		indexedLookup = indexedDeclarationsForProject(p.ID, filter.DeclarationScope(), leg, func(r sourcecatalog.Root) {
			if target.retainProgress {
				pendingWarm = append(pendingWarm, r)
			}
		})
	}
	result, err := symbolsearch.Run(ctx, p, symbolsearch.Request{
		Query:               leg.Name,
		RootIDs:             target.rootIDs,
		Limit:               leg.Cap,
		CaseSensitive:       leg.Flags.CaseSensitive,
		Exact:               leg.Flags.WholeWord,
		ExcludeDirs:         leg.ExcludeDirs,
		Admits:              admits,
		Wall:                allocation.Discovery,
		AbbreviationWall:    allocation.Abbreviation,
		OutlineWall:         outlineLeft,
		Progress:            &entry.state,
		IndexedDeclarations: indexedLookup,
		VerifyIndexedRevision: func(rootPath, relPath, revisionKey string) bool {
			if rootPath == "" || relPath == "" || revisionKey == "" {
				return false
			}
			r, err := os.OpenRoot(rootPath)
			if err != nil {
				return false
			}
			defer func() { _ = r.Close() }()
			info, err := r.Lstat(filepath.FromSlash(relPath))
			if err != nil {
				return false
			}
			return sourcecatalog.FileRevisionKey(info) == revisionKey
		},
	}, entry.discovery)
	if err != nil {
		return symbolProjectResult{err: err}
	}
	if deferredFiles > 0 {
		result.Coverage.Gaps = append(result.Coverage.Gaps, projectsource.DeclarationGap{
			Reason: projectsource.DeclarationSymbolBudget,
			Count:  deferredFiles,
			Limit:  int(symbolRevalidateByteLimit),
		})
		result.Incomplete = true
	}
	if !symbolEpochsCurrent(entry.stamp) {
		entry.reset("", nil)
		return symbolProjectResult{coverage: projectsource.DeclarationCoverage{Gaps: []projectsource.DeclarationGap{{Reason: projectsource.DeclarationCatalogRefreshing}}}}
	}
	if hasDeclarationGap(result.Coverage.Gaps, projectsource.DeclarationCatalogRefreshing) {
		entry.reset("", nil)
		gaps := make([]projectsource.DeclarationGap, 0, len(result.Coverage.Gaps))
		for _, gap := range result.Coverage.Gaps {
			if gap.Reason == projectsource.DeclarationPending {
				continue
			}
			gaps = append(gaps, gap)
		}
		return symbolProjectResult{coverage: projectsource.DeclarationCoverage{Gaps: gaps}}
	}
	if len(pendingWarm) > 0 {
		if trees := sourcecatalog.Process().Trees; trees != nil {
			ext := projectsource.DefaultDeclarationExtractor()
			for _, catRoot := range pendingWarm {
				trees.WarmDeclarations(ctx, p.ID, catRoot, sourcecatalog.FileScope{Audience: sourcecatalog.HumanAudience, IncludeHidden: true}, ext)
			}
		}
	}
	if e.beforeRetain != nil {
		e.beforeRetain()
	}
	var completedEntry *symbolProgressEntry
	var completedGeneration uint64
	if !result.Incomplete || entry.state.Complete() {
		// A finished search leaves nothing to resume, even when files are missing
		// from its answer. The next request searches again, so that it reads live
		// bytes and can use the declaration index.
		// In a multi-project federated leg, defer clearing completed retained
		// entries until no retained project still has resumable work, so
		// out-of-phase projects do not reset and oscillate indefinitely.
		if deferCompletedReset && entry.retained {
			completedEntry = entry
			completedGeneration = sliceGeneration
		} else {
			entry.reset("", nil)
		}
	}
	if !entry.retained {
		for i, gap := range result.Coverage.Gaps {
			if gap.Reason == projectsource.DeclarationPending {
				result.Coverage.Gaps[i] = symbolProgressGap(false)
			}
		}
	}
	logSymbolSearchDone(target.id, result, started)
	out := symbolProjectResult{
		limited:             result.Limited,
		coverage:            result.Coverage,
		filesOutlined:       result.FilesOutlined,
		completedEntry:      completedEntry,
		completedGeneration: completedGeneration,
	}
	for _, match := range result.Symbols {
		highlights := make([]search.TextRange, 0, len(match.Highlights))
		for _, span := range match.Highlights {
			highlights = append(highlights, search.TextRange{Start: span.Start, End: span.End})
		}
		out.hits = append(out.hits, search.NewSymbolHit(search.SymbolDeclaration{
			ProjectID:  target.id,
			RootID:     match.RootID,
			Path:       match.Path,
			Line:       match.Line,
			Name:       match.Name,
			Kind:       string(match.Kind),
			Highlights: highlights,
			Signature:  match.Signature,
			MatchRank:  match.MatchRank(),
		}, len(out.hits)))
	}
	return out
}

func hasDeclarationGap(gaps []projectsource.DeclarationGap, reason projectsource.DeclarationGapReason) bool {
	for _, gap := range gaps {
		if gap.Reason == reason {
			return true
		}
	}
	return false
}

// symbolProjects groups the leg's roots by project, keeping first appearance
// order.
func symbolProjects(roots []search.CodeRoot) []symbolProject {
	var out []symbolProject
	index := map[string]int{}
	for _, root := range roots {
		id := strings.TrimSpace(root.ProjectID)
		if id == "" {
			continue
		}
		at, seen := index[id]
		if !seen {
			at = len(out)
			index[id] = at
			out = append(out, symbolProject{id: id, retainProgress: len(out) < symbolProgressLimit})
		}
		out[at].rootIDs = append(out[at].rootIDs, root.RootID)
	}
	return out
}

// logSymbolSearchDone is the one line per project symbol search that says
// where its time went.
func logSymbolSearchDone(projectID string, result symbolsearch.Result, started time.Time) {
	passes := make([]string, 0, len(result.Passes))
	for _, pass := range result.Passes {
		passes = append(passes, fmt.Sprintf("%s:hits=%d,files=%d,partial=%t,discover_ms=%d,outline_ms=%d",
			pass.Match, pass.Hits, pass.Files, pass.Partial, pass.Discovery.Milliseconds(), pass.Outline.Milliseconds()))
	}
	observability.LogLatency("search", "symbol search done", started,
		"project_id", projectID,
		"symbols", len(result.Symbols),
		"files_outlined", result.FilesOutlined,
		"limited", result.Limited,
		"incomplete", result.Incomplete,
		"passes", strings.Join(passes, " "),
	)
}

// namedSkippedFiles bounds how many skipped files one issue names. Its count
// covers them all.
const namedSkippedFiles = 20

func indexedDeclarationsForProject(projectID string, scope sourcecatalog.FileScope, leg *search.SymbolPlanLeg, onColdRoot func(sourcecatalog.Root)) symbolsearch.IndexedDeclarationLookup {
	// A warm inventory proves completeness only within its own scope.
	// Wider requests must keep the live discovery path, even on zero hits.
	if scope != (sourcecatalog.FileScope{Audience: sourcecatalog.HumanAudience}) {
		return nil
	}
	extractor := projectsource.DefaultDeclarationExtractor()
	scope = sourcecatalog.FileScope{Audience: sourcecatalog.HumanAudience, IncludeHidden: true}
	var admits func(string) bool
	if leg != nil && len(leg.ExcludeDirs) > 0 {
		excluded := make([]string, 0, len(leg.ExcludeDirs))
		for _, dir := range leg.ExcludeDirs {
			dir = strings.Trim(strings.ReplaceAll(strings.TrimSpace(dir), "\\", "/"), "/")
			if dir != "" {
				excluded = append(excluded, dir)
			}
		}
		if len(excluded) > 0 {
			admits = func(rel string) bool {
				for _, dir := range excluded {
					if rel == dir || strings.HasPrefix(rel, dir+"/") {
						return false
					}
				}
				return true
			}
		}
	}
	return func(ctx context.Context, roots []projectsource.DeclarationSearchRoot, query string, exact, caseSensitive bool) (symbolsearch.IndexedDeclarations, bool, error) {
		var found symbolsearch.IndexedDeclarations
		cat := sourcecatalog.Process()
		trees := cat.Trees
		if trees == nil {
			return found, false, nil
		}
		var unread []string
		for _, root := range roots {
			if leg.TargetsBoundaryPaths(ctx, cat, root.Path) {
				return found, false, nil
			}
			catRoot := sourcecatalog.Root{ID: root.ID, Path: root.Path}
			q := sourcecatalog.DeclarationQuery{
				ProjectID: projectID,
				Root:      catRoot,
				Scope:     scope,
				Extractor: extractor,
				Admits:    admits,
				WarmOnly:  true,
			}
			if exact {
				q.Name = query
				q.FoldCase = !caseSensitive
			} else if query != "" {
				q.Subseq = query
				q.FoldCase = !caseSensitive
			}
			res, err := trees.EnumerateDeclarations(ctx, q)
			if err != nil {
				return found, false, err
			}
			if res.Unscanned {
				if onColdRoot != nil && !slices.Contains(res.IncompleteReasons, "warm_only_warming") {
					onColdRoot(catRoot)
				}
				return found, false, nil
			}
			for _, file := range res.Errors {
				if file.State != declindex.DeclarationStatePartial {
					unread = append(unread, file.Path+": "+file.Error)
				}
			}
			for _, row := range res.Rows {
				found.Rows = append(found.Rows, symbolsearch.IndexedDeclaration{
					RootID:      root.ID,
					Path:        row.Path,
					Line:        row.Line,
					Name:        row.Name,
					Kind:        projectsource.SourceSymbolKind(row.Kind),
					RevisionKey: row.RevisionKey,
				})
			}
		}
		if len(unread) > 0 {
			found.Coverage.Gaps = []projectsource.DeclarationGap{{
				Reason: projectsource.DeclarationFilesSkipped, Count: len(unread), Message: strings.Join(unread[:min(len(unread), namedSkippedFiles)], "\n"),
			}}
		}
		return found, true, nil
	}
}
