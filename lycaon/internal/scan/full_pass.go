package scan

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// recentFullPasses bounds how many of a root's passes one read considers.
const recentFullPasses = 16

// Full-pass members dispatch together to read one source generation.
type FullPass struct {
	ID            string
	CanonicalPath string
	Trigger       api.ScanTrigger
	RequestedAt   time.Time
	// StartedAt is zero until the members are dispatched.
	StartedAt       time.Time
	StartOrder      int64
	SelectionUnread string
	Members         []FullPassMember
	RequiredRoots   []RequiredRoot
}

type FullPassMember struct {
	CanonicalPath string
	ScannerID     string
	Phase         api.FullPassMemberPhase
	Scan          *api.CodeScan
}

func (p FullPass) Started() bool { return !p.StartedAt.IsZero() }

// Finished reports that no member waits and every started member's scan is terminal.
func (p FullPass) Finished() bool {
	for _, member := range p.Members {
		switch member.Phase {
		case api.FullPassMemberWaitingForScanner, api.FullPassMemberWaitingForPass:
			return false
		case api.FullPassMemberStarted:
			if member.Scan == nil || !StatusTerminal(member.Scan.Status) {
				return false
			}
		case api.FullPassMemberNotStarted:
		}
	}
	return true
}

func (p FullPass) Covers(wanted []FullPassTarget) bool {
	runs := make(map[FullPassTarget]bool, len(p.Members))
	for _, member := range p.Members {
		path := member.CanonicalPath
		if path == "" {
			path = p.CanonicalPath
		}
		runs[FullPassTarget{CanonicalPath: path, ScannerID: member.ScannerID}] = member.Phase != api.FullPassMemberNotStarted
	}
	for _, target := range wanted {
		if !runs[target] {
			return false
		}
	}
	return true
}

func (p FullPass) ScannerIDs() []string {
	out := make([]string, 0, len(p.Members))
	for _, member := range p.Members {
		out = append(out, member.ScannerID)
	}
	return out
}

func (p FullPass) ScanIDs() []string {
	out := make([]string, 0, len(p.Members))
	for _, member := range p.Members {
		if member.Scan != nil {
			out = append(out, member.Scan.ID)
		}
	}
	return out
}

// completedAt is the last member completion, or when the pass settled
// without any member running.
func (p FullPass) completedAt() *time.Time {
	var latest *time.Time
	for _, member := range p.Members {
		if member.Scan == nil || member.Scan.CompletedAt == nil {
			continue
		}
		if latest == nil || member.Scan.CompletedAt.After(*latest) {
			at := *member.Scan.CompletedAt
			latest = &at
		}
	}
	at := p.StartedAt
	if at.IsZero() {
		at = p.RequestedAt
	}
	if latest != nil && latest.After(at) {
		return latest
	}
	return &at
}

func (p FullPass) Wire() api.SecurityFullPass {
	out := api.SecurityFullPass{
		AssessmentID: p.ID, RequestedAt: p.RequestedAt, Trigger: p.Trigger,
		SelectionUnread: p.SelectionUnread,
		Members:         make([]api.SecurityFullPassMember, 0, len(p.Members)),
	}
	if p.Started() {
		at := p.StartedAt
		out.StartedAt = &at
	}
	for _, member := range p.Members {
		out.Members = append(out.Members, api.SecurityFullPassMember{
			ScannerID: member.ScannerID, Phase: member.Phase, Scan: member.Scan,
		})
	}
	if p.Finished() {
		out.CompletedAt = p.completedAt()
		out.CoverageStatus = p.Coverage()
	}
	return out
}

// Coverage reports the pass's overall coverage, capping at partial when any
// required root lacked a scanner for a requested category.
func (p FullPass) Coverage() api.ScanCoverageStatus {
	cov := passCoverage(p.Members)
	for _, root := range p.RequiredRoots {
		if len(root.MissingCategories) > 0 {
			if coverageRank(cov) > coverageRank(api.ScanCoveragePartial) {
				return api.ScanCoveragePartial
			}
			break
		}
	}
	return cov
}

