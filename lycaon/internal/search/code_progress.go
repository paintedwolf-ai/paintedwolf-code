package search

import (
	"context"
	"errors"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
)

// CodeProgress is a bounded frontier, not a retained reader or a query job.
// Its caller binds it to the query and root set, and serializes access.
type CodeProgress struct {
	Root        int
	Selection   int
	After       string
	Revision    uint64
	Instance    uint64
	Epoch       repochange.Epoch
	ValidatedAt time.Time
	watched     bool
	resumes     int
	checked     *candidateCheckState
}

func (e *CodeExecutor) discoverCandidates(ctx context.Context, leg *CodePlanLeg, paths pathGlobFilter, spec codeScanSpec) (ExecutorReport, error) {
	progress := leg.Progress
	if progress == nil {
		progress = &CodeProgress{}
	}
	scanCtx, cancel := e.bindLegContext(ctx, leg)
	defer cancel()
	wallEnd, _ := scanCtx.Deadline()
	report := ExecutorReport{}
	// Each candidate nominates a whole file, so a line cap cannot strand a
	// continuation in the middle of a file full of references.
	spec.lineCap = 1
	if progress.checked != nil && len(progress.checked.finished) > 0 {
		changed, overflow, err := validateFinishedCandidateRoots(scanCtx, progress.checked)
		if scanCtx.Err() != nil {
			report.TimedOut = true
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			return report, nil
		}
		if err != nil {
			return report, err
		}
		if changed {
			report.Issues = append(report.Issues, Issue{Executor: ExecutorCode, Reason: IssueCatalogRefreshing})
			return report, nil
		}
		if overflow {
			appendCandidateBudgetIssue(&report)
			return report, nil
		}
	}
	for progress.Root < len(leg.PathRoots) {
		root := leg.PathRoots[progress.Root]
		selections := codeIndexSelections(scanCtx, e.catalog, root, leg.Query, leg.Flags, leg.IncludeDependencies)
		if progress.Selection >= len(selections) {
			progress.Root++
			progress.Selection = 0
			continue
		}
		selection := selections[progress.Selection]
		gen, err := resolveRequestedCodeGeneration(scanCtx, e.catalog, root, wallEnd, selection.include, selection.paths...)
		if errors.Is(err, errCodeCatalogWarming) {
			report.Code.WarmingRoots++
			report.TimedOut = !time.Now().Before(wallEnd) && (progress.Selection < len(selections)-1 || progress.Root < len(leg.PathRoots)-1)
			break
		}
		if err != nil {
			return report, err
		}
		done, err := e.candidatePageScan(scanCtx, gen, paths.withDependencies(scanCtx, e.catalog, root.Path, leg.IncludeDependencies), spec, leg.Cap, progress, &report)
		_ = gen.reader.Close()
		if scanCtx.Err() != nil {
			report.TimedOut = true
			break
		}
		if err != nil {
			return report, err
		}
		if !done {
			break
		}
		if progress.Selection+1 < len(selections) || progress.Root+1 < len(leg.PathRoots) {
			progress.checked = appendFinishedCandidateRoot(progress.checked, candidateFinishedRoot{
				rootPath:    gen.rootPath,
				epoch:       progress.Epoch,
				validatedAt: progress.ValidatedAt,
				watched:     progress.watched,
			})
		}
		progress.Selection++
		progress.After, progress.Revision, progress.Instance, progress.Epoch, progress.ValidatedAt, progress.watched, progress.resumes = "", 0, 0, repochange.Epoch{}, time.Time{}, false, 0
	}
	if ctx.Err() != nil {
		return report, ctx.Err()
	}
	return report, nil
}

