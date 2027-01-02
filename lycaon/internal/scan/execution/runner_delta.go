package execution

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/pkg/api"
)

// findingDelta is one scan's comparison against its base.
type findingDelta struct {
	BaseSnapshotID string
	Introduced     []api.SecurityFinding
	Fixed          []api.SecurityFinding
	Persisted      int
	// Unread are the files for which the scan leaves open whether a base
	// finding is still there. Such a finding is in none of the above.
	Unread []string
}

// compareWithBase counts a base finding as fixed only where the scan proves it
// gone, as the ledger does.
func (r *Runner) compareWithBase(ctx context.Context, job *api.CodeScan, contract scancatalog.ScannerContract, result *scanoutput.Result, absence scanbase.Absence) *findingDelta {
	if job == nil || result == nil || job.TargetKind != api.ScanTargetPaths || r.Snapshots == nil || !explicitTargets(contract) {
		return nil
	}
	baseID, err := r.runs.BaseSnapshotID(ctx, job.ID)
	if err != nil || baseID == "" {
		return nil
	}
	if absence.Empty() {
		r.recordUnavailableDelta(ctx, job, baseID, "current_scan_incomplete", nil)
		return nil
	}
	base, err := r.Snapshots.Get(ctx, baseID)
	if errors.Is(err, sourcesnapshot.ErrSnapshotNotFound) {
		r.recordUnavailableDelta(ctx, job, baseID, "base_snapshot_missing", nil)
		return nil
	}
	var targets []sourcesnapshot.Entry
	if err == nil {
		targets, err = baseTargets(ctx, r.Snapshots, base, job.TargetPaths, job.DeletedPaths)
	}
	var baseFindings []api.SecurityFinding
	if err == nil {
		baseFindings, err = r.baseFindings(ctx, job, contract, targets)
	}
	if err != nil {
		var unavailable *baseComparisonUnavailable
		if errors.As(err, &unavailable) {
			r.recordUnavailableDelta(ctx, job, baseID, unavailable.reason, unavailable.paths)
		} else if ctx.Err() == nil {
			slog.WarnContext(ctx, "compare scan base", "scan_id", job.ID, "base", baseID, "error", err)
			r.recordUnavailableDelta(ctx, job, baseID, "comparison_failed", nil)
		}
		return nil
	}
	delta := diffFindings(baseFindings, result.Findings, absence)
	delta.BaseSnapshotID = baseID
	r.recordDelta(ctx, job, api.ScanDelta{
		BaseSnapshotID: baseID, Status: "complete",
		Counts:           &api.ScanDeltaCounts{Introduced: len(delta.Introduced), Fixed: len(delta.Fixed), Persisted: delta.Persisted},
		UnavailablePaths: delta.Unread,
	})
	return delta
}

func (r *Runner) recordUnavailableDelta(ctx context.Context, job *api.CodeScan, baseID, reason string, paths []string) {
	r.recordDelta(ctx, job, api.ScanDelta{
		BaseSnapshotID: baseID, Status: "unavailable", UnavailableReason: reason, UnavailablePaths: paths,
	})
}

func (r *Runner) recordDelta(ctx context.Context, job *api.CodeScan, delta api.ScanDelta) {
	if err := r.runs.MarkDelta(ctx, job, delta); err != nil {
		slog.WarnContext(ctx, "record scan delta", "scan_id", job.ID, "error", err)
	}
}

// baseTargets includes deleted paths retained by the base generation.
func baseTargets(ctx context.Context, store *sourcesnapshot.Store, base sourcesnapshot.Snapshot, targetPaths, deletedPaths []string) ([]sourcesnapshot.Entry, error) {
	wanted := scanbase.NormalizeScanPaths(append(append([]string(nil), targetPaths...), deletedPaths...))
	seen := make(map[string]struct{})
	out := make([]sourcesnapshot.Entry, 0, len(wanted))
	for _, root := range base.Roots {
		for _, target := range wanted {
			entries, err := store.EntriesUnder(ctx, base.ID, root.Path, target)
			if err != nil {
				return nil, err
			}
			for _, entry := range entries {
				key := entry.RootPath + "\x00" + entry.Path
				if _, dup := seen[key]; dup {
					continue
				}
				seen[key] = struct{}{}
				out = append(out, entry)
			}
		}
	}
	return out, nil
}

