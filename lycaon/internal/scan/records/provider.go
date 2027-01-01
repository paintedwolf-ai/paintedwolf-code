// Package records backs the host scan record relations in each root database
// and the session-level scan_status and scan_details relations in records.db from
// internal/scan.
package records

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// closedSeverities is the closed severity vocabulary emitted by scan_status.
var closedSeverities = api.AllFindingLevelValues()

// Readable compiles the reader's path scope for one root.
type Readable = func(context.Context) (scanfindings.PathScope, error)

// RootScope binds a root database's scan readers to one root's identity and
// to what the reader may see of it.
type RootScope struct {
	ProjectID       string
	RootID          string
	RootIncarnation string
	CanonicalPath   string
	Audience        string
	// Readable is required: findings, warnings and paths it hides are dropped
	// before anything is counted, and answers say only that some are withheld.
	Readable Readable
	// CurrentFile returns the served text and digest of the file's original bytes.
	CurrentFile func(context.Context, string) (string, string, error)
}

func (s RootScope) inventory(ctx context.Context) (scanfindings.InventoryScope, error) {
	ps, err := s.Readable(ctx)
	if err != nil {
		return scanfindings.InventoryScope{}, err
	}
	return scanfindings.InventoryScope{
		RootPath:   s.CanonicalPath,
		Readable:   ps.Readable,
		Restricted: ps.Restricted,
	}, nil
}

// SessionSummaryScope authorizes session-level scan_status and scan_details reads
// even when the session has no folder. Summary rows expose only aggregate pass
// status and open/reopened counts by closed severity, never finding details,
// paths, or rules, and never serve as recipient workflow gate proofs.
type SessionSummaryScope struct {
	ProjectID  string
	SessionID  string
	Authorized bool
	// Folders are the folders whose files the reader may read, each with its
	// path rules. Findings of any other folder are withheld from the counts.
	Folders []scanfindings.InventoryScope
}

type scopedScan struct {
	scan   api.CodeScan
	counts scanfindings.ScanCounts
}

// filtersPaths reports whether the reader may see only some paths of a folder,
// so that a count needs the findings themselves.
func (s SessionSummaryScope) filtersPaths(canonicalPath string) bool {
	return slices.ContainsFunc(s.Folders, func(folder scanfindings.InventoryScope) bool {
		return folder.RootPath == canonicalPath && folder.Readable != nil
	})
}

// narrow keeps what the reader may see of a pass's scans, preserving each
// scan's counts and whether anything was withheld.
func (s SessionSummaryScope) narrow(scans []api.CodeScan) (kept []scopedScan, withheld bool) {
	for _, scan := range scans {
		i := slices.IndexFunc(s.Folders, func(folder scanfindings.InventoryScope) bool { return folder.RootPath == scan.CanonicalPath })
		if i < 0 {
			withheld = withheld || scan.FindingsCount > 0 || (scan.FindingsStored != nil && *scan.FindingsStored > 0) || len(scan.Findings) > 0
			continue
		}
		visible, counts := s.Folders[i].ViewScan(scan)
		kept = append(kept, scopedScan{scan: visible, counts: counts})
		withheld = withheld || counts.Withheld
	}
	return kept, withheld
}

// PassReadSession is one pinned read view over durable passes and scans for the
// lifetime of a single SQL statement (or one direct read).
type PassReadSession interface {
	Close()
	PassesForScope(ctx context.Context, projectID, rootID, incarnation, canonicalPath string) ([]scanbase.PassWithScans, error)
	PassDetail(ctx context.Context, passID, fallbackCanonicalPath string, hydrateFindings bool) (*scanbase.PassWithScans, error)
	PassesForProject(ctx context.Context, projectID string, opts scanbase.PassStatusOptions) ([]scanbase.PassWithScans, error)
	ScopedScans(ctx context.Context, projectID, rootID, incarnation, canonicalPath string, limit int, hydrateFindings bool) ([]api.CodeScan, bool, error)
	ScanByID(ctx context.Context, scanID string) (*api.CodeScan, error)
	SessionScans(ctx context.Context, sessionID, scanID string, withFindings func(canonicalPath string) bool) ([]api.CodeScan, error)
	ResolveScanPass(ctx context.Context, projectID, rootID, incarnation, canonicalPath, scanID string) (string, bool, error)
	PassGaps(ctx context.Context, projectID, rootID, incarnation, canonicalPath string) ([]scanbase.PassGap, error)
}

