package coordinatorcontrol

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

type ScanSessions interface {
	WorkspaceNotificationIDs(context.Context, string, string) ([]string, error)
}
type ScanEvidenceRuns interface {
	ActiveRunOwnsScanEvidence(context.Context, string) bool
}
type Scans struct {
	Sessions            ScanSessions
	Runtime             *coordinator.Runtime
	Wait                ScanWaitState
	Evidence            ScanEvidenceRuns
	WatchSessions       func(ctx context.Context) ([]string, error)
	OnWatchScanFinished func(ctx context.Context, sessionID string, scan api.CodeScan) error
	// OwedSessions lists the sessions not yet shown the scan's result.
	OwedSessions func(ctx context.Context, scanID string) ([]string, error)
	Owed         *Owed
}

const scanDeltaNoteLimit = 8

type ScanWaitState struct {
	// InFlight reports whether a scan or full pass the session requested is unfinished.
	InFlight func(ctx context.Context, sessionID string) bool
	// Requested reports whether the session asked for the scan.
	Requested func(ctx context.Context, sessionID, scanID string) (bool, error)
}

// Finished tells the watches on a scan and the sessions owed its result that it
// is over, as soon as the store says which they are. The settlement that
// committed before left every bound session an open row.
func (m *Scans) Finished(ctx context.Context, scan api.CodeScan) {
	if m == nil || !scan.Status.IsTerminal() {
		return
	}
	m.Runtime.CoordinatorLoop().Subscriptions.RecordOrHold(ctx, watch.Happening{
		Key: "scan:" + scan.ID,
		Record: func(ctx context.Context) error {
			return errors.Join(m.notifyWatches(ctx, scan), m.askOwed(ctx, scan.ID))
		},
	})
}

func (m *Scans) notifyWatches(ctx context.Context, scan api.CodeScan) error {
	if m.WatchSessions == nil || m.OnWatchScanFinished == nil || m.Wait.Requested == nil {
		return nil
	}
	sessions, err := m.WatchSessions(ctx)
	unread := []error{err}
	for _, sessionID := range sessions {
		requested, err := m.Wait.Requested(ctx, sessionID, scan.ID)
		if err == nil && requested {
			err = m.OnWatchScanFinished(ctx, sessionID, scan)
		}
		unread = append(unread, err)
	}
	return errors.Join(unread...)
}

func (m *Scans) askOwed(ctx context.Context, scanID string) error {
	if m.OwedSessions == nil {
		return nil
	}
	sessions, err := m.OwedSessions(ctx, scanID)
	if err != nil {
		return fmt.Errorf("list sessions owed scan %s: %w", scanID, err)
	}
	for _, sessionID := range sessions {
		m.Owed.Ask(ctx, sessionID)
	}
	return nil
}

// ScanComparison counts what a scan found against the scan before it.
type ScanComparison struct{ New, NewCritical, Resolved int }

// ScanFinishedEnvelope says how the scan ended, what it found and how that
// differs from the scan before, as of the moment the session is told. A
// comparison or a running scan that cannot be read is left out.
func (o *Owed) ScanFinishedEnvelope(ctx context.Context, sessionID string, scan api.CodeScan) anchor.Envelope {
	vars := map[string]any{}
	if scan.Status == api.CodeScanStatusComplete {
		vars["scan_complete"] = true
		vars["scan_partial"] = scan.CoverageStatus.IsIncompleteObservation() || scan.CoverageStatus == api.ScanCoverageUnavailable
		if o.CompareScan != nil {
			compared, err := o.CompareScan(ctx, scan.ID)
			if err != nil {
				slog.WarnContext(ctx, "a finished scan is reported without its comparison", "scan_id", scan.ID, "error", err)
			}
			if compared != nil {
				vars["scan_compared"] = true
				vars["scan_new_count"] = compared.New
				vars["scan_new_critical_count"] = compared.NewCritical
				vars["scan_resolved_count"] = compared.Resolved
			}
		}
	}
	if o.RunningScans != nil {
		running, err := o.RunningScans(ctx, sessionID)
		if err != nil {
			slog.WarnContext(ctx, "a finished scan is reported without the scans still running", "session_id", sessionID, "error", err)
		} else if len(running) > 0 {
			vars["scans_running"] = running
		}
	}
	return anchor.Envelope{
		Subject:           scan.ID,
		ScanID:            scan.ID,
		ScanStatus:        string(scan.Status),
		ScanCategories:    scanCategoriesLabel(scan.Categories),
		ScanFindingsCount: scan.FindingsCount,
		Vars:              vars,
	}
}

