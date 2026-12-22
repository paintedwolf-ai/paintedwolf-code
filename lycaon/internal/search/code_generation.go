package search

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/litprefilter"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/workcount"
)

// codeFile is one regular file the code engine may read.
type codeFile struct {
	root   CodeRoot
	rootID string
	rel    string
	abs    string
}

// codeGeneration pins a disk-backed metadata view for one search root.
type codeGeneration struct {
	root      CodeRoot
	rootID    string
	rootPath  string
	reader    *sourcecatalog.IndexReader
	ephemeral bool
}

// resolveCodeGeneration joins a cold root's build until a generation is
// readable or wallEnd passes; a root with nothing readable then is warming.
func resolveCodeGeneration(ctx context.Context, catalog *sourcecatalog.Catalog, root CodeRoot, wallEnd time.Time) (codeGeneration, error) {
	return openCodeGeneration(ctx, catalog, root, wallEnd, 0)
}

func openCodeGeneration(ctx context.Context, catalog *sourcecatalog.Catalog, root CodeRoot, wallEnd time.Time, refreshWait time.Duration) (codeGeneration, error) {
	rootPath := strings.TrimSpace(root.Path)
	rootID := strings.TrimSpace(root.RootID)
	if rootID == "" {
		return codeGeneration{}, errors.New("code root ID is required")
	}
	catalogRoot := sourcecatalog.Root{ID: rootID, Path: rootPath}
	reader, status, err := catalog.Trees.OpenIndex(ctx, root.ProjectID, catalogRoot, refreshWait)
	if wait := time.Until(wallEnd); err == nil && reader == nil && wait > 0 {
		reader, status, err = catalog.Trees.OpenIndex(ctx, root.ProjectID, catalogRoot, wait)
	}
	// The wall ends the join through its own timer or through ctx; for a root
	// with no ready generation either way means nothing was readable in time.
	if errors.Is(err, context.DeadlineExceeded) && status.State != sourcecatalog.StateReady && !time.Now().Before(wallEnd) {
		return codeGeneration{}, errCodeCatalogWarming
	}
	if err != nil {
		return codeGeneration{}, err
	}
	if reader == nil {
		if status.State == sourcecatalog.StateFailed {
			return codeGeneration{}, fmt.Errorf("source catalog: %s", status.Error)
		}
		return codeGeneration{}, errCodeCatalogWarming
	}
	return codeGeneration{root: root, rootID: rootID, rootPath: rootPath, reader: reader}, nil
}

// Complete search drains the platform watcher before reusing a generation.
const completeCatalogFreshnessWait = 4 * repochange.DefaultDebounce

func resolveSearchCodeGeneration(ctx context.Context, catalog *sourcecatalog.Catalog, root CodeRoot, wallEnd time.Time, budget SearchBudget, selection codeIndexSelection) (codeGeneration, error) {
	return resolveSearchCodeGenerationWith(ctx, catalog, root, wallEnd, budget, selection, repochange.SettleRootStatus, repochange.Coverage)
}

func resolveSearchCodeGenerationWith(
	ctx context.Context,
	catalog *sourcecatalog.Catalog,
	root CodeRoot,
	wallEnd time.Time,
	budget SearchBudget,
	selection codeIndexSelection,
	settleFn func(context.Context, string, time.Duration) repochange.SettleStatus,
	coverageFn func(string) repochange.WatchCoverage,
) (codeGeneration, error) {
	path := strings.TrimSpace(root.Path)
	if budget.normalize() == BudgetInteractive || selection.include || len(selection.paths) != 0 || !coverageFn(path).Watching {
		return resolveRequestedCodeGeneration(ctx, catalog, root, wallEnd, selection.include, selection.paths...)
	}
	freshnessEnd := time.Now().Add(completeCatalogFreshnessWait)
	if wallEnd.Before(freshnessEnd) {
		freshnessEnd = wallEnd
	}
	barrierCtx, cancel := context.WithDeadline(ctx, freshnessEnd)
	workcount.Waited(ctx, workcount.WaitWatcherSettle)
	settled := settleFn(barrierCtx, path, time.Until(freshnessEnd))
	cancel()
	if ctx.Err() == nil && (settled != repochange.SettleQuiet || !coverageFn(path).Complete) {
		catalog.InvalidateRoot(path) //nolint:contextcheck // The catalog owns refresh after the search stops waiting.
	}
	return openCodeGeneration(ctx, catalog, root, wallEnd, max(0, time.Until(freshnessEnd)))
}

