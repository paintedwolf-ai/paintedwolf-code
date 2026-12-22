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
	Root       int
	Selection  int
	After      string
	Revision   uint64
	Instance   uint64
	Epoch      repochange.Epoch
	continuity uint64
	finished   *finishedCandidateRoots
}

type finishedCandidateRoot struct {
	rootPath   string
	epoch      repochange.Epoch
	continuity uint64
}

// finishedCandidateRoots is an immutable list of completed roots so
// CodeProgress stays bounded (at most one entry per root) and copyable by value.
type finishedCandidateRoots struct {
	roots []finishedCandidateRoot
}

func appendFinishedCandidateRoot(base *finishedCandidateRoots, root finishedCandidateRoot) *finishedCandidateRoots {
	if base != nil {
		for _, existing := range base.roots {
			if existing.rootPath == root.rootPath {
				return base
			}
		}
	}
	next := &finishedCandidateRoots{}
	if base != nil {
		next.roots = append([]finishedCandidateRoot(nil), base.roots...)
	}
	next.roots = append(next.roots, root)
	return next
}

func appendUnprovenContinuationGap(report *ExecutorReport) {
	for _, issue := range report.Issues {
		if issue.Executor == ExecutorCode && issue.Reason == IssueWatchUnproven {
			return
		}
	}
	report.Issues = append(report.Issues, Issue{
		Executor: ExecutorCode,
		Reason:   IssueWatchUnproven,
	})
}

func checkCandidateWatchFreshness(ctx context.Context, rootPath string, savedEpoch repochange.Epoch, continuity uint64,
	watch repochange.WatchCoverage,
	settle func(context.Context, string, time.Duration) repochange.SettleStatus,
) (stale, provenOrdered bool, err error) {
	if ctx.Err() != nil {
		return false, false, ctx.Err()
	}
	if repochange.CurrentEpoch(rootPath) != savedEpoch {
		return true, false, nil
	}
	if continuity != 0 && (!watch.Complete || watch.Continuity() != continuity) {
		return true, false, nil
	}
	if continuity == 0 {
		return false, false, nil
	}
	settleCtx, cancel := context.WithTimeout(ctx, completeCatalogFreshnessWait)
	settled := settle(settleCtx, rootPath, completeCatalogFreshnessWait)
	cancel()
	if ctx.Err() != nil {
		return false, false, ctx.Err()
	}
	after := repochange.Coverage(rootPath)
	if !after.Complete || !watch.SameContinuity(after) || repochange.CurrentEpoch(rootPath) != savedEpoch {
		return true, false, nil
	}
	return false, settled == repochange.SettleQuiet, nil
}

func validateFinishedCandidateRoots(ctx context.Context, finished *finishedCandidateRoots) (stale, unproven bool, err error) {
	if finished == nil {
		return false, false, nil
	}
	for _, fr := range finished.roots {
		if err := ctx.Err(); err != nil {
			return false, false, err
		}
		rootStale, proven, err := checkCandidateWatchFreshness(ctx, fr.rootPath, fr.epoch, fr.continuity,
			repochange.Coverage(fr.rootPath), repochange.SettleRootStatus)
		if err != nil {
			return false, false, err
		}
		if rootStale {
			return true, false, nil
		}
		if !proven {
			unproven = true
		}
	}
	return false, unproven, nil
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
	if progress.finished != nil && len(progress.finished.roots) > 0 {
		stale, unproven, err := validateFinishedCandidateRoots(scanCtx, progress.finished)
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
		if stale {
			report.Issues = append(report.Issues, Issue{Executor: ExecutorCode, Reason: IssueCatalogRefreshing})
			return report, nil
		}
		if unproven {
			appendUnprovenContinuationGap(&report)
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
			progress.finished = appendFinishedCandidateRoot(progress.finished, finishedCandidateRoot{
				rootPath:   gen.rootPath,
				epoch:      progress.Epoch,
				continuity: progress.continuity,
			})
		}
		progress.Selection++
		progress.After, progress.Revision, progress.Instance, progress.Epoch, progress.continuity = "", 0, 0, repochange.Epoch{}, 0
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
			progress.Epoch != epoch {
			// The caller invalidates confirmed declarations as well. Do not splice
			// generations if publication raced the caller's initial snapshot.
			report.Issues = append(report.Issues, Issue{Executor: ExecutorCode, Reason: IssueCatalogRefreshing})
			return false, nil
		}
		if !watch.Complete && (gen.reader.Status.ValidatedAt.IsZero() || time.Since(gen.reader.Status.ValidatedAt) > repochange.CoverageRevalidationInterval) {
			report.Issues = append(report.Issues, Issue{Executor: ExecutorCode, Reason: IssueCatalogRefreshing})
			return false, nil
		}
		stale, provenOrdered, err := checkCandidateWatchFreshness(ctx, gen.rootPath, progress.Epoch, progress.continuity, watch, repochange.SettleRootStatus)
		if err != nil {
			return false, err
		}
		if stale {
			report.Issues = append(report.Issues, Issue{Executor: ExecutorCode, Reason: IssueCatalogRefreshing})
			return false, nil
		}
		if !provenOrdered {
			appendUnprovenContinuationGap(report)
		}
	} else {
		progress.Revision = gen.reader.Status.Revision
		progress.Instance = gen.reader.Status.Instance
		progress.Epoch = epoch
		progress.continuity = 0
		if watch.Complete {
			progress.continuity = watch.Continuity()
		}
	}
	coverage, err := gen.reader.Coverage(ctx)
	if err != nil {
		return false, err
	}
	report.Code.observeCoverage(coverage)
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
			if job, candidate := candidates[entry.Path]; candidate && paths.allowsCode(entry.Path) {
				outcome := scanOneCodeFile(ctx, job, 0, spec)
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