// EstablishesAuthority reports whether the pass finished with authoritative
// coverage across every required root and scanner.
func (p FullPass) EstablishesAuthority() bool {
	return p.Finished() && p.Coverage().IsEstablishesAbsence()
}

// Member returns the pass member for (canonicalPath, scannerID), if present.
func (p FullPass) Member(canonicalPath, scannerID string) (FullPassMember, bool) {
	for _, member := range p.Members {
		if member.ScannerID != scannerID {
			continue
		}
		path := member.CanonicalPath
		if path == "" {
			path = p.CanonicalPath
		}
		if canonicalPath != "" && path != canonicalPath {
			continue
		}
		return member, true
	}
	return FullPassMember{}, false
}

// Any incomplete member limits coverage, including scanners that never started.
func passCoverage(members []FullPassMember) api.ScanCoverageStatus {
	out := api.ScanCoverageComplete
	established := false
	for _, member := range members {
		coverage := api.ScanCoveragePartial
		if scan := member.Scan; scan != nil && scan.Status == api.CodeScanStatusComplete && CoverageUsable(scan.CoverageStatus) {
			coverage = scan.CoverageStatus
			established = true
		}
		if coverageRank(coverage) < coverageRank(out) {
			out = coverage
		}
	}
	if !established {
		return api.ScanCoverageUnavailable
	}
	return out
}

// FullPassObligationState is the single answer per (pass, folder, scanner) for
// whether a full pass still owes a scanner a scan on a folder.
type FullPassObligationState string

const (
	// FullPassObligationNotStarted means the pass has not started on this folder
	// yet and still owes this scanner a scan here.
	FullPassObligationNotStarted FullPassObligationState = "not_started"
	// FullPassObligationPutBack means the pass has already started on this folder,
	// and this scanner's claim is still held on scan_series (put back or in flight).
	FullPassObligationPutBack FullPassObligationState = "put_back"
	// FullPassObligationDone means this scanner finished its scan for the pass on
	// this folder, became unavailable, or left the pass.
	FullPassObligationDone FullPassObligationState = "done"
	// FullPassObligationCorrupt means the pass's stored targets could not be read.
	FullPassObligationCorrupt FullPassObligationState = "corrupt"
)

// FullPassMemberObligation is one owed (pass, folder, scanner) entry from the
// unified full-pass obligation query.
type FullPassMemberObligation struct {
	PassID        string
	CanonicalPath string
	ScannerID     string
	Trigger       api.ScanTrigger
	State         FullPassObligationState
	CorruptErr    error
}

// Progress comes from the bound scan or the single (pass, folder, scanner) obligation answer.
func fullPassMemberPhase(passID string, scan *api.CodeScan, series SeriesRow, obligation FullPassObligationState, busy bool) api.FullPassMemberPhase {
	switch {
	case scan != nil:
		return api.FullPassMemberStarted
	case obligation != FullPassObligationNotStarted && obligation != FullPassObligationPutBack:
		return api.FullPassMemberNotStarted
	case series.DispatchPassID == passID:
		return api.FullPassMemberWaitingForPass
	case busy || series.DispatchToken != "":
		return api.FullPassMemberWaitingForScanner
	default:
		return api.FullPassMemberWaitingForPass
	}
}

// MemberObligations answers, per (pass, folder, scanner), which scanners are
// still owed a scan (put-back claims first, then not-yet-started passes oldest
// first). Unreadable stored targets are returned explicitly with CorruptErr.
func (s *FullPassStore) MemberObligations(ctx context.Context, passID, canonicalPath, sessionID string) ([]FullPassMemberObligation, error) {
	if s == nil || s.tx.db == nil {
		return nil, nil
	}
	return s.memberObligationsWith(ctx, s.tx.queries, passID, canonicalPath, sessionID)
}

func (s *FullPassStore) memberObligationsWith(ctx context.Context, queries *db.Queries, passID, canonicalPath, sessionID string) ([]FullPassMemberObligation, error) {
	return listFullPassMemberObligations(ctx, queries, s.series, passID, canonicalPath, sessionID)
}