var errCodeCatalogWarming = errors.New("source catalog is warming")

// codeFilesFromEntries addresses each indexed file on disk; the projection
// returns only regular files.
func codeFilesFromEntries(root CodeRoot, rootID, rootPath string, entries []sourcecatalog.Entry) []codeFile {
	out := make([]codeFile, 0, len(entries))
	for _, entry := range entries {
		out = append(out, codeFile{root: root, rootID: rootID, rel: entry.Path,
			abs: filepath.Join(rootPath, filepath.FromSlash(entry.Path))})
	}
	return out
}

// codeIndexIncludeKey shares preparation across identical content projections.
func codeIndexIncludeKey(excludes dependencyDirs, maxBytes int64) string {
	names := make([]string, 0, len(excludes.names))
	for name := range excludes.names {
		names = append(names, name)
	}
	sort.Strings(names)
	prefixes := append([]string(nil), excludes.prefixes...)
	sort.Strings(prefixes)
	return strings.Join([]string{
		"search-content", strconv.FormatInt(maxBytes, 10),
		strings.Join(names, ","), strings.Join(prefixes, ","),
	}, "\x00")
}

func resolveRequestedCodeGeneration(ctx context.Context, catalog *sourcecatalog.Catalog, root CodeRoot, wallEnd time.Time, includeDependencies bool, selectedPaths ...string) (codeGeneration, error) {
	if !includeDependencies && len(selectedPaths) == 0 {
		return resolveCodeGeneration(ctx, catalog, root, wallEnd)
	}
	reader, err := catalog.Trees.OpenDependencyIndex(ctx, root.ProjectID, sourcecatalog.Root{ID: root.RootID, Path: root.Path}, selectedPaths...)
	if err != nil {
		return codeGeneration{}, err
	}
	return codeGeneration{root: root, rootID: root.RootID, rootPath: root.Path, reader: reader, ephemeral: true}, nil
}