func scanCategoriesLabel(categories []api.ScanCategory) string {
	parts := make([]string, 0, len(categories))
	for _, c := range categories {
		if s := strings.TrimSpace(string(c)); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, ", ")
}

type ScanDeltaGroups struct {
	IntroducedByEdits []api.SecurityFinding
	NewlyRecorded     []api.SecurityFinding
	FixedByEdits      []api.SecurityFinding
	Cleared           []api.SecurityFinding
}

func (m *Scans) Delta(ctx context.Context, scan api.CodeScan, delta ScanDeltaGroups) {
	total := len(delta.IntroducedByEdits) + len(delta.NewlyRecorded) + len(delta.FixedByEdits) + len(delta.Cleared)
	if m == nil || m.Sessions == nil || strings.TrimSpace(scan.CanonicalPath) == "" || total == 0 {
		return
	}
	data := map[string]any{
		"scan_id":                           scan.ID,
		"scanner_id":                        scan.ScannerID,
		"introduced_by_edits_count":         len(delta.IntroducedByEdits),
		"introduced_by_edits":               scanDeltaNoteRows(delta.IntroducedByEdits),
		"introduced_by_edits_omitted_count": max(0, len(delta.IntroducedByEdits)-scanDeltaNoteLimit),
		"newly_recorded_count":              len(delta.NewlyRecorded),
		"newly_recorded":                    scanDeltaNoteRows(delta.NewlyRecorded),
		"newly_recorded_omitted_count":      max(0, len(delta.NewlyRecorded)-scanDeltaNoteLimit),
		"fixed_by_edits_count":              len(delta.FixedByEdits),
		"fixed_by_edits":                    scanDeltaNoteRows(delta.FixedByEdits),
		"fixed_by_edits_omitted_count":      max(0, len(delta.FixedByEdits)-scanDeltaNoteLimit),
		"cleared_count":                     len(delta.Cleared),
		"cleared":                           scanDeltaNoteRows(delta.Cleared),
		"cleared_omitted_count":             max(0, len(delta.Cleared)-scanDeltaNoteLimit),
	}
	rt := m.Runtime
	var after string
	for {
		ids, err := m.Sessions.WorkspaceNotificationIDs(ctx, scan.CanonicalPath, after)
		if err != nil || len(ids) == 0 {
			return
		}
		for _, id := range ids {
			if m.Evidence != nil && m.Evidence.ActiveRunOwnsScanEvidence(ctx, id) {
				continue
			}
			rt.Anchors().Emit(ctx, id, anchor.ScanDelta, anchor.Envelope{ScanID: scan.ID, Vars: data})
		}
		after = ids[len(ids)-1]
	}
}
func scanDeltaNoteRows(findings []api.SecurityFinding) []map[string]any {
	rows := make([]map[string]any, 0, min(len(findings), scanDeltaNoteLimit))
	for i, finding := range findings {
		if i >= scanDeltaNoteLimit {
			break
		}
		row := map[string]any{"rule_id": finding.RuleID, "level": string(finding.Level), "message": finding.Message}
		if len(finding.Locations) > 0 {
			row["path"] = finding.Locations[0].URI
			row["line"] = finding.Locations[0].StartLine
		}
		rows = append(rows, row)
	}
	return rows
}