// cacheCurrentFindings retains results while their verified source versions exist.
func (r *Runner) cacheCurrentFindings(ctx context.Context, job *api.CodeScan, contract scancatalog.ScannerContract, result *scanoutput.Result) {
	fingerprint := fileCacheKey(job, contract)
	if r.Snapshots == nil || !explicitTargets(contract) || fingerprint == "" || job.SourceCaptureQuality != string(sourcesnapshot.CaptureExact) {
		return
	}
	if err := r.cacheSnapshotFindings(ctx, job, fingerprint, fileFindingCache(result)); err != nil {
		slog.WarnContext(ctx, "cache current scan findings", "scan_id", job.ID, "error", err)
	}
}

func (r *Runner) cacheSnapshotFindings(ctx context.Context, job *api.CodeScan, fingerprint string, cached map[string][]api.SecurityFinding) error {
	if len(cached) == 0 {
		return nil
	}
	snapshot, err := r.Snapshots.Get(ctx, job.SourceSnapshotID)
	if err != nil {
		return err
	}
	root := snapshotRoot(snapshot, job.CanonicalPath)
	writer := fileFindingCacheWriter{runner: r, fingerprint: fingerprint, cached: cached}
	// A one-file delta reads one manifest entry, even in a repository with millions.
	for rel := range cached {
		entry, found, err := r.Snapshots.Lookup(ctx, job.SourceSnapshotID, root, rel)
		if err != nil {
			return err
		}
		if found {
			if err := writer.add(ctx, entry); err != nil {
				return err
			}
		}
	}
	return writer.flush(ctx)
}

func cacheableResultPaths(result *scanoutput.Result) map[string]bool {
	eligible := result.ReadFiles()
	if len(eligible) == 0 {
		return nil
	}
	for _, finding := range result.Findings {
		if _, single := singleFile(finding); single {
			continue
		}
		// Every participating file is incomplete in a per-file cache.
		scanfindings.VisitFindingLocations(&finding, func(location *api.SecurityFindingLocation) {
			delete(eligible, strings.Trim(location.URI, "/"))
		})
	}
	return eligible
}

func fileFindingCache(result *scanoutput.Result) map[string][]api.SecurityFinding {
	eligible := cacheableResultPaths(result)
	byFile := make(map[string][]api.SecurityFinding, len(eligible))
	for rel := range eligible {
		byFile[rel] = nil
	}
	if result != nil {
		for _, finding := range result.Findings {
			file, single := singleFile(finding)
			if single && eligible[file] {
				byFile[file] = append(byFile[file], finding)
			}
		}
	}
	return byFile
}

// cacheFileFindings never promotes unscanned, moved, or partially covered files.
func (r *Runner) cacheFileFindings(ctx context.Context, fingerprint string, scanned []sourcesnapshot.Entry, result *scanoutput.Result) {
	writer := fileFindingCacheWriter{runner: r, fingerprint: fingerprint, cached: fileFindingCache(result)}
	for _, entry := range scanned {
		if err := writer.add(ctx, entry); err != nil {
			slog.WarnContext(ctx, "cache scan findings", "error", err)
			return
		}
	}
	if err := writer.flush(ctx); err != nil {
		slog.WarnContext(ctx, "cache scan findings", "error", err)
	}
}

type fileFindingCacheWriter struct {
	runner      *Runner
	fingerprint string
	cached      map[string][]api.SecurityFinding
	pending     []scanbase.CachedFileResult
}

func (w *fileFindingCacheWriter) add(ctx context.Context, entry sourcesnapshot.Entry) error {
	findings, eligible := w.cached[entry.Path]
	if w.fingerprint == "" || entry.ContentID() == "" || !eligible {
		return ctx.Err()
	}
	w.pending = append(w.pending, scanbase.CachedFileResult{ContentID: entry.ContentID(), Path: entry.Path, Findings: findings})
	if len(w.pending) >= 256 {
		return w.flush(ctx)
	}
	return ctx.Err()
}

func (w *fileFindingCacheWriter) flush(ctx context.Context) error {
	if len(w.pending) == 0 {
		return ctx.Err()
	}
	err := w.runner.findings.SaveBlobFindings(ctx, w.fingerprint, w.pending, time.Now().UTC())
	w.pending = w.pending[:0]
	return err
}