type readViewOpener interface {
	OpenReadView(ctx context.Context) (*scanbase.PassReadView, error)
}

type readSessionOpener interface {
	OpenReadSession(ctx context.Context) (PassReadSession, error)
}

// PassStore supplies durable frozen pass metadata and read views over passes
// and scans. In production, *scan.FullPassStore implements this directly.
type PassStore interface {
	ListPassesWithScansForProject(ctx context.Context, projectID string, opts scanbase.PassStatusOptions) ([]scanbase.PassWithScans, error)
	ResolveScanPassForScope(ctx context.Context, projectID, rootID, incarnation, canonicalPath, scanID string) (string, bool, error)
	ListScopedScans(ctx context.Context, projectID, rootID, incarnation, canonicalPath string, limit int, hydrateFindings bool) ([]api.CodeScan, bool, error)
	PassGaps(ctx context.Context, projectID, rootID, incarnation, canonicalPath string) ([]scanbase.PassGap, error)
}

// AccountingRow is one group's read-only accounting preview row.
type AccountingRow struct {
	GroupID        string
	Status         string
	Selected       bool
	Candidate      bool
	Locationless   bool
	MixedLocations bool
}

// AccountingPreview is the pure read-only result of workflow scan accounting
// for the part of the inventory one reader sees.
type AccountingPreview struct {
	InventoryRevision string
	WorkflowRevision  string
	// RevisionMoved reports that InventoryRevision is not the one asked about.
	RevisionMoved bool
	ScopeComplete bool
	Withheld      bool
	IsSubtotal    bool
	// CandidateState is the state of a submitted verdict that was not accepted.
	CandidateState string
	Rows           []AccountingRow
	// Scans are the run's ended scans of the root, as the reader sees them.
	Scans []api.CodeScan
}

// RunInventory names the scans of a session's active workflow run that one
// reader sees in one root. Its zero value means no settled run.
type RunInventory struct {
	ScanIDs  []string
	Revision string
}

// AccountingPreviewer reads a session's active workflow run without recording
// any state. RunInventory's revision is the one PreviewAccounting compares for
// the same scope.
type AccountingPreviewer interface {
	RunInventory(ctx context.Context, sessionID string, scope scanfindings.InventoryScope) (RunInventory, error)
	PreviewAccounting(ctx context.Context, sessionID string, scope scanfindings.InventoryScope, selector scanfindings.SetAside, expectedRevision string) (AccountingPreview, error)
}

// Provider wires internal/scan and optional workflow accounting into the
// record relation reader slots.
type Provider struct {
	Coordinator scanbase.ScanCoordinator
	Passes      PassStore
	Accounting  AccountingPreviewer
	// Selected names the scanners a new pass of a folder would use.
	Selected func(ctx context.Context, canonicalPath string) ([]string, error)
	// ScannedDigest returns the SHA-256 of one file as a scan's source revision
	// held it, ("", nil) when those historical bytes are unavailable, or an error
	// when the lookup itself failed. It is never the file's digest today: a
	// finding joins current facts only when equal.
	ScannedDigest func(ctx context.Context, revision, rootPath, path string) (string, error)
	// ScopedScanLimit caps the number of authorized scans returned by one
	// unfiltered root scan listing before marking incomplete evidence. Zero
	// defaults to 500.
	ScopedScanLimit int

	viewsMu sync.Mutex
	views   map[*recordrelations.StatementScope]PassReadSession
}

