package cadence

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/project"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/pkg/api"
)

// SecurityOverview reports the project baseline, full passes, and scanner readiness.
// projectPaths lists every attached folder of the project.
func (c *Service) SecurityOverview(ctx context.Context, projectDir string, labels map[string]string, projectPaths []string) (api.SecurityOverview, error) {
	return buildSecurityOverview(ctx, c, projectDir, labels, projectPaths)
}

func buildSecurityOverview(ctx context.Context, c *Service, projectDir string, labels map[string]string, projectPaths []string) (api.SecurityOverview, error) {
	out := api.SecurityOverview{Enabled: securityOn(c), Scanners: []api.SecurityScannerState{}}
	if !configured(c) {
		return out, nil
	}
	canonical, err := scanbase.CanonicalPath(projectDir)
	if err != nil {
		return out, err
	}
	allowedPaths := []string{canonical}
	for _, p := range projectPaths {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		cp, err := scanbase.CanonicalPath(trimmed)
		if err != nil {
			if errors.Is(err, project.ErrPathNotFound) || errors.Is(err, os.ErrNotExist) {
				allowedPaths = append(allowedPaths, filepath.Clean(trimmed))
				continue
			}
			return out, err
		}
		allowedPaths = append(allowedPaths, cp)
	}
	reconcileUnavailable(ctx, c)
	series, err := c.series.ListSeriesForPath(ctx, canonical)
	if err != nil {
		return out, err
	}
	byScanner := make(map[string]scanbase.SeriesRow, len(series))
	for _, row := range series {
		byScanner[row.ScannerID] = row
	}
	open, err := c.reads.OpenScansForPath(ctx, canonical)
	if err != nil {
		return out, err
	}
	activeScanners := make(map[string]bool, len(open))
	for _, scan := range open {
		activeScanners[scan.ScannerID] = true
	}
	passes, err := c.fullPasses.FullPassesForProjectFolder(ctx, canonical, allowedPaths)
	if err != nil {
		return out, err
	}
	running, last := currentFullPasses(passes)
	if running != nil {
		wire := running.Wire()
		out.Running = &wire
	}
	if last != nil {
		wire := last.Wire()
		out.LastFull = &wire
	}
	selected := scanbase.SelectedScanners(ctx, c.Registry, canonical).Scanners(func(cause *scancatalog.UnreadSelectionError) {
		out.SelectionUnread = cause.Error()
	})
	executions := make(map[string]string)
	baselineID := ""
	for _, meta := range selected {
		state := api.SecurityScannerState{
			ID: meta.ID, Label: scannerLabel(meta, labels), Categories: append([]api.ScanCategory(nil), meta.Categories...),
			Available: true, Running: activeScanners[meta.ID],
		}
		// Availability and execution identity share one contract resolution.
		execution := ""
		if contract, err := scanbase.SelectedScannerContract(ctx, c.Registry, canonical, meta.ID, meta.Categories...); err != nil {
			state.Available, state.Unavailable = false, err.Error()
		} else if _, fingerprint, err := scancatalog.ExecutionManifest(contract); err != nil {
			state.Available, state.Unavailable = false, err.Error()
		} else {
			execution = fingerprint
		}
		if row, ok := byScanner[meta.ID]; ok {
			if baselineID == "" {
				baselineID = row.LastCoveredSnapshotID
			}
			applySeriesReadiness(&state, row, execution)
			if !state.Available {
				execution = ""
			}
		}
		state.LastFullAt = lastFullAt(passes, canonical, meta.ID)
		out.Scanners = append(out.Scanners, state)
		executions[meta.ID] = execution
	}
	out.Coverage = overviewCoverage(canonical, last, out.Scanners, executions)
	sort.Slice(out.Scanners, func(i, j int) bool { return out.Scanners[i].ID < out.Scanners[j].ID })
	if store := c.Coordinator.SnapshotStore(); store != nil && baselineID != "" {
		if snapshot, err := store.Get(ctx, baselineID); err == nil {
			out.Baseline = &api.SecurityBaseline{
				SnapshotID: snapshot.ID, CreatedAt: snapshot.CreatedAt, FileCount: snapshot.FileCount,
				UnobservedDirectories: len(snapshot.Unobserved()),
			}
		}
	}
	if out.Baseline != nil {
		since := out.Baseline.CreatedAt
		if out.LastFull != nil && out.LastFull.CompletedAt != nil && out.LastFull.CompletedAt.After(since) {
			since = *out.LastFull.CompletedAt
		}
		introduced, fixed, err := c.findings.FindingChangesSince(ctx, canonical, since)
		if err == nil {
			out.IntroducedSinceBaseline = introduced
			out.FixedSinceBaseline = fixed
		}
	}
	return out, nil
}

// applySeriesReadiness compares covered and current execution identities.
func applySeriesReadiness(state *api.SecurityScannerState, row scanbase.SeriesRow, currentExecution string) {
	state.Watching = true
	if row.Unavailable() {
		state.Available = false
		if state.Unavailable == "" {
			state.Unavailable = row.UnavailableDetail
		}
	}
	if !row.LastCompletedAt.IsZero() {
		at := row.LastCompletedAt
		state.LastCompletedAt = &at
	}
	covered := strings.TrimSpace(row.LastCoveredExecutionFingerprint)
	current := strings.TrimSpace(currentExecution)
	// Supersession requires both execution identities.
	state.PassSuperseded = covered != "" && current != "" && covered != current
}

// currentFullPasses selects the newest unfinished and newest finished passes.
func currentFullPasses(passes []scanbase.FullPass) (running, last *scanbase.FullPass) {
	for i := range passes {
		if passes[i].Finished() {
			if last == nil {
				last = &passes[i]
			}
		} else if running == nil {
			running = &passes[i]
		}
	}
	return running, last
}

// Coverage follows the current scanner selection and execution identities.
func overviewCoverage(canonical string, last *scanbase.FullPass, scanners []api.SecurityScannerState, executions map[string]string) api.ScanCoverageStatus {
	if last == nil {
		return api.ScanCoveragePartial
	}
	available := 0
	covered := 0
	for _, scanner := range scanners {
		if !scanner.Available {
			continue
		}
		available++
		member, ok := last.Member(canonical, scanner.ID)
		if !ok || member.Scan == nil || member.Scan.Status != api.CodeScanStatusComplete {
			continue
		}
		current := executions[scanner.ID]
		if current != "" && member.Scan.ExecutionFingerprint == current {
			covered++
		}
	}
	lastCoverage := last.Coverage()
	if available == 0 || lastCoverage == api.ScanCoverageUnavailable {
		return api.ScanCoverageUnavailable
	}
	if covered != len(scanners) {
		return api.ScanCoveragePartial
	}
	return lastCoverage
}

// lastFullAt is when the scanner last completed a full pass for canonical.
func lastFullAt(passes []scanbase.FullPass, canonical, scannerID string) *time.Time {
	var latest *time.Time
	for _, pass := range passes {
		member, ok := pass.Member(canonical, scannerID)
		if !ok || member.Scan == nil || member.Scan.Status != api.CodeScanStatusComplete || member.Scan.CompletedAt == nil {
			continue
		}
		if latest == nil || member.Scan.CompletedAt.After(*latest) {
			at := *member.Scan.CompletedAt
			latest = &at
		}
	}
	return latest
}

func scannerLabel(meta scanbase.ScannerMeta, labels map[string]string) string {
	if label := strings.TrimSpace(labels[meta.ID]); label != "" {
		return label
	}
	if name := strings.TrimSpace(meta.Name); name != "" {
		return name
	}
	return meta.ID
}