func listFullPassMemberObligations(ctx context.Context, queries *db.Queries, seriesStore *SeriesStore, passID, canonicalPath, sessionID string) ([]FullPassMemberObligation, error) {
	rows, err := queries.ListFullPassMemberObligations(ctx, db.ListFullPassMemberObligationsParams{
		PassID:        strings.TrimSpace(passID),
		CanonicalPath: strings.TrimSpace(canonicalPath),
		SessionID:     strings.TrimSpace(sessionID),
	})
	if err != nil {
		return nil, err
	}
	validated := make(map[string]error)
	corruptEmitted := make(map[string]bool)
	out := make([]FullPassMemberObligation, 0, len(rows))
	for _, row := range rows {
		corruptErr, checked := validated[row.PassID]
		if !checked {
			corruptErr = validateStoredPassTargets(row.PassID, row.ScannersJson, row.RequiredRootsJson)
			validated[row.PassID] = corruptErr
		}
		if row.ObligationState == string(FullPassObligationCorrupt) || corruptErr != nil {
			if corruptEmitted[row.PassID] {
				continue
			}
			corruptEmitted[row.PassID] = true
			if corruptErr == nil {
				corruptErr = fmt.Errorf("%w: pass %s: unreadable stored targets", ErrCorruptPassRoots, row.PassID)
			}
			out = append(out, FullPassMemberObligation{
				PassID:        row.PassID,
				CanonicalPath: row.CanonicalPath,
				ScannerID:     row.ScannerID,
				Trigger:       api.ScanTrigger(row.Trigger),
				State:         FullPassObligationCorrupt,
				CorruptErr:    corruptErr,
			})
			continue
		}
		if row.ObligationState == string(FullPassObligationNotStarted) && seriesStore.isUnavailable(row.CanonicalPath, row.ScannerID) {
			continue
		}
		out = append(out, FullPassMemberObligation{
			PassID:        row.PassID,
			CanonicalPath: row.CanonicalPath,
			ScannerID:     row.ScannerID,
			Trigger:       api.ScanTrigger(row.Trigger),
			State:         FullPassObligationState(row.ObligationState),
		})
	}
	return out, nil
}

func validateStoredPassTargets(passID, scannersJSON, requiredRootsJSON string) error {
	var scanners []string
	if err := json.Unmarshal([]byte(scannersJSON), &scanners); err != nil {
		return fmt.Errorf("%w: pass %s scanners: %w", ErrCorruptPassRoots, passID, err)
	}
	if _, err := parseRequiredRoots(passID, requiredRootsJSON); err != nil {
		return err
	}
	return nil
}

// OwedFullPass names one open pass that still owes canonicalPath scans and the
// scanners it still owes there (or CorruptErr if its stored targets cannot be read).
type OwedFullPass struct {
	ID         string
	Trigger    api.ScanTrigger
	Scanners   []string
	CorruptErr error
}

// OwedPassesForPath returns the open passes that still owe canonicalPath a scan,
// put-back claims first and then oldest unstarted passes first. Corrupt passes
// are returned explicitly with CorruptErr so callers can release their rows.
func (s *FullPassStore) OwedPassesForPath(ctx context.Context, canonicalPath string) ([]OwedFullPass, error) {
	if s == nil || s.tx.db == nil || strings.TrimSpace(canonicalPath) == "" {
		return nil, nil
	}
	obligations, err := s.MemberObligations(ctx, "", canonicalPath, "")
	if err != nil {
		return nil, err
	}
	byID := make(map[string]int, len(obligations))
	out := make([]OwedFullPass, 0, len(obligations))
	for _, ob := range obligations {
		if idx, seen := byID[ob.PassID]; seen {
			if ob.ScannerID != "" && !slices.Contains(out[idx].Scanners, ob.ScannerID) {
				out[idx].Scanners = append(out[idx].Scanners, ob.ScannerID)
			}
			continue
		}
		byID[ob.PassID] = len(out)
		entry := OwedFullPass{
			ID:         ob.PassID,
			Trigger:    ob.Trigger,
			CorruptErr: ob.CorruptErr,
		}
		if ob.CorruptErr == nil && ob.ScannerID != "" {
			entry.Scanners = []string{ob.ScannerID}
		}
		out = append(out, entry)
	}
	return out, nil
}