// singleFile reports the one file a finding's locations name, or the first
// file and false when they span more than one.
func singleFile(finding api.SecurityFinding) (string, bool) {
	file := ""
	single := true
	scanfindings.VisitFindingLocations(&finding, func(location *api.SecurityFindingLocation) {
		uri := strings.Trim(location.URI, "/")
		if file == "" {
			file = uri
		} else if uri != file {
			single = false
		}
	})
	return file, single
}

// diffFindings matches identity first, then rule, file, and message to absorb line movement.
func diffFindings(base, current []api.SecurityFinding, absence scanbase.Absence) *findingDelta {
	out := &findingDelta{}
	baseByID := make(map[string]int, len(base))
	for i, finding := range base {
		baseByID[scanbase.FindingIdentity(finding)] = i
	}
	matchedBase := make(map[int]bool, len(base))
	unmatched := make([]api.SecurityFinding, 0)
	for _, finding := range current {
		if i, ok := baseByID[scanbase.FindingIdentity(finding)]; ok && !matchedBase[i] {
			matchedBase[i] = true
			out.Persisted++
			continue
		}
		unmatched = append(unmatched, finding)
	}
	baseByShape := make(map[string][]int, len(base))
	for i, finding := range base {
		if !matchedBase[i] {
			key := findingShape(finding)
			baseByShape[key] = append(baseByShape[key], i)
		}
	}
	for _, finding := range unmatched {
		key := findingShape(finding)
		if candidates := baseByShape[key]; len(candidates) > 0 {
			matchedBase[candidates[0]] = true
			baseByShape[key] = candidates[1:]
			out.Persisted++
			continue
		}
		out.Introduced = append(out.Introduced, finding)
	}
	for i, finding := range base {
		switch {
		case matchedBase[i]:
		case absence.Proves(finding):
			out.Fixed = append(out.Fixed, finding)
		default:
			out.Unread = append(out.Unread, absence.Unread(finding)...)
		}
	}
	out.Unread = scanbase.UniqueSortedStrings(out.Unread)
	return out
}

// findingShape is a finding without its line: rule, file, and message.
func findingShape(finding api.SecurityFinding) string {
	file, _ := singleFile(finding)
	return strings.Join([]string{strings.TrimSpace(finding.RuleID), file, strings.TrimSpace(finding.Message)}, "\x00")
}

// recordFindingHistoryWithBase records ledger transitions for completed scans. A
// worker's own copy has no history.
func (r *Runner) recordFindingHistoryWithBase(ctx context.Context, job *api.CodeScan, result *scanoutput.Result, worker *scanbase.WorkerSource, baseDelta *findingDelta) {
	if job == nil || job.Status != api.CodeScanStatusComplete || strings.TrimSpace(job.ScannerID) == "" || worker != nil {
		return
	}
	if err := r.ignores.InvalidateIgnoreDigest(ctx, job.CanonicalPath); err != nil {
		slog.WarnContext(ctx, "invalidate scan decisions", "scan_id", job.ID, "error", err)
	}
	history, err := r.findingHistory(ctx, job, scanbase.AbsenceOf(job, job.CoverageStatus, filesReadInFull(job, result)))
	if err != nil {
		slog.WarnContext(ctx, "compare finding history", "scan_id", job.ID, "error", err)
		return
	}
	if err := r.findings.RecordFindingHistory(ctx, job, history, time.Now().UTC()); err != nil {
		slog.WarnContext(ctx, "record finding history", "scan_id", job.ID, "error", err)
		return
	}
	if r.OnDelta != nil && (len(history.Introduced) > 0 || len(history.Fixed) > 0) {
		r.OnDelta(ctx, *job, partitionDeltaAttribution(history.Introduced, history.Fixed, baseDelta))
	}
}