func (e *CodeExecutor) scanGeneration(ctx context.Context, gen codeGeneration, paths pathGlobFilter, spec *codeScanSpec, report *ExecutorReport) error {
	defer func() { _ = gen.reader.Close() }()
	coverage, err := gen.reader.Coverage(ctx)
	if err != nil {
		return err
	}
	report.Code.observeCoverage(coverage)
	if spec.wantFiles && spec.fileCap > 0 {
		err := visitCodePaths(ctx, gen, paths, spec.prefilter, func(files []codeFile) bool {
			report.Code.FilesListed += len(files)
			result := scanCodePaths(ctx, files, *spec)
			report.Hits = append(report.Hits, result.hits...)
			report.Limited = report.Limited || result.partial
			spec.fileCap -= len(result.hits)
			return spec.fileCap > 0
		})
		if err != nil {
			return err
		}
	}
	if !spec.wantLines || spec.lineCap <= 0 {
		return nil
	}
	draftsByPath, omittedDrafts := e.rootDrafts(ctx, gen, paths, *spec)
	seenDrafts := make(map[string]bool, len(draftsByPath))
	seenOmitted := make(map[string]bool, len(omittedDrafts))
	indexWarming := false
	err = visitCodePages(ctx, gen, paths, spec.lineExcludes, func(entries []sourcecatalog.Entry, files []codeFile) bool {
		if !spec.wantFiles {
			report.Code.FilesListed += len(files)
		}
		jobs, warming, skippedOmitted := e.contentJobs(ctx, gen, paths.codeScope(), entries, files, *spec, &report.Code, draftsByPath, seenDrafts, omittedDrafts, seenOmitted)
		report.SkippedFiles += skippedOmitted
		indexWarming = indexWarming || warming
		contentSpec := *spec
		contentSpec.wantFiles = false
		result := scanCodeFiles(ctx, jobs, contentSpec)
		report.Hits = append(report.Hits, result.hits...)
		report.Limited = report.Limited || result.partial
		report.SkippedFiles += result.skipped
		report.Code.FilesOpened += result.opened
		report.Code.PrefilterSkipped += result.prefilterSkipped
		spec.lineCap -= len(result.hits)
		return spec.lineCap > 0
	})
	if len(omittedDrafts) > len(seenOmitted) {
		report.SkippedFiles += len(omittedDrafts) - len(seenOmitted)
	}
	if err == nil && len(draftsByPath) > len(seenDrafts) && spec.lineCap > 0 && ctx.Err() == nil {
		extraPaths := make([]string, 0, len(draftsByPath)-len(seenDrafts))
		for rel := range draftsByPath {
			if !seenDrafts[rel] {
				extraPaths = append(extraPaths, rel)
			}
		}
		sort.Strings(extraPaths)
		extraJobs := make([]codeScanJob, 0, len(extraPaths))
		for _, rel := range extraPaths {
			text := draftsByPath[rel]
			extraJobs = append(extraJobs, codeScanJob{
				file: codeFile{
					root:   gen.root,
					rootID: gen.rootID,
					rel:    rel,
					abs:    filepath.Join(gen.rootPath, filepath.FromSlash(rel)),
				},
				content: true,
				draft:   &text,
			})
			report.Code.FilesListed++
			report.Code.ContentCandidates++
		}
		contentSpec := *spec
		contentSpec.wantFiles = false
		result := scanCodeFiles(ctx, extraJobs, contentSpec)
		report.Hits = append(report.Hits, result.hits...)
		report.Limited = report.Limited || result.partial
		report.SkippedFiles += result.skipped
		report.Code.FilesOpened += result.opened
		report.Code.PrefilterSkipped += result.prefilterSkipped
		spec.lineCap -= len(result.hits)
	}
	if indexWarming {
		report.Code.IndexWarmingRoots++
	}
	return err
}

func (e *CodeExecutor) rootDrafts(ctx context.Context, gen codeGeneration, paths pathGlobFilter, spec codeScanSpec) (map[string]string, map[string]bool) {
	if e.drafts == nil || gen.ephemeral {
		return nil, nil
	}
	totalCap := e.draftTotalByteCap
	if totalCap <= 0 {
		totalCap = codeDraftOverlayMaxTotalBytes
	}
	overlay, err := e.drafts(ctx, gen.root.ProjectID, gen.rootID, codeDraftOverlayMaxDocs, spec.maxBytes, totalCap)
	if err != nil || (len(overlay.Drafts) == 0 && len(overlay.OmittedPaths) == 0) {
		return nil, nil
	}
	var (
		out        map[string]string
		omitted    map[string]bool
		totalBytes int64
	)
	markOmitted := func(rel string) {
		if omitted == nil {
			omitted = map[string]bool{}
		}
		omitted[rel] = true
	}
	for _, rel := range overlay.OmittedPaths {
		if !validExactDraftRelPath(rel) || underDependencyDir(rel, spec.lineExcludes) || !paths.allowsCode(rel) {
			continue
		}
		markOmitted(rel)
	}
	for _, d := range overlay.Drafts {
		if !validExactDraftRelPath(d.Path) || underDependencyDir(d.Path, spec.lineExcludes) || !paths.allowsCode(d.Path) {
			continue
		}
		docBytes := int64(len(d.Content))
		if (spec.maxBytes > 0 && docBytes > spec.maxBytes) ||
			len(out) >= codeDraftOverlayMaxDocs ||
			(totalCap > 0 && totalBytes+docBytes > totalCap) {
			markOmitted(d.Path)
			continue
		}
		if out == nil {
			out = make(map[string]string, len(overlay.Drafts))
		}
		totalBytes += docBytes
		out[d.Path] = d.Content
	}
	return out, omitted
}