// PassOwesOnPath reports whether passID still owes any scanner a scan on canonicalPath.
func (s *FullPassStore) PassOwesOnPath(ctx context.Context, passID, canonicalPath string) (bool, error) {
	if s == nil || s.tx.db == nil || strings.TrimSpace(passID) == "" || strings.TrimSpace(canonicalPath) == "" {
		return false, nil
	}
	obligations, err := s.MemberObligations(ctx, passID, canonicalPath, "")
	if err != nil {
		return false, err
	}
	for _, ob := range obligations {
		if ob.State == FullPassObligationNotStarted || ob.State == FullPassObligationPutBack {
			return true, nil
		}
	}
	return false, nil
}

type FullPassDraft struct {
	ID            string
	CanonicalPath string
	Scanners      []string
	Trigger       api.ScanTrigger
	RequestedAt   time.Time
	RequiredRoots []RequiredRoot
	StartOrder    int64
}

func (s *FullPassStore) InsertFullPass(ctx context.Context, draft FullPassDraft) error {
	scannersJSON, err := literaljson.Marshal(UniqueSortedStrings(draft.Scanners))
	if err != nil {
		return err
	}
	roots, err := ValidateRequiredRoots(draft.RequiredRoots)
	if err != nil {
		return err
	}
	rootsJSON, err := literaljson.Marshal(roots)
	if err != nil {
		return err
	}
	return s.tx.inTx(ctx, func(qtx *db.Queries, _ *sql.Tx) error {
		if err := qtx.InsertFullPass(ctx, db.InsertFullPassParams{
			ID: draft.ID, CanonicalPath: draft.CanonicalPath, ScannersJson: string(scannersJSON),
			Trigger: string(draft.Trigger), RequestedAt: timelayout.Format(draft.RequestedAt.UTC()),
		}); err != nil {
			return err
		}
		startOrder := draft.StartOrder
		if startOrder <= 0 {
			if startOrder, err = qtx.NextFullPassStartOrder(ctx); err != nil {
				return err
			}
		}
		return qtx.SetFullPassStart(ctx, db.SetFullPassStartParams{
			RequiredRootsJson: string(rootsJSON), StartOrder: startOrder, ID: draft.ID,
		})
	})
}

func (s *FullPassStore) ReadFullPassRequest(ctx context.Context, id string) (FullPassDraft, error) {
	row, err := s.tx.queries.GetFullPass(ctx, id)
	if err != nil {
		return FullPassDraft{}, fmt.Errorf("read full pass %s: %w", id, err)
	}
	var scanners []string
	if err := json.Unmarshal([]byte(row.ScannersJson), &scanners); err != nil {
		return FullPassDraft{}, fmt.Errorf("full pass %s scanners: %w", id, err)
	}
	requestedAt, err := db.ParseTime(row.RequestedAt)
	if err != nil {
		return FullPassDraft{}, fmt.Errorf("full pass %s request time: %w", id, err)
	}
	return FullPassDraft{
		ID: row.ID, CanonicalPath: row.CanonicalPath, Scanners: scanners,
		Trigger: api.ScanTrigger(row.Trigger), RequestedAt: requestedAt, StartOrder: row.StartOrder,
	}, nil
}

// WidenFullPass sets a pass's scanners and frozen root targets together while
// it has not started; returns false once it has started.
func (s *FullPassStore) WidenFullPass(ctx context.Context, id string, scanners []string, requiredRoots []RequiredRoot) (bool, error) {
	scannersJSON, err := literaljson.Marshal(UniqueSortedStrings(scanners))
	if err != nil {
		return false, err
	}
	rootsJSON := "[]"
	if len(requiredRoots) > 0 {
		validated, err := ValidateRequiredRoots(requiredRoots)
		if err != nil {
			return false, err
		}
		raw, err := literaljson.Marshal(validated)
		if err != nil {
			return false, err
		}
		rootsJSON = string(raw)
	}
	changed, err := s.tx.queries.WidenFullPass(ctx, db.WidenFullPassParams{
		ScannersJson:      string(scannersJSON),
		RequiredRootsJson: rootsJSON,
		ID:                id,
	})
	return changed > 0, err
}

