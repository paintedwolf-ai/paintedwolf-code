// Package records backs the host scan record relations in each root database
// and the session-level scan_status relation in records.db from internal/scan.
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

// SessionSummaryScope authorizes session-level scan_status summary reads
// independently of whether project roots are mounted in the session. Summary
// rows expose only aggregate pass status and open/reopened counts by closed
// severity, never finding details, paths, or rules, and never serve as
// recipient workflow gate proofs.
type SessionSummaryScope struct {
	ProjectID  string
	SessionID  string
	Authorized bool
	// Folders are the project's folders, each with what the reader may see of
	// it. Findings of any other folder are withheld from the counts.
	Folders []scanfindings.InventoryScope
}

// narrow keeps what the reader may see of a pass's scans, and reports whether
// it left anything out.
func (s SessionSummaryScope) narrow(scans []api.CodeScan) (kept []api.CodeScan, withheld bool) {
	for _, scan := range scans {
		i := slices.IndexFunc(s.Folders, func(folder scanfindings.InventoryScope) bool { return folder.RootPath == scan.CanonicalPath })
		if i < 0 {
			withheld = withheld || scan.FindingsCount > 0 || len(scan.Findings) > 0
			continue
		}
		visible, dropped := s.Folders[i].Scan(scan)
		kept, withheld = append(kept, visible), withheld || dropped
	}
	return kept, withheld
}

// PassStore supplies durable frozen pass metadata, owner-scoped pass and scan
// queries, per-pass scan inventories, and direct scan-to-pass resolution.
// In production, *scan.FullPassStore implements this directly.
type PassStore interface {
	ListPassesForProject(ctx context.Context, projectID string) ([]scanbase.PassRecord, error)
	ListPassesWithScansForProject(ctx context.Context, projectID string) ([]scanbase.PassWithScans, error)
	ListPassesForScope(ctx context.Context, projectID, rootID, incarnation, canonicalPath string) ([]scanbase.PassRecord, error)
	ListPassesWithScansForScope(ctx context.Context, projectID, rootID, incarnation, canonicalPath string) ([]scanbase.PassWithScans, error)
	ResolveScanPassForScope(ctx context.Context, projectID, rootID, incarnation, canonicalPath, scanID string) (string, bool, error)
	ListScopedScans(ctx context.Context, projectID, rootID, incarnation, canonicalPath string, limit int, hydrateFindings bool) ([]api.CodeScan, bool, error)
	PassIDsWithoutRoots(ctx context.Context, canonicalPath string) ([]string, error)
	PassIDsForScan(ctx context.Context, scanID string) ([]string, error)
	FullPass(ctx context.Context, passID string) (*scanbase.FullPass, error)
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
	ScopeComplete     bool
	Withheld          bool
	IsSubtotal        bool
	Rows              []AccountingRow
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
// any state. RunInventory's revision is the one PreviewAccounting accepts for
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
	// held it, or "" when that content can no longer be identified. It is never
	// the file's digest today: a finding joins current facts only when equal.
	ScannedDigest func(ctx context.Context, revision, rootPath, path string) string
	// ScopedScanLimit caps the number of authorized scans returned by one
	// unfiltered root scan listing before marking incomplete evidence. Zero
	// defaults to 500.
	ScopedScanLimit int
}

// BindRoot attaches all 11 per-root scan relation readers scoped to scope,
// sharing bounded pass-membership work across a single statement context.
func (p *Provider) BindRoot(readers *recordrelations.Readers, scope RootScope, sessionID string) {
	if readers == nil || p == nil || scope.Readable == nil {
		return
	}
	cache := &statementScopeCache{}
	readers.ScanPasses = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanPassesRow, []recordrelations.Incomplete, error) {
		return p.readScanPasses(ctx, scope, req)
	}
	readers.ScanRuns = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanRunsRow, []recordrelations.Incomplete, error) {
		return p.readScanRuns(ctx, scope, cache, req)
	}
	readers.ScanFindings = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanFindingsRow, []recordrelations.Incomplete, error) {
		return p.readScanFindings(ctx, scope, cache, req)
	}
	readers.ScanGroups = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanGroupsRow, []recordrelations.Incomplete, error) {
		return p.readScanGroups(ctx, scope, cache, sessionID, req)
	}
	readers.ScanCoverage = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanCoverageRow, []recordrelations.Incomplete, error) {
		return p.readScanCoverage(ctx, scope, cache, req)
	}
	readers.ScanTotals = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanTotalsRow, []recordrelations.Incomplete, error) {
		return p.readScanTotals(ctx, scope, cache, req)
	}
	readers.ScanTotalsForPass = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanTotalsForPassRow, []recordrelations.Incomplete, error) {
		return p.readScanTotalsForPass(ctx, scope, cache, req)
	}
	readers.ScanComparison = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanComparisonRow, []recordrelations.Incomplete, error) {
		return p.readScanComparison(ctx, scope, cache, req)
	}
	readers.ScanCurrentAssessment = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanCurrentAssessmentRow, []recordrelations.Incomplete, error) {
		return p.readScanCurrentAssessment(ctx, scope, req)
	}
	readers.ScanLatestAttempt = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanLatestAttemptRow, []recordrelations.Incomplete, error) {
		return p.readScanLatestAttempt(ctx, scope, req)
	}
	readers.ScanAccounting = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanAccountingRow, []recordrelations.Incomplete, error) {
		return p.readScanAccounting(ctx, scope, cache, sessionID, req)
	}
}

type resolvedScanPass struct {
	passID string
	ok     bool
}

type statementScopeCache struct {
	mu           sync.Mutex
	stmt         *recordrelations.StatementScope
	passes       []scanbase.PassWithScans
	passesLoaded bool
	scanPass     map[string]resolvedScanPass
}

// BindSession attaches the session-level scan_status reader for records.db
// authorized by session and project scope independently of root mounting.
func (p *Provider) BindSession(readers *recordrelations.Readers, readScope func(context.Context) (SessionSummaryScope, error)) {
	if readers == nil || p == nil || readScope == nil {
		return
	}
	readers.ScanStatus = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanStatusRow, []recordrelations.Incomplete, error) {
		scope, err := readScope(ctx)
		if err != nil {
			return nil, nil, err
		}
		return p.readScanStatus(ctx, scope, req)
	}
}

func stringPtr(s string) *string {
	if s == "" {
		return nil
	}
	v := s
	return &v
}

func textOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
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

func normalizeSeverity(level api.FindingLevel) string {
	switch strings.ToLower(strings.TrimSpace(string(level))) {
	case "critical":
		return "critical"
	case "high", "error":
		return "high"
	case "medium", "warning":
		return "medium"
	case "low", "note":
		return "low"
	case "info":
		return "info"
	default:
		return "unknown"
	}
}

func severityRank(sev string) int64 {
	switch sev {
	case "critical":
		return 0
	case "high":
		return 1
	case "medium":
		return 2
	case "low":
		return 3
	case "info":
		return 4
	default:
		return 5
	}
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
