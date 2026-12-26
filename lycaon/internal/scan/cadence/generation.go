package cadence

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/pkg/api"
)

type dispatchExecution struct {
	Manifest    api.ScanExecutionManifest
	Fingerprint string
}

func (d rootDispatcher) dispatchExecutions(ctx context.Context, canonical string, claimed []scanbase.SeriesRow) (map[string]dispatchExecution, map[string]error) {
	executions := make(map[string]dispatchExecution, len(claimed))
	failures := make(map[string]error)
	admission := fullPassAdmission(d)
	for _, row := range claimed {
		execution, err := admission.resolveExecution(ctx, canonical, row)
		if err != nil {
			failures[row.ScannerID] = err
			continue
		}
		executions[row.ScannerID] = execution
	}
	return executions, failures
}

// dispatchTargetSelections chooses full scans for pass members and deltas
// for automatic scans. Scanners without a base record one, and also scan any
// writes observed before that first baseline.
func (d rootDispatcher) dispatchTargetSelections(ctx context.Context, claimed []scanbase.SeriesRow, snapshot sourcesnapshot.Snapshot, executions map[string]dispatchExecution) (map[string]dispatchSelection, error) {
	out := make(map[string]dispatchSelection, len(claimed))
	store := d.c.Coordinator.SnapshotStore()
	generations := make(map[string]scanbase.SourceGeneration)
	for _, row := range claimed {
		if _, captured := executions[row.ScannerID]; !captured {
			continue
		}
		if row.DispatchPassID != "" {
			selection := scanbase.FullTargetSelection(snapshot)
			out[row.ScannerID] = dispatchSelection{target: &selection}
			continue
		}
		if store == nil || row.LastCoveredSnapshotID == "" {
			selection, err := baselineSelection(ctx, store, snapshot, row.DispatchPaths)
			if err != nil {
				return nil, err
			}
			out[row.ScannerID] = selection
			continue
		}
		// Execution changes preserve the source baseline for exact deltas.
		// Coverage marks prior findings stale until a full scan refreshes them.
		generation, diffed := generations[row.LastCoveredSnapshotID]
		if !diffed {
			previous, err := store.Get(ctx, row.LastCoveredSnapshotID)
			if errors.Is(err, sourcesnapshot.ErrSnapshotNotFound) {
				selection, selErr := baselineSelection(ctx, store, snapshot, row.DispatchPaths)
				if selErr != nil {
					return nil, selErr
				}
				out[row.ScannerID] = selection
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("load prior source generation: %w", err)
			}
			if generation, err = scanbase.DiffSourceGenerations(ctx, store, previous, snapshot); err != nil {
				return nil, err
			}
			generations[row.LastCoveredSnapshotID] = generation
		}
		if len(generation.UpsertedPaths) == 0 && len(generation.DeletedPaths) == 0 {
			out[row.ScannerID] = dispatchSelection{}
			continue
		}
		selection := scanbase.GenerationTargetSelection(generation)
		out[row.ScannerID] = dispatchSelection{target: &selection}
	}
	return out, nil
}

// baselineSelection records only a baseline when no writes were observed before
// it, or targets the observed paths in the baseline generation so they are not
// dropped without being scanned.
func baselineSelection(ctx context.Context, store *sourcesnapshot.Store, snapshot sourcesnapshot.Snapshot, recordedPaths []string) (dispatchSelection, error) {
	paths := scanbase.NormalizeScanPaths(recordedPaths)
	if store == nil || len(paths) == 0 {
		return dispatchSelection{baseline: true}, nil
	}
	var live, deleted []string
	for _, target := range paths {
		held := false
		for _, root := range snapshot.Roots {
			ok, err := store.HasPath(ctx, snapshot.ID, root.Path, target)
			if err != nil {
				return dispatchSelection{}, fmt.Errorf("check recorded scan target %q: %w", target, err)
			}
			if ok {
				held = true
				break
			}
		}
		if held {
			live = append(live, target)
		} else {
			deleted = append(deleted, target)
		}
	}
	if len(live) == 0 && len(deleted) == 0 {
		return dispatchSelection{baseline: true}, nil
	}
	selection := scanbase.TargetSelection{
		Kind:           api.ScanTargetPaths,
		Paths:          live,
		DeletedPaths:   deleted,
		CaptureQuality: string(snapshot.Quality),
		AdmissionMode:  string(snapshot.AdmissionMode),
	}
	return dispatchSelection{target: &selection}, nil
}

