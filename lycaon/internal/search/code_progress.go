package search

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
)

// candidateRevalidateByteLimit bounds total bytes re-hashed when validating
// earlier pages across a resumed frontier under incomplete watch coverage.
var candidateRevalidateByteLimit int64 = 2 << 20

// CodeProgress is a bounded frontier, not a retained reader or a query job.
// Its caller binds it to the query and root set, and serializes access.
type CodeProgress struct {
	Root      int
	Selection int
	After     string
	Revision  uint64
	Instance  uint64
	Epoch     repochange.Epoch
	watched   bool
	checked   *candidateCheckState
}

type candidateCheckedFile struct {
	rootPath string
	rel      string
	digest   [32]byte
}

type candidateCheckedDir struct {
	rootPath string
	dir      string
	digest   [32]byte
}

type candidateFinishedRoot struct {
	rootPath string
	epoch    repochange.Epoch
	watched  bool
}

// candidateCheckState is an immutable snapshot of prior pages and finished
// roots so CodeProgress remains safely copyable by value (e.g. caller checkpoints).
type candidateCheckState struct {
	finished []candidateFinishedRoot
	dirs     []candidateCheckedDir
	files    []candidateCheckedFile
	bytes    int64
	overflow bool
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
				rootPath: gen.rootPath,
				epoch:    progress.Epoch,
				watched:  progress.watched,
			})
		}
		progress.Selection++
		progress.After, progress.Revision, progress.Instance, progress.Epoch, progress.watched = "", 0, 0, repochange.Epoch{}, false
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
		if progress.Instance != gen.reader.Status.Instance || progress.Revision != gen.reader.Status.Revision || progress.Epoch != epoch {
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
			changed, overflow, err := validateCandidateRootChecks(ctx, progress.checked, gen.rootPath)
			if err != nil {
				return false, err
			}
			if changed {
				report.Issues = append(report.Issues, Issue{Executor: ExecutorCode, Reason: IssueCatalogRefreshing})
				return false, nil
			}
			if overflow {
				appendCandidateBudgetIssue(report)
			}
		}
	} else {
		progress.Revision, progress.Instance, progress.Epoch, progress.watched = gen.reader.Status.Revision, gen.reader.Status.Instance, epoch, watch.Complete
	}
	coverage, err := gen.reader.Coverage(ctx)
	if err != nil {
		return false, err
	}
	report.Code.observeCoverage(coverage)
	recorder := newCandidateCheckRecorder(progress.checked, gen.rootPath, !progress.watched)
	defer func() {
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
			if !progress.watched {
				recorder.recordEntry(entry.Path, paths.allowsCode(entry.Path))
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

func appendCandidateBudgetIssue(report *ExecutorReport) {
	for _, issue := range report.Issues {
		if issue.Executor == ExecutorCode && issue.Reason == IssueSymbolBudget {
			return
		}
	}
	report.Issues = append(report.Issues, Issue{
		Executor: ExecutorCode,
		Reason:   IssueSymbolBudget,
		Limit:    int(candidateRevalidateByteLimit),
	})
}

func appendFinishedCandidateRoot(base *candidateCheckState, finished candidateFinishedRoot) *candidateCheckState {
	next := &candidateCheckState{}
	if base != nil {
		next.finished = append([]candidateFinishedRoot(nil), base.finished...)
		next.dirs = base.dirs
		next.files = base.files
		next.bytes = base.bytes
		next.overflow = base.overflow
	}
	next.finished = append(next.finished, finished)
	return next
}

func validateFinishedCandidateRoots(ctx context.Context, state *candidateCheckState) (changed, overflow bool, err error) {
	if state == nil {
		return false, false, nil
	}
	for _, fr := range state.finished {
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		watch := repochange.Coverage(fr.rootPath)
		if repochange.CurrentEpoch(fr.rootPath) != fr.epoch {
			return true, false, nil
		}
		if fr.watched {
			if !watch.Complete {
				return true, false, nil
			}
			continue
		}
		rootChanged, rootOverflow, err := validateCandidateRootChecks(ctx, state, fr.rootPath)
		if err != nil {
			return false, false, err
		}
		if rootChanged {
			return true, false, nil
		}
		if rootOverflow {
			overflow = true
		}
	}
	return false, overflow, nil
}

func validateCandidateRootChecks(ctx context.Context, state *candidateCheckState, rootPath string) (changed, overflow bool, err error) {
	if state == nil {
		return false, false, nil
	}
	for _, d := range state.dirs {
		if d.rootPath != rootPath {
			continue
		}
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		digest, dirErr := candidateDirDigest(d.rootPath, d.dir)
		if dirErr != nil || digest != d.digest {
			return true, false, nil
		}
	}
	for _, f := range state.files {
		if f.rootPath != rootPath {
			continue
		}
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		digest, _, over, fileErr := candidateFileDigest(f.rootPath, f.rel, candidateRevalidateByteLimit)
		if fileErr != nil || over || digest != f.digest {
			return true, false, nil
		}
	}
	return false, state.overflow, nil
}

type candidateCheckRecorder struct {
	base     *candidateCheckState
	rootPath string
	active   bool
	dirty    bool
	seenDirs map[string]bool
	dirs     []candidateCheckedDir
	files    []candidateCheckedFile
	bytes    int64
	overflow bool
}

func newCandidateCheckRecorder(base *candidateCheckState, rootPath string, active bool) *candidateCheckRecorder {
	r := &candidateCheckRecorder{base: base, rootPath: rootPath, active: active}
	if !active {
		return r
	}
	r.seenDirs = map[string]bool{}
	if base != nil {
		r.bytes = base.bytes
		r.overflow = base.overflow
		for _, d := range base.dirs {
			if d.rootPath == rootPath {
				r.seenDirs[d.dir] = true
			}
		}
	}
	return r
}

func (r *candidateCheckRecorder) recordEntry(rel string, inScope bool) {
	if !r.active {
		return
	}
	dir := path.Dir(rel)
	if !r.seenDirs[dir] {
		r.seenDirs[dir] = true
		if digest, err := candidateDirDigest(r.rootPath, dir); err == nil {
			r.dirs = append(r.dirs, candidateCheckedDir{rootPath: r.rootPath, dir: dir, digest: digest})
			r.dirty = true
		} else {
			r.overflow = true
			r.dirty = true
		}
	}
	if !inScope || r.overflow {
		return
	}
	remaining := candidateRevalidateByteLimit - r.bytes
	if remaining <= 0 {
		r.overflow = true
		r.dirty = true
		return
	}
	digest, n, over, err := candidateFileDigest(r.rootPath, rel, remaining)
	if err != nil || over {
		r.overflow = true
		r.dirty = true
		return
	}
	r.bytes += n
	r.files = append(r.files, candidateCheckedFile{rootPath: r.rootPath, rel: rel, digest: digest})
	r.dirty = true
}

func (r *candidateCheckRecorder) snapshot() *candidateCheckState {
	next := &candidateCheckState{bytes: r.bytes, overflow: r.overflow}
	if r.base != nil {
		next.finished = r.base.finished
		next.dirs = append(append([]candidateCheckedDir(nil), r.base.dirs...), r.dirs...)
		next.files = append(append([]candidateCheckedFile(nil), r.base.files...), r.files...)
	} else {
		next.dirs = r.dirs
		next.files = r.files
	}
	return next
}

func candidateDirDigest(rootPath, dir string) ([32]byte, error) {
	entries, err := os.ReadDir(filepath.Join(rootPath, filepath.FromSlash(dir)))
	if err != nil {
		return [32]byte{}, err
	}
	h := sha256.New()
	var modeBuf [4]byte
	for _, entry := range entries {
		_, _ = h.Write([]byte(entry.Name()))
		_, _ = h.Write([]byte{0})
		binary.LittleEndian.PutUint32(modeBuf[:], uint32(entry.Type()))
		_, _ = h.Write(modeBuf[:])
		_, _ = h.Write([]byte{'\n'})
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum, nil
}

func candidateFileDigest(rootPath, rel string, limit int64) (sum [32]byte, size int64, over bool, err error) {
	f, err := fseffect.OpenRead(fseffect.Location{Root: rootPath, Rel: filepath.FromSlash(rel)})
	if err != nil {
		return [32]byte{}, 0, false, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, limit+1))
	if err != nil {
		return [32]byte{}, 0, false, err
	}
	if n > limit {
		return [32]byte{}, n, true, nil
	}
	h.Sum(sum[:0])
	return sum, n, false, nil
}