func (s *FullPassStore) MarkFullPassStarted(ctx context.Context, id string, at time.Time) error {
	_, err := s.tx.queries.MarkFullPassStarted(ctx, db.MarkFullPassStartedParams{StartedAt: timelayout.Format(at.UTC()), ID: id})
	return err
}

// Requesters joining a running pass inherit its existing evidence bindings.
func (s *FullPassStore) BindFullPassRequester(ctx context.Context, passID string, bind FullScanContext) error {
	sessionID := strings.TrimSpace(bind.SessionID)
	workflowRunID := strings.TrimSpace(bind.WorkflowRunID)
	if sessionID == "" && workflowRunID == "" {
		return nil
	}
	return s.tx.inTx(ctx, func(qtx *db.Queries, tx *sql.Tx) error {
		now := time.Now().UTC()
		if bind.RequestID != "" {
			if err := qtx.StartScanRequestAsPass(ctx, db.StartScanRequestAsPassParams{PassID: passID, ID: bind.RequestID}); err != nil {
				return err
			}
		}
		if sessionID != "" {
			if err := qtx.BindFullPassSession(ctx, db.BindFullPassSessionParams{
				PassID: passID, SessionID: sessionID, CreatedAt: timelayout.Format(now),
			}); err != nil {
				return err
			}
		}
		if workflowRunID != "" {
			if err := qtx.BindFullPassWorkflowRun(ctx, db.BindFullPassWorkflowRunParams{
				PassID: passID, WorkflowRunID: workflowRunID, CreatedAt: timelayout.Format(now),
			}); err != nil {
				return err
			}
			if bind.WorkflowEntryID > 0 {
				if err := qtx.BindFullPassWorkflowEntry(ctx, db.BindFullPassWorkflowEntryParams{
					PassID: passID, WorkflowRunID: workflowRunID, WorkflowEntryID: bind.WorkflowEntryID, CreatedAt: timelayout.Format(now),
				}); err != nil {
					return err
				}
			}
		}
		scans, err := qtx.ListFullPassScans(ctx, passID)
		if err != nil {
			return err
		}
		for _, scan := range scans {
			changed, err := bindScanContextsTx(ctx, qtx, tx, scan.ID, "", workflowRunID, sessionID, now)
			if err != nil {
				return err
			}
			if changed {
				if err := s.tx.emitScanTx(ctx, tx, scan.ID); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// FullPassReceiptSnapshot holds a full pass together with its hydrated scans
// (including retained findings, DetailPrunedAt, FindingsMerged, coverage,
// history, and counts) and per-scan path scopes read inside one SQLite read
// snapshot.
type FullPassReceiptSnapshot struct {
	Pass      FullPass
	ScanPaths map[string][]string
}

// FullPassForReceipt reads a full pass, all of its member scan details, and
// each scan's path scope inside one SQLite read snapshot so receipts never
// split across concurrent pruning or open follow-up reads.
func (s *FullPassStore) FullPassForReceipt(ctx context.Context, id string) (*FullPassReceiptSnapshot, error) {
	if s == nil || s.tx.db == nil {
		return nil, nil
	}
	var snap *FullPassReceiptSnapshot
	err := s.tx.readSnapshot(ctx, func(qtx *db.Queries) error {
		row, err := qtx.GetFullPass(ctx, strings.TrimSpace(id))
		if db.IsNoRows(err) {
			return nil
		}
		if err != nil {
			return err
		}
		pass, err := readFullPassWithHydration(ctx, qtx, s.series, row, nil, true)
		if err != nil {
			return err
		}
		paths := make(map[string][]string, len(pass.Members))
		for _, m := range pass.Members {
			if m.Scan == nil || m.Scan.ID == "" {
				continue
			}
			p, err := loadScanPathsWith(ctx, qtx, m.Scan.ID)
			if err != nil {
				return err
			}
			paths[m.Scan.ID] = p
		}
		snap = &FullPassReceiptSnapshot{Pass: pass, ScanPaths: paths}
		return nil
	})
	return snap, err
}

func loadScanPathsWith(ctx context.Context, qtx *db.Queries, id string) ([]string, error) {
	pathsJSON, err := qtx.GetScanPathsJSON(ctx, id)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if pathsJSON == "" {
		return nil, nil
	}
	var paths []string
	if err := json.Unmarshal([]byte(pathsJSON), &paths); err != nil {
		return nil, err
	}
	return paths, nil
}

// FullPass reads one pass with its members' progress; nil when unknown.
func (s *FullPassStore) FullPass(ctx context.Context, id string) (*FullPass, error) {
	var result *FullPass
	err := s.tx.readSnapshot(ctx, func(qtx *db.Queries) error {
		row, err := qtx.GetFullPass(ctx, strings.TrimSpace(id))
		if db.IsNoRows(err) {
			return nil
		}
		if err != nil {
			return err
		}
		passes, err := s.fullPasses(ctx, qtx, []db.SecurityFullPasses{row})
		if err != nil {
			return err
		}
		result = &passes[0]
		return nil
	})
	return result, err
}

// FullPassesForPath returns a root's recent readable passes, newest first.
// Passes with damaged stored folders are skipped so they never block new full scans.
func (s *FullPassStore) FullPassesForPath(ctx context.Context, canonicalPath string) ([]FullPass, error) {
	var out []FullPass
	err := s.tx.readSnapshot(ctx, func(qtx *db.Queries) error {
		rows, err := qtx.ListFullPassesForPath(ctx, db.ListFullPassesForPathParams{
			CanonicalPath: canonicalPath, MaxPasses: recentFullPasses,
		})
		if err != nil {
			return err
		}
		roots := make(map[string]fullPassRoot)
		out = make([]FullPass, 0, len(rows))
		for _, row := range rows {
			pass, err := s.readFullPass(ctx, qtx, row, roots)
			if errors.Is(err, ErrCorruptPassRoots) {
				continue
			}
			if err != nil {
				return err
			}
			out = append(out, pass)
		}
		return nil
	})
	return out, err
}

// FullPassesForProjectFolder returns recent full passes for folderPath whose
// fixed folders are all within projectPaths, newest first.
func (s *FullPassStore) FullPassesForProjectFolder(ctx context.Context, folderPath string, projectPaths []string) ([]FullPass, error) {
	allowed := uniqueNonEmpty(append([]string{folderPath}, projectPaths...))
	if len(allowed) == 0 {
		return nil, nil
	}
	allowedJSON, err := literaljson.Marshal(allowed)
	if err != nil {
		return nil, err
	}
	var out []FullPass
	err = s.tx.readSnapshot(ctx, func(qtx *db.Queries) error {
		rows, err := qtx.ProjectFolderFullPasses(ctx, db.ProjectFolderFullPassesParams{
			AllowedPathsJson: string(allowedJSON),
			FolderPath:       folderPath,
			MaxPasses:        recentFullPasses,
		})
		if err != nil {
			return err
		}
		out, err = s.fullPasses(ctx, qtx, rows)
		return err
	})
	return out, err
}

// FullPassesForWorkflowRun returns the passes a workflow run asked for, newest first.
func (s *FullPassStore) FullPassesForWorkflowRun(ctx context.Context, workflowRunID string) ([]FullPass, error) {
	workflowRunID = strings.TrimSpace(workflowRunID)
	if workflowRunID == "" {
		return nil, nil
	}
	var out []FullPass
	err := s.tx.readSnapshot(ctx, func(qtx *db.Queries) error {
		rows, err := qtx.ListFullPassesForWorkflowRun(ctx, workflowRunID)
		if err != nil {
			return err
		}
		out, err = s.fullPasses(ctx, qtx, rows)
		return err
	})
	return out, err
}

// FullPassesForWorkflowEntry returns the passes bound to one committed phase
// entry of a workflow run, newest first. When entryID <= 0 it falls back to
// run-scoped lookup for legacy rows recorded before entry-scoped bindings.
func (s *FullPassStore) FullPassesForWorkflowEntry(ctx context.Context, workflowRunID string, entryID int64) ([]FullPass, error) {
	workflowRunID = strings.TrimSpace(workflowRunID)
	if workflowRunID == "" {
		return nil, nil
	}
	if entryID <= 0 {
		return s.FullPassesForWorkflowRun(ctx, workflowRunID)
	}
	var out []FullPass
	err := s.tx.readSnapshot(ctx, func(qtx *db.Queries) error {
		rows, err := qtx.ListFullPassesForWorkflowEntry(ctx, db.ListFullPassesForWorkflowEntryParams{
			WorkflowRunID:   workflowRunID,
			WorkflowEntryID: entryID,
		})
		if err != nil {
			return err
		}
		out, err = s.fullPasses(ctx, qtx, rows)
		return err
	})
	return out, err
}

// PassScans returns all durable code_scans rows linked to passID across all
// roots, newest first.
func (s *FullPassStore) PassScans(ctx context.Context, passID string) ([]api.CodeScan, error) {
	if s == nil || s.tx.db == nil || strings.TrimSpace(passID) == "" {
		return nil, nil
	}
	passID = strings.TrimSpace(passID)
	var out []api.CodeScan
	err := s.tx.readSnapshot(ctx, func(qtx *db.Queries) error {
		var err error
		out, err = s.passScansWith(ctx, qtx, passID)
		return err
	})
	return out, err
}

func summaryScanFromRow(r db.CodeScans, passID string) (api.CodeScan, error) {
	scan := api.CodeScan{
		ID:                r.ID,
		AssessmentID:      passID,
		CanonicalPath:     r.CanonicalPath,
		Status:            api.CodeScanStatus(r.Status),
		DelegationID:      r.DelegationID,
		HeadSHA:           r.HeadSha,
		SourceSnapshotID:  r.SourceSnapshotID,
		ReplacementScanID: r.ReplacementScanID,
		ScannerID:         db.StringFromNull(r.ScannerID),
		ScanClaim: api.ScanClaim{
			ClaimedBy:  db.StringFromNull(r.ClaimedBy),
			ClaimToken: db.StringFromNull(r.ClaimToken),
			Attempt:    int(r.Attempt),
		},
	}
	var dates [3]error
	scan.CreatedAt, dates[0] = db.ParseTime(r.CreatedAt)
	scan.StartedAt, dates[1] = db.TimePtrFromNull(r.StartedAt)
	scan.CompletedAt, dates[2] = db.TimePtrFromNull(r.CompletedAt)
	if err := errors.Join(dates[:]...); err != nil {
		return scan, fmt.Errorf("scan %s: %w", r.ID, err)
	}
	return scan, nil
}

// summaryScansFromRows keeps what a damaged scan still holds beside the error.
func summaryScansFromRows(passID string, rows []db.CodeScans) ([]api.CodeScan, error) {
	out := make([]api.CodeScan, len(rows))
	damaged := make([]error, len(rows))
	for i, row := range rows {
		out[i], damaged[i] = summaryScanFromRow(row, passID)
	}
	return out, errors.Join(damaged...)
}

// hydratePassScanRows keeps what a damaged scan still holds beside the error.
// unread names damaged state, such as a date, of scans whose findings are whole.
func hydratePassScanRows(ctx context.Context, qtx *db.Queries, passID string, rows []db.CodeScans, hydrateFindings bool) (out []api.CodeScan, unread, err error) {
	out = make([]api.CodeScan, 0, len(rows))
	var states, damaged []error
	for _, row := range rows {
		scan, state := scanStateFromRow(row)
		states = append(states, state)
		if scan.Status == api.CodeScanStatusComplete {
			damaged = append(damaged, decodeScanResult(row, scan))
		}
		if _, err := hydrateStoredScan(ctx, qtx, scan, hydrateFindings); err != nil {
			if !db.IsDamaged(err) {
				return nil, nil, err
			}
			damaged = append(damaged, fmt.Errorf("scan %s: %w", row.ID, err))
		}
		scan.AssessmentID = passID
		out = append(out, *scan)
	}
	return out, errors.Join(states...), errors.Join(damaged...)
}

func (s *FullPassStore) passScansWith(ctx context.Context, qtx *db.Queries, passID string) ([]api.CodeScan, error) {
	rows, err := qtx.ListFullPassScans(ctx, passID)
	if err != nil {
		return nil, err
	}
	scans, unread, err := hydratePassScanRows(ctx, qtx, passID, rows, s.reads != nil)
	return scans, errors.Join(unread, err)
}

// PassIDsForScan returns the passes a scan answers, including passes that
// reused it.
func (s *FullPassStore) PassIDsForScan(ctx context.Context, scanID string) ([]string, error) {
	if s == nil || s.tx.db == nil || strings.TrimSpace(scanID) == "" {
		return nil, nil
	}
	return s.tx.queries.ScanAssessmentIDs(ctx, strings.TrimSpace(scanID))
}

// SessionIDsForPass returns the bound session IDs for passID in deterministic
// binding order.
func (s *FullPassStore) SessionIDsForPass(ctx context.Context, passID string) ([]string, error) {
	if s == nil || s.tx.db == nil || strings.TrimSpace(passID) == "" {
		return nil, nil
	}
	return s.tx.queries.ListFullPassSessionsInBindingOrder(ctx, strings.TrimSpace(passID))
}

// FullPassOwedForSession reports whether a full pass the session requested still has
// scanners waiting to start or finish.
func (s *FullPassStore) FullPassOwedForSession(ctx context.Context, sessionID string) (bool, error) {
	obligations, err := s.MemberObligations(ctx, "", "", sessionID)
	if err != nil {
		return false, err
	}
	for _, ob := range obligations {
		if ob.State == FullPassObligationNotStarted || ob.State == FullPassObligationPutBack {
			return true, nil
		}
	}
	return false, nil
}

// ErrSecurityScannersOff means the device has security scanning turned off.
var ErrSecurityScannersOff = errors.New("security scanners are off")

// ErrNoScannerAvailable means no selected scanner can run a full pass for the root.
var ErrNoScannerAvailable = errors.New("no selected scanner is available for this project")

type staleWorkflowAdmissionError struct{}

func (staleWorkflowAdmissionError) Error() string                  { return "workflow full pass admission stale" }
func (staleWorkflowAdmissionError) StaleObligationAdmission() bool { return true }

// ErrWorkflowAdmissionStale reports that a workflow-scoped full pass request
// was rejected before durable admission because the run is no longer running
// on the expected phase, entry, and effective obligation identity.
var ErrWorkflowAdmissionStale error = staleWorkflowAdmissionError{}

type workflowAdmissionGuardKey struct{}

// WorkflowAdmissionGuard serializes workflow run-state verification with the
// short durable admission critical section in cadence.Service.RequestFull.
// Returning (false, nil) rejects admission as stale without invoking admit.
type WorkflowAdmissionGuard func(ctx context.Context, admit func(context.Context) error) (bool, error)

// WithWorkflowAdmissionGuard attaches a short admission-time guard to ctx so
// workflow-scoped RequestFull calls verify live phase, physical entry, and
// effective obligation identity while serialized against run-state mutations.
func WithWorkflowAdmissionGuard(ctx context.Context, guard WorkflowAdmissionGuard) context.Context {
	if guard == nil {
		return ctx
	}
	return context.WithValue(ctx, workflowAdmissionGuardKey{}, guard)
}

func workflowAdmissionGuardFromContext(ctx context.Context) WorkflowAdmissionGuard {
	if ctx == nil {
		return nil
	}
	guard, _ := ctx.Value(workflowAdmissionGuardKey{}).(WorkflowAdmissionGuard)
	return guard
}

// FullScanContext binds a full pass to who asked for it.
type FullScanContext struct {
	SessionID           string
	WorkflowRunID       string
	WorkflowEntryID     int64
	ProjectID           string
	Categories          []api.ScanCategory
	AdditionalRootPaths []string
	// RequestID names the stored request that asks. It is also the ID of a pass
	// made for it, so asking again for the same request finds that pass.
	RequestID string
	// GuardAdmission, when set, wraps the short durable admission critical
	// section in RequestFull (acquiring the run-state lock outside the cadence
	// mutex and releasing both before preemption or dispatch).
	GuardAdmission WorkflowAdmissionGuard
}

type FullScanRequester interface {
	RequestFull(ctx context.Context, projectDir string, scannerIDs []string, trigger api.ScanTrigger, bind FullScanContext) (FullPass, error)
}