// A nil target with baseline set records a delta base without running a scanner.
type dispatchSelection struct {
	target   *scanbase.TargetSelection
	baseline bool
}

func splitSelections(claimed []scanbase.SeriesRow, selections map[string]dispatchSelection) (unchanged, baselined, dispatching []scanbase.SeriesRow) {
	for _, row := range claimed {
		selection, decided := selections[row.ScannerID]
		switch {
		case !decided:
			// No execution identity; the enqueue loop releases it with the reason.
			dispatching = append(dispatching, row)
		case selection.baseline:
			baselined = append(baselined, row)
		case selection.target == nil:
			unchanged = append(unchanged, row)
		default:
			dispatching = append(dispatching, row)
		}
	}
	return unchanged, baselined, dispatching
}

func (b claimBook) finishBaselineDispatches(ctx context.Context, rows []scanbase.SeriesRow, snapshot sourcesnapshot.Snapshot, executions map[string]dispatchExecution) {
	b.c.mu.Lock()
	defer b.c.mu.Unlock()
	planner := seriesPlanner(b)
	for _, frozen := range rows {
		row, err := b.c.series.GetSeries(ctx, frozen.CanonicalPath, frozen.ScannerID)
		if err != nil || row == nil || row.DispatchToken != frozen.DispatchToken {
			continue
		}
		releaseClaim(row)
		row.ConsecutiveFailures = 0
		row.ClearUnavailable()
		row.LastCoveredSnapshotID = snapshot.ID
		row.LastCoveredExecutionFingerprint = executions[row.ScannerID].Fingerprint
		row.LastFileCount = snapshot.FileCount
		planner.rearmHeldDesireLocked(row)
		if err := planner.storeLocked(ctx, row); err != nil {
			slog.WarnContext(ctx, "record scan series base", "scanner_id", row.ScannerID, "error", err)
		}
	}
}

func assessmentTarget(snapshot sourcesnapshot.Snapshot, rows []scanbase.SeriesRow, selections map[string]dispatchSelection) scanbase.TargetSelection {
	union := scanbase.TargetSelection{
		Kind: api.ScanTargetPaths, CaptureQuality: string(snapshot.Quality), AdmissionMode: string(snapshot.AdmissionMode),
	}
	for _, row := range rows {
		selection := selections[row.ScannerID].target
		if selection == nil {
			continue
		}
		union.Paths = unionSorted(union.Paths, selection.Paths)
		union.DeletedPaths = unionSorted(union.DeletedPaths, selection.DeletedPaths)
	}
	return union
}

func targetSummary(claimed []scanbase.SeriesRow, selections map[string]dispatchSelection) string {
	parts := make([]string, 0, len(claimed))
	for _, row := range claimed {
		selection := selections[row.ScannerID].target
		if selection == nil {
			continue
		}
		if selection.Kind == api.ScanTargetFull {
			parts = append(parts, row.ScannerID+":full")
			continue
		}
		parts = append(parts, fmt.Sprintf("%s:paths(%d+%d)", row.ScannerID, len(selection.Paths), len(selection.DeletedPaths)))
	}
	return strings.Join(parts, ",")
}

func (b claimBook) finishNoopDispatches(ctx context.Context, claimed []scanbase.SeriesRow) {
	b.c.mu.Lock()
	defer b.c.mu.Unlock()
	planner := seriesPlanner(b)
	for _, frozen := range claimed {
		row, err := b.c.series.GetSeries(ctx, frozen.CanonicalPath, frozen.ScannerID)
		if err != nil || row == nil || row.DispatchToken != frozen.DispatchToken {
			continue
		}
		releaseClaim(row)
		row.ConsecutiveFailures = 0
		row.ClearUnavailable()
		planner.rearmHeldDesireLocked(row)
		if err := planner.storeLocked(ctx, row); err != nil {
			slog.WarnContext(ctx, "settle unchanged scan generation", "scanner_id", row.ScannerID, "error", err)
		}
	}
}