func (e *CodeExecutor) candidatePageScan(ctx context.Context, gen codeGeneration, paths pathGlobFilter, spec codeScanSpec, cap int, progress *CodeProgress, report *ExecutorReport) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	epoch := repochange.CurrentEpoch(gen.rootPath)
	watch := repochange.Coverage(gen.rootPath)
	if progress.Revision != 0 {
		if progress.Instance != gen.reader.Status.Instance ||
			progress.Revision != gen.reader.Status.Revision ||
			progress.Epoch != epoch ||
			!progress.ValidatedAt.Equal(gen.reader.Status.ValidatedAt) {
			// The caller invalidates confirmed declarations as well. Do not splice
			// generations if publication raced the caller's initial snapshot.
			report.Issues = append(report.Issues, Issue{Executor: ExecutorCode, Reason: IssueCatalogRefreshing})
			return false, nil
		}
		if progress.watched {
			if !watch.Complete {
				report.Issues = append(report.Issues, Issue{Executor: ExecutorCode, Reason: IssueCatalogRefreshing})
				return false, nil
			}
		} else {
			if progress.ValidatedAt.IsZero() || time.Since(progress.ValidatedAt) > repochange.CoverageRevalidationInterval {
				report.Issues = append(report.Issues, Issue{Executor: ExecutorCode, Reason: IssueCatalogRefreshing})
				return false, nil
			}
			changed, overflow, err := validateCandidateRootChecks(ctx, progress.checked, gen.rootPath)
			if err != nil {
				return false, err
			}
			if changed {
				report.Issues = append(report.Issues, Issue{Executor: ExecutorCode, Reason: IssueCatalogRefreshing})
				return false, nil
			}
			if overflow || progress.resumes >= candidateRevalidatePageLimit {
				appendCandidateBudgetIssue(report)
				return false, nil
			}
			progress.resumes++
		}
	} else {
		progress.Revision = gen.reader.Status.Revision
		progress.Instance = gen.reader.Status.Instance
		progress.Epoch = epoch
		progress.ValidatedAt = gen.reader.Status.ValidatedAt
		progress.watched = watch.Complete
	}
	coverage, err := gen.reader.Coverage(ctx)
	if err != nil {
		return false, err
	}
	report.Code.observeCoverage(coverage)
	spec.wantDigest = !progress.watched
	recorder := newCandidateCheckRecorder(progress.checked, gen.rootPath, !progress.watched)
	defer func() {
		recorder.close()
		if recorder.dirty {
			progress.checked = recorder.snapshot()
		}
	}()
	for ctx.Err() == nil {
		entries, err := gen.reader.FilePage(ctx, paths.codeScope(), progress.After, sourcecatalog.TreeFilePageLimit)
		if err != nil {
			return false, err
		}
		if len(entries) == 0 {
			return coverage.DiscoveryComplete && !coverage.Refreshing, nil
		}
		files := codeFilesFromEntries(gen.root, gen.rootID, gen.rootPath, entries)
		jobs, warming, _ := e.contentJobs(ctx, gen, paths.codeScope(), entries, files, spec, &report.Code, nil, nil, nil, nil)
		candidates := make(map[string]codeScanJob, len(jobs))
		for _, job := range jobs {
			candidates[job.file.rel] = job
		}
		if warming {
			report.Code.IndexWarmingRoots = 1
		}
		for _, entry := range entries {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			if dir, excluded := dependencyDirOf(entry.Path, spec.lineExcludes); excluded {
				progress.After = dir + "/\xff"
				break
			}
			var outcome codeFileOutcome
			scanned := false
			inScope := paths.allowsCode(entry.Path)
			if job, candidate := candidates[entry.Path]; candidate && inScope {
				outcome = scanOneCodeFile(ctx, job, 0, spec)
				scanned = true
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				report.Hits = append(report.Hits, outcome.lineHits...)
				if outcome.skipped {
					report.SkippedFiles++
				}
				if outcome.opened {
					report.Code.FilesOpened++
				}
				if outcome.prefiltered {
					report.Code.PrefilterSkipped++
				}
			}
			if !progress.watched {
				recorder.recordEntry(entry.Path, inScope, scanned, outcome)
			}
			report.Code.FilesListed++
			progress.After = entry.Path
			if len(report.Hits) >= cap {
				report.Limited = true
				return false, nil
			}
		}
	}
	return false, ctx.Err()
}