func partitionDeltaAttribution(introduced, fixed []api.SecurityFinding, baseDelta *findingDelta) DeltaAttribution {
	var out DeltaAttribution
	var confirmedIntroduced, confirmedFixed map[string]struct{}
	if baseDelta != nil {
		confirmedIntroduced = make(map[string]struct{}, len(baseDelta.Introduced))
		for _, finding := range baseDelta.Introduced {
			confirmedIntroduced[scanbase.FindingIdentity(finding)] = struct{}{}
		}
		confirmedFixed = make(map[string]struct{}, len(baseDelta.Fixed))
		for _, finding := range baseDelta.Fixed {
			confirmedFixed[scanbase.FindingIdentity(finding)] = struct{}{}
		}
	}
	for _, finding := range introduced {
		if _, ok := confirmedIntroduced[scanbase.FindingIdentity(finding)]; ok {
			out.IntroducedByEdits = append(out.IntroducedByEdits, finding)
		} else {
			out.NewlyRecorded = append(out.NewlyRecorded, finding)
		}
	}
	for _, finding := range fixed {
		if _, ok := confirmedFixed[scanbase.FindingIdentity(finding)]; ok {
			out.FixedByEdits = append(out.FixedByEdits, finding)
		} else {
			out.Cleared = append(out.Cleared, finding)
		}
	}
	return out
}

// filesReadInFull includes deleted files, which hold nothing any more. A
// capture that is not exact cannot say which bytes were read.
func filesReadInFull(job *api.CodeScan, result *scanoutput.Result) map[string]bool {
	if job.SourceCaptureQuality != string(sourcesnapshot.CaptureExact) {
		return nil
	}
	files := result.ReadFiles()
	if files == nil {
		files = make(map[string]bool, len(job.DeletedPaths))
	}
	for _, path := range job.DeletedPaths {
		files[path] = true
	}
	return files
}

// findingHistory sorts one scan's findings against the ledger. Ledger presence
// determines transitions independently of snapshot reuse.
func (r *Runner) findingHistory(ctx context.Context, job *api.CodeScan, absence scanbase.Absence) (scanbase.FindingHistory, error) {
	var history scanbase.FindingHistory
	open, err := r.findings.OpenFindings(ctx, job.CanonicalPath, job.ScannerID)
	if err != nil {
		return history, err
	}
	absent, err := r.findings.AbsentFindings(ctx, job.CanonicalPath, job.ScannerID)
	if err != nil {
		return history, err
	}
	scope := findingHistoryScope(job)
	appeared, missing := diffAgainstOpen(open, job.Findings, scope)
	for _, finding := range appeared {
		if before, ok := absent[scanbase.FindingIdentity(finding)]; ok && !before.Proven {
			history.Returned = append(history.Returned, finding)
		} else {
			history.Introduced = append(history.Introduced, finding)
		}
	}
	if job.TargetKind != api.ScanTargetFull && len(scope) == 0 {
		return history, nil
	}
	for _, finding := range missing {
		if absence.Proves(finding) {
			history.Fixed = append(history.Fixed, finding)
		} else {
			history.Unseen = append(history.Unseen, finding)
		}
	}
	unsettled := make(map[string]api.SecurityFinding)
	for id, before := range absent {
		if before.Unsettled(job) && absence.Proves(before.Finding) {
			unsettled[id] = before.Finding
		}
	}
	_, settled := diffAgainstOpen(unsettled, job.Findings, scope)
	for _, finding := range settled {
		if absent[scanbase.FindingIdentity(finding)].Proven {
			history.Confirmed = append(history.Confirmed, finding)
		} else {
			history.Fixed = append(history.Fixed, finding)
		}
	}
	scanbase.SortFindingsByIdentity(history.Fixed)
	return history, nil
}

// findingHistoryScope limits absence confirmation to scanned and deleted paths.
func findingHistoryScope(job *api.CodeScan) []string {
	if job.TargetKind == api.ScanTargetFull {
		return nil
	}
	return scanbase.NormalizeScanPaths(append(append([]string(nil), job.TargetPaths...), job.DeletedPaths...))
}

// diffAgainstOpen names missing findings only within the scanned scope.
func diffAgainstOpen(open map[string]api.SecurityFinding, current []api.SecurityFinding, scope []string) (introduced, missing []api.SecurityFinding) {
	seen := make(map[string]bool, len(current))
	introduced = make([]api.SecurityFinding, 0, len(current))
	for _, finding := range current {
		id := scanbase.FindingIdentity(finding)
		seen[id] = true
		if _, held := open[id]; !held {
			introduced = append(introduced, finding)
		}
	}
	missing = make([]api.SecurityFinding, 0)
	for id, finding := range open {
		if seen[id] {
			continue
		}
		if len(scope) > 0 && !scanbase.FindingTouchesPaths(finding, scope) {
			continue
		}
		missing = append(missing, finding)
	}
	scanbase.SortFindingsByIdentity(missing)
	return introduced, missing
}