// visitCodePages seeks past each excluded directory; its rows can outnumber
// the source that sorts after them.
func visitCodePages(ctx context.Context, gen codeGeneration, paths pathGlobFilter, excludes dependencyDirs, visit func([]sourcecatalog.Entry, []codeFile) bool) error {
	after := ""
	for {
		entries, err := gen.reader.FilePage(ctx, paths.codeScope(), after, sourcecatalog.TreeFilePageLimit)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			return nil
		}
		after = entries[len(entries)-1].Path
		filtered := entries[:0]
		for _, entry := range entries {
			if dir, excluded := dependencyDirOf(entry.Path, excludes); excluded {
				// No UTF-8 byte is 0xff, so this sorts after every path under dir.
				after = dir + "/\xff"
				break
			}
			if paths.allowsCode(entry.Path) {
				filtered = append(filtered, entry)
			}
		}
		files := codeFilesFromEntries(gen.root, gen.rootID, gen.rootPath, filtered)
		if !visit(filtered, files) {
			return nil
		}
	}
}

func (e *CodeExecutor) contentJobs(ctx context.Context, gen codeGeneration, scope sourcecatalog.FileScope, entries []sourcecatalog.Entry, files []codeFile, spec codeScanSpec, stats *CodeLegReport, draftsByPath map[string]string, seenDrafts map[string]bool, omittedDrafts map[string]bool, seenOmitted map[string]bool) ([]codeScanJob, bool, int) {
	var candidates map[string]bool
	warming := false
	if spec.prefilter.active() && !gen.ephemeral {
		started := time.Now()
		query := sourcecatalog.LiteralQuery{
			FileScope: scope, Require: litprefilter.AllOf(spec.prefilter.literalStrings()...),
			IncludeKey: codeIndexIncludeKey(spec.lineExcludes, spec.maxBytes),
			Include: func(entry sourcecatalog.Entry) bool {
				return !underDependencyDir(entry.Path, spec.lineExcludes) && entry.Size <= spec.maxBytes
			},
			Open: func(entry sourcecatalog.Entry) (io.ReadCloser, error) {
				return fseffect.OpenRead(fseffect.Location{Root: gen.rootPath, Rel: filepath.FromSlash(entry.Path)})
			},
		}
		page := e.catalog.Literals.IndexLiteralCandidates(ctx, gen.reader, query, entries)
		warming = page.Warming
		stats.IndexWait += time.Since(started)
		stats.IndexUsed = stats.IndexUsed || page.CachedFiles > 0
		candidates = make(map[string]bool, len(page.Candidates))
		for _, entry := range page.Candidates {
			candidates[entry.Path] = true
		}
	}
	jobs := make([]codeScanJob, 0, len(files))
	skippedOmitted := 0
	for _, file := range files {
		if omittedDrafts[file.rel] {
			seenOmitted[file.rel] = true
			skippedOmitted++
			continue
		}
		if draftText, hasDraft := draftsByPath[file.rel]; hasDraft {
			seenDrafts[file.rel] = true
			text := draftText
			jobs = append(jobs, codeScanJob{file: file, content: true, draft: &text})
			stats.ContentCandidates++
			continue
		}
		if candidates != nil && !candidates[file.rel] {
			continue
		}
		jobs = append(jobs, codeScanJob{file: file, content: true})
		stats.ContentCandidates++
	}
	return jobs, warming, skippedOmitted
}