// inView runs fn against the single pinned PassReadSession for the current SQL
// statement (shared across all relations and root aliases in that statement and
// released when the statement ends), or a fresh view closed on return for
// direct reads outside a statement.
func (p *Provider) inView(ctx context.Context, fn func(PassReadSession) error) error {
	if p == nil || p.Passes == nil {
		return fn(nil)
	}
	openSession := func() (PassReadSession, error) {
		if opener, ok := p.Passes.(readSessionOpener); ok {
			return opener.OpenReadSession(ctx)
		}
		if opener, ok := p.Passes.(readViewOpener); ok {
			view, err := opener.OpenReadView(ctx)
			if err != nil || view == nil {
				return nil, err
			}
			return view, nil
		}
		return nil, nil
	}
	stmt := recordrelations.StatementScopeFrom(ctx)
	if stmt == nil {
		view, err := openSession()
		if err != nil {
			return err
		}
		if view != nil {
			defer view.Close()
		}
		return fn(view)
	}
	p.viewsMu.Lock()
	if p.views == nil {
		p.views = make(map[*recordrelations.StatementScope]PassReadSession)
	}
	if existing, ok := p.views[stmt]; ok {
		p.viewsMu.Unlock()
		return fn(existing)
	}
	p.viewsMu.Unlock()

	view, err := openSession()
	if err != nil {
		return err
	}
	if view == nil {
		return fn(nil)
	}
	p.viewsMu.Lock()
	if existing, ok := p.views[stmt]; ok {
		p.viewsMu.Unlock()
		view.Close()
		return fn(existing)
	}
	p.views[stmt] = view
	p.viewsMu.Unlock()

	stmt.OnClose(func() {
		p.viewsMu.Lock()
		delete(p.views, stmt)
		p.viewsMu.Unlock()
		view.Close()
	})
	return fn(view)
}

// BindRoot attaches the per-root scan relation readers scoped to scope,
// sharing one pinned read snapshot per SQL statement.
func (p *Provider) BindRoot(readers *recordrelations.Readers, scope RootScope, sessionID string) {
	if readers == nil || p == nil || scope.Readable == nil {
		return
	}
	readers.ScanPasses = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanPassesRow, []recordrelations.Incomplete, error) {
		return p.readScanPasses(ctx, scope, req)
	}
	readers.ScanRuns = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanRunsRow, []recordrelations.Incomplete, error) {
		return p.readScanRuns(ctx, scope, req)
	}
	artifacts := &artifactViews{read: scope.CurrentFile}
	readers.ScanFindings = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanFindingsRow, []recordrelations.Incomplete, error) {
		rows, gaps, err := p.readScanFindings(ctx, scope, req)
		if err == nil && req.Reads("artifact_current") {
			gaps = append(gaps, artifacts.view(ctx).markCurrent(ctx, rows)...)
		}
		return rows, gaps, err
	}
	readers.FindingRequirements = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.FindingRequirementsRow, []recordrelations.Incomplete, error) {
		files := artifacts.view(ctx)
		findings, gaps, err := p.readScanFindings(ctx, scope, req)
		if err != nil {
			return nil, nil, err
		}
		rows, gaps := files.requirements(ctx, findings, gaps)
		return rows, gaps, nil
	}
	readers.ScanGroups = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanGroupsRow, []recordrelations.Incomplete, error) {
		return p.readScanGroups(ctx, scope, sessionID, req)
	}
	readers.ScanCoverage = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanCoverageRow, []recordrelations.Incomplete, error) {
		return p.readScanCoverage(ctx, scope, req)
	}
	readers.ScanTotals = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanTotalsRow, []recordrelations.Incomplete, error) {
		return p.readScanTotals(ctx, scope, req)
	}
	readers.ScanTotalsForPass = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanTotalsForPassRow, []recordrelations.Incomplete, error) {
		return p.readScanTotalsForPass(ctx, scope, req)
	}
	readers.ScanComparison = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanComparisonRow, []recordrelations.Incomplete, error) {
		return p.readScanComparison(ctx, scope, req)
	}
	readers.ScanCurrentAssessment = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanCurrentAssessmentRow, []recordrelations.Incomplete, error) {
		return p.readScanCurrentAssessment(ctx, scope, req)
	}
	readers.ScanLatestAttempt = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanLatestAttemptRow, []recordrelations.Incomplete, error) {
		return p.readScanLatestAttempt(ctx, scope, req)
	}
	readers.ScanAccounting = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanAccountingRow, []recordrelations.Incomplete, error) {
		return p.readScanAccounting(ctx, scope, sessionID, req)
	}
}

