package scan

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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
	StartedAt time.Time
	Members   []FullPassMember
}

type FullPassMember struct {
	ScannerID string
	Phase     api.FullPassMemberPhase
	Scan      *api.CodeScan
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

func (p FullPass) Covers(scannerIDs []string) bool {
	runs := make(map[string]bool, len(p.Members))
	for _, member := range p.Members {
		runs[member.ScannerID] = member.Phase != api.FullPassMemberNotStarted
	}
	for _, id := range scannerIDs {
		if !runs[id] {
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
		Members: make([]api.SecurityFullPassMember, 0, len(p.Members)),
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
		out.CoverageStatus = passCoverage(p.Members)
	}
	return out
}

// Any incomplete member limits coverage, including scanners that never started.
func passCoverage(members []FullPassMember) api.ScanCoverageStatus {
	out := api.ScanCoverageComplete
	established := false
	for _, member := range members {
		coverage := api.ScanCoveragePartial
		if scan := member.Scan; scan != nil && scan.Status == api.CodeScanStatusComplete &&
			scan.CoverageStatus != "" && scan.CoverageStatus != api.ScanCoverageUnavailable {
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

// Progress comes from the bound scan or the series that still owes it.
func fullPassMemberPhase(passID string, scan *api.CodeScan, series SeriesRow, known, busy bool) api.FullPassMemberPhase {
	switch {
	case scan != nil:
		return api.FullPassMemberStarted
	case !known || !series.OwesPass(passID):
		return api.FullPassMemberNotStarted
	case series.DispatchPassID == passID:
		return api.FullPassMemberWaitingForPass
	case busy || series.DispatchToken != "":
		return api.FullPassMemberWaitingForScanner
	default:
		return api.FullPassMemberWaitingForPass
	}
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
	return s.tx.inTx(ctx, func(qtx *db.Queries, tx *sql.Tx) error {
		if err := qtx.InsertFullPass(ctx, db.InsertFullPassParams{
			ID: draft.ID, CanonicalPath: draft.CanonicalPath, ScannersJson: string(scannersJSON),
			Trigger: string(draft.Trigger), RequestedAt: timelayout.Format(draft.RequestedAt.UTC()),
		}); err != nil {
			return err
		}
		startOrder := draft.StartOrder
		if startOrder <= 0 {
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(start_order), 0) + 1 FROM security_full_passes`).Scan(&startOrder); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx,
			`UPDATE security_full_passes SET required_roots_json = ?, start_order = ? WHERE id = ?`,
			string(rootsJSON), startOrder, draft.ID)
		return err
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
	return FullPassDraft{
		ID: row.ID, CanonicalPath: row.CanonicalPath, Scanners: scanners,
		Trigger: api.ScanTrigger(row.Trigger), RequestedAt: parseCadenceTime(row.RequestedAt),
	}, nil
}

// WidenFullPass sets a pass's scanners while it has not started; false once it has.
func (s *FullPassStore) WidenFullPass(ctx context.Context, id string, scanners []string) (bool, error) {
	scannersJSON, err := literaljson.Marshal(UniqueSortedStrings(scanners))
	if err != nil {
		return false, err
	}
	changed, err := s.tx.queries.WidenFullPass(ctx, db.WidenFullPassParams{ScannersJson: string(scannersJSON), ID: id})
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
		}
		scans, err := qtx.ListFullPassScans(ctx, passID)
		if err != nil {
			return err
		}
		for _, scan := range scans {
			changed, err := bindScanContextsTx(ctx, qtx, scan.ID, "", workflowRunID, sessionID, now)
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

func (s *FullPassStore) BindFullPassScan(ctx context.Context, passID, scanID string) error {
	return s.tx.inTx(ctx, func(qtx *db.Queries, tx *sql.Tx) error {
		sessions, err := qtx.ListFullPassSessions(ctx, passID)
		if err != nil {
			return err
		}
		workflowRuns, err := qtx.ListFullPassWorkflowRuns(ctx, passID)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		changed := false
		for _, sessionID := range sessions {
			bound, err := bindScanContextsTx(ctx, qtx, scanID, "", "", sessionID, now)
			if err != nil {
				return err
			}
			changed = changed || bound
		}
		for _, workflowRunID := range workflowRuns {
			bound, err := bindScanContextsTx(ctx, qtx, scanID, "", workflowRunID, "", now)
			if err != nil {
				return err
			}
			changed = changed || bound
		}
		if !changed {
			return nil
		}
		return s.tx.emitScanTx(ctx, tx, scanID)
	})
}

// FullPass reads one pass with its members' progress; nil when unknown.
func (s *FullPassStore) FullPass(ctx context.Context, id string) (*FullPass, error) {
	row, err := s.tx.queries.GetFullPass(ctx, strings.TrimSpace(id))
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	passes, err := s.fullPasses(ctx, []db.SecurityFullPasses{row})
	if err != nil {
		return nil, err
	}
	return &passes[0], nil
}

// FullPassesForPath returns a root's recent passes, newest first.
func (s *FullPassStore) FullPassesForPath(ctx context.Context, canonicalPath string) ([]FullPass, error) {
	rows, err := s.tx.queries.ListFullPassesForPath(ctx, db.ListFullPassesForPathParams{
		CanonicalPath: canonicalPath, MaxPasses: recentFullPasses,
	})
	if err != nil {
		return nil, err
	}
	return s.fullPasses(ctx, rows)
}

// FullPassesForWorkflowRun returns the passes a workflow run asked for, newest first.
func (s *FullPassStore) FullPassesForWorkflowRun(ctx context.Context, workflowRunID string) ([]FullPass, error) {
	workflowRunID = strings.TrimSpace(workflowRunID)
	if workflowRunID == "" {
		return nil, nil
	}
	rows, err := s.tx.queries.ListFullPassesForWorkflowRun(ctx, workflowRunID)
	if err != nil {
		return nil, err
	}
	return s.fullPasses(ctx, rows)
}

// FullPassOwed reports whether any scanner of the root still owes a pass its scan.
func (s *FullPassStore) FullPassOwed(ctx context.Context, canonicalPath string) (bool, error) {
	owed, err := s.tx.queries.FullPassOwedForPath(ctx, canonicalPath)
	return owed != 0, err
}

// FullPassOwedForSession reports whether a full pass the session requested still has
// scanners waiting to start or finish.
// PassScans returns all durable code_scans rows linked to passID across all roots.
func (s *FullPassStore) PassScans(ctx context.Context, passID string) ([]api.CodeScan, error) {
	if s == nil || s.tx.queries == nil || strings.TrimSpace(passID) == "" {
		return nil, nil
	}
	passID = strings.TrimSpace(passID)
	rows, err := s.tx.queries.ListFullPassScans(ctx, passID)
	if err != nil {
		return nil, err
	}
	out := make([]api.CodeScan, 0, len(rows))
	for _, row := range rows {
		scan := codeScanFromRow(row)
		if s.reads != nil {
			if _, err := s.reads.hydrateScan(ctx, scan); err != nil {
				return nil, err
			}
		} else if err := hydrateScanFacts(ctx, s.tx.db, scan); err != nil {
			return nil, err
		}
		scan.AssessmentID = passID
		out = append(out, *scan)
	}
	return out, nil
}

// PassIDsForScan returns the distinct pass/assessment IDs linked to scanID
// without hydrating findings or unrelated passes.
func (s *FullPassStore) PassIDsForScan(ctx context.Context, scanID string) ([]string, error) {
	scanID = strings.TrimSpace(scanID)
	if s == nil || s.tx.db == nil || scanID == "" {
		return nil, nil
	}
	rows, err := s.tx.db.QueryContext(ctx, `
		SELECT DISTINCT assessment_id FROM (
			SELECT assessment_id FROM scan_run_facts WHERE scan_id = ?
			UNION
			SELECT assessment_id FROM assessment_scan_bindings WHERE scan_id = ?
		) WHERE assessment_id != ''
		ORDER BY assessment_id ASC
	`, scanID, scanID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

// SessionIDsForPass returns the bound session IDs for passID in deterministic
// binding order.
func (s *FullPassStore) SessionIDsForPass(ctx context.Context, passID string) ([]string, error) {
	if s == nil || s.tx.db == nil || strings.TrimSpace(passID) == "" {
		return nil, nil
	}
	rows, err := s.tx.db.QueryContext(ctx, `
		SELECT session_id FROM full_pass_session_bindings
		WHERE pass_id = ?
		ORDER BY created_at ASC, session_id ASC
	`, strings.TrimSpace(passID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			return nil, err
		}
		if sid = strings.TrimSpace(sid); sid != "" {
			out = append(out, sid)
		}
	}
	return out, rows.Err()
}

func (s *FullPassStore) FullPassOwedForSession(ctx context.Context, sessionID string) (bool, error) {
	owed, err := s.tx.queries.FullPassOwedForSession(ctx, strings.TrimSpace(sessionID))
	return owed != 0, err
}

// fullPassRoot is the series state every pass of one root reads its waiting members from.
type fullPassRoot struct {
	series map[string]SeriesRow
	busy   map[string]bool
}

func (s *FullPassStore) loadFullPassRoot(ctx context.Context, canonicalPath string) (fullPassRoot, error) {
	series, err := s.series.ListSeriesForPath(ctx, canonicalPath)
	if err != nil {
		return fullPassRoot{}, err
	}
	open, err := s.tx.queries.OpenScansForPath(ctx, canonicalPath)
	if err != nil {
		return fullPassRoot{}, err
	}
	root := fullPassRoot{series: make(map[string]SeriesRow, len(series)), busy: make(map[string]bool, len(open))}
	for _, row := range series {
		root.series[row.ScannerID] = row
	}
	for _, scan := range open {
		root.busy[db.StringFromNull(scan.ScannerID)] = true
	}
	return root, nil
}

func (s *FullPassStore) fullPasses(ctx context.Context, rows []db.SecurityFullPasses) ([]FullPass, error) {
	roots := make(map[string]fullPassRoot)
	out := make([]FullPass, 0, len(rows))
	for _, row := range rows {
		root, loaded := roots[row.CanonicalPath]
		if !loaded {
			var err error
			if root, err = s.loadFullPassRoot(ctx, row.CanonicalPath); err != nil {
				return nil, err
			}
			roots[row.CanonicalPath] = root
		}
		pass, err := s.readFullPass(ctx, row, root)
		if err != nil {
			return nil, err
		}
		out = append(out, pass)
	}
	return out, nil
}

func (s *FullPassStore) readFullPass(ctx context.Context, row db.SecurityFullPasses, root fullPassRoot) (FullPass, error) {
	var scanners []string
	if err := json.Unmarshal([]byte(row.ScannersJson), &scanners); err != nil {
		return FullPass{}, fmt.Errorf("full pass %s scanners: %w", row.ID, err)
	}
	scanRows, err := s.tx.queries.ListFullPassScans(ctx, row.ID)
	if err != nil {
		return FullPass{}, err
	}
	// Rows arrive newest first; a replacement run supersedes its predecessor.
	newest := make(map[string]*api.CodeScan, len(scanRows))
	for _, scanRow := range scanRows {
		scan := codeScanFromRow(scanRow)
		if _, seen := newest[scan.ScannerID]; seen {
			continue
		}
		if err := hydrateScanFacts(ctx, s.tx.db, scan); err != nil {
			return FullPass{}, err
		}
		// A reused execution is projected in the pass that requested this read.
		scan.AssessmentID = row.ID
		newest[scan.ScannerID] = scan
	}
	pass := FullPass{
		ID: row.ID, CanonicalPath: row.CanonicalPath, Trigger: api.ScanTrigger(row.Trigger),
		RequestedAt: parseCadenceTime(row.RequestedAt), StartedAt: parseCadenceTime(row.StartedAt),
		Members: make([]FullPassMember, 0, len(scanners)),
	}
	for _, scannerID := range scanners {
		series, known := root.series[scannerID]
		scan := newest[scannerID]
		pass.Members = append(pass.Members, FullPassMember{
			ScannerID: scannerID,
			Phase:     fullPassMemberPhase(row.ID, scan, series, known, root.busy[scannerID]),
			Scan:      scan,
		})
	}
	return pass, nil
}

// ErrSecurityScannersOff means the device has security scanning turned off.
var ErrSecurityScannersOff = errors.New("security scanners are off")

// ErrNoScannerAvailable means no selected scanner can run a full pass for the root.
var ErrNoScannerAvailable = errors.New("no selected scanner is available for this project")

// FullScanContext binds a full pass to who asked for it.
type FullScanContext struct {
	SessionID           string
	WorkflowRunID       string
	ProjectID           string
	RequiredRoots       []RequiredRoot
	AdditionalRootPaths []string
}

type FullScanRequester interface {
	RequestFull(ctx context.Context, projectDir string, scannerIDs []string, trigger api.ScanTrigger, bind FullScanContext) (FullPass, error)
}