// BindUnreadRoot attaches every per-root scan reader failing with err, for a
// root whose scope could not be read.
func (p *Provider) BindUnreadRoot(readers *recordrelations.Readers, err error) {
	readers.ScanPasses = unread[recordrelations.ScanPassesRow](err)
	readers.ScanRuns = unread[recordrelations.ScanRunsRow](err)
	readers.ScanFindings = unread[recordrelations.ScanFindingsRow](err)
	readers.FindingRequirements = unread[recordrelations.FindingRequirementsRow](err)
	readers.ScanGroups = unread[recordrelations.ScanGroupsRow](err)
	readers.ScanCoverage = unread[recordrelations.ScanCoverageRow](err)
	readers.ScanTotals = unread[recordrelations.ScanTotalsRow](err)
	readers.ScanTotalsForPass = unread[recordrelations.ScanTotalsForPassRow](err)
	readers.ScanComparison = unread[recordrelations.ScanComparisonRow](err)
	readers.ScanCurrentAssessment = unread[recordrelations.ScanCurrentAssessmentRow](err)
	readers.ScanLatestAttempt = unread[recordrelations.ScanLatestAttemptRow](err)
	readers.ScanAccounting = unread[recordrelations.ScanAccountingRow](err)
}

func unread[R any](err error) func(context.Context, recordrelations.Request) ([]R, []recordrelations.Incomplete, error) {
	return func(context.Context, recordrelations.Request) ([]R, []recordrelations.Incomplete, error) {
		return nil, nil, err
	}
}

// BindSession attaches the session-level scan readers for records.db authorized
// by session and project scope independently of root mounting.
func (p *Provider) BindSession(readers *recordrelations.Readers, readScope func(context.Context) (SessionSummaryScope, error)) {
	if readers == nil || p == nil || readScope == nil {
		return
	}
	readers.ScanStatus = admitted(readScope, recordrelations.ScanStatus, p.readScanStatus)
	readers.ScanDetails = admitted(readScope, recordrelations.ScanDetails, p.readScanDetails)
}

// admitted runs a session-level reader only for a session that may read the
// summary. Any other answer is withheld, because no rows would mean no scans.
func admitted[R any](
	readScope func(context.Context) (SessionSummaryScope, error),
	rel recordrelations.Name,
	read func(context.Context, SessionSummaryScope, recordrelations.Request) ([]R, []recordrelations.Incomplete, error),
) func(context.Context, recordrelations.Request) ([]R, []recordrelations.Incomplete, error) {
	return func(ctx context.Context, req recordrelations.Request) ([]R, []recordrelations.Incomplete, error) {
		scope, err := readScope(ctx)
		if err != nil {
			return nil, nil, err
		}
		if !scope.Authorized || scope.ProjectID == "" {
			return nil, withheldGap(string(rel), true), nil
		}
		return read(ctx, scope, req)
	}
}

func stringPtr[T ~string](s T) *T {
	if s == "" {
		return nil
	}
	v := s
	return &v
}

func textOrEmpty[T ~string](s *T) string {
	if s == nil {
		return ""
	}
	return string(*s)
}

func int64Ptr(n int) *int64 {
	if n == 0 {
		return nil
	}
	v := int64(n)
	return &v
}

func boolInt64(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func marshalJSONPtr(v any) *string {
	if v == nil {
		return nil
	}
	raw, err := literaljson.Marshal(v)
	if err != nil || len(raw) == 0 || string(raw) == "null" || string(raw) == "[]" {
		return nil
	}
	s := string(raw)
	return &s
}

func normalizeSeverity(level api.FindingLevel) api.FindingLevel {
	return scanfindings.NormalizeVendorSeverity(string(level))
}

func reqString(req recordrelations.Request, key string) string {
	v, ok := req.Equal[key]
	if !ok || v == nil {
		return ""
	}
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

// parseSelectorArg reads a group id, a scanner name or a JSON set-aside.
func parseSelectorArg(raw string) (scanfindings.SetAside, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return scanfindings.SetAside{}, nil
	}
	if strings.HasPrefix(raw, "{") {
		var s scanfindings.SetAside
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			return scanfindings.SetAside{}, fmt.Errorf("invalid selector JSON: %w", err)
		}
		return s, nil
	}
	if scanfindings.IsGroupID(raw) {
		return scanfindings.SetAside{GroupIDs: []string{raw}}, nil
	}
	return scanfindings.SetAside{Scanner: raw}, nil
}
