package scan

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// PassReadView holds a single pinned SQLite WAL read-only snapshot for one
// statement (or one direct read) so every pass, scan, obligation, and detail
// lookup observes the exact same database moment without opening a second
// reader connection. Callers must call Close when the statement ends.
type PassReadView struct {
	store    *FullPassStore
	mu       sync.Mutex
	snapshot db.ReadSnapshot
	qtx      *db.Queries
	roots    map[string]fullPassRoot
}

// OpenReadView begins one read-only SQLite snapshot transaction on s, or reuses
// the transaction pinned to ctx's active ReadScope.
func (s *FullPassStore) OpenReadView(ctx context.Context) (*PassReadView, error) {
	if s == nil || s.tx.db == nil {
		return nil, nil
	}
	snapshot, err := db.OpenReadSnapshot(ctx, s.tx.db)
	if err != nil {
		return nil, err
	}
	return &PassReadView{
		store:    s,
		snapshot: snapshot,
		qtx:      s.tx.queries.WithTx(snapshot.Tx),
		roots:    make(map[string]fullPassRoot),
	}, nil
}

// Close releases the pinned read-only SQLite snapshot when this view owns it.
// It is safe to call more than once.
func (v *PassReadView) Close() {
	if v == nil {
		return
	}
	v.mu.Lock()
	snapshot := v.snapshot
	v.snapshot = db.ReadSnapshot{}
	v.qtx = nil
	v.mu.Unlock()
	_ = snapshot.Release()
}

func (v *PassReadView) queries() (*db.Queries, error) {
	if v == nil || v.qtx == nil {
		return nil, errors.New("scan pass read view is closed")
	}
	return v.qtx, nil
}

// PassesForScope returns the scope's pass summaries and lightweight scan
// headers from the pinned snapshot without decoding scan result/ingest blobs,
// running hydrateScanFacts, or hydrating findings.
func (v *PassReadView) PassesForScope(ctx context.Context, projectID, rootID, incarnation, canonicalPath string) ([]PassWithScans, error) {
	projectID = strings.TrimSpace(projectID)
	rootID = strings.TrimSpace(rootID)
	incarnation = strings.TrimSpace(incarnation)
	canonicalPath = strings.TrimSpace(canonicalPath)
	if v == nil || projectID == "" || rootID == "" {
		return nil, nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	qtx, err := v.queries()
	if err != nil {
		return nil, err
	}
	folders, err := encodeFolders(canonicalPath)
	if err != nil {
		return nil, err
	}
	raw, err := qtx.ListFullPassesInOrder(ctx, db.ListFullPassesInOrderParams{
		ProjectID: projectID, RootID: rootID, Incarnation: incarnation, FoldersJson: folders,
	})
	if err != nil {
		return nil, err
	}
	summaries, err := v.store.readPassSummaries(ctx, qtx, raw, canonicalPath)
	if err != nil {
		return nil, err
	}
	out := make([]PassWithScans, 0, len(summaries))
	for _, sum := range summaries {
		scans, damaged := summaryScansFromRows(sum.rec.PassID, sum.scanRows)
		out = append(out, PassWithScans{
			Pass:       sum.rec,
			Scans:      scans,
			OwedOnPath: sum.owedOnPath,
			Damaged:    errors.Join(sum.damaged, damaged),
		})
	}
	return out, nil
}

// PassDetail hydrates one pass's scans (with or without findings) and its
// missing-member phases on the same pinned snapshot.
func (v *PassReadView) PassDetail(ctx context.Context, passID, fallbackCanonicalPath string, hydrateFindings bool) (*PassWithScans, error) {
	passID = strings.TrimSpace(passID)
	if v == nil || passID == "" {
		return nil, nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	qtx, err := v.queries()
	if err != nil {
		return nil, err
	}
	row, err := qtx.GetFullPass(ctx, passID)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	effectiveAt := row.RequestedAt
	if row.StartedAt != "" {
		effectiveAt = row.StartedAt
	}
	canon := row.CanonicalPath
	if canon == "" {
		canon = strings.TrimSpace(fallbackCanonicalPath)
	}
	sum, err := v.store.readPassSummary(ctx, qtx, row.ID, canon, row.ScannersJson, row.RequiredRootsJson, effectiveAt, row.StartOrder)
	if err != nil {
		return nil, err
	}
	wantFindings := hydrateFindings && v.store.reads != nil
	scans, err := hydratePassScanRows(ctx, qtx, sum.rec.PassID, sum.scanRows, wantFindings)
	if err != nil {
		return nil, err
	}
	phases, err := memberPhasesWith(ctx, qtx, v.store.series, sum.rec.PassID, sum.canonicalPath, sum.rec.Scanners, sum.rec.RequiredRoots, sum.obligations, scans, v.roots)
	if err != nil {
		return nil, err
	}
	return &PassWithScans{
		Pass:             sum.rec,
		Scans:            scans,
		MemberPhases:     phases,
		OwedOnPath:       sum.owedOnPath,
		FindingsHydrated: wantFindings,
	}, nil
}

// PassesForProject returns eligible project passes (those bound to projectID
// with frozen required roots) and the damaged passes of its folders from the
// pinned snapshot, hydrating full scan details only for passes selected by opts and leaving unrelated historical
// passes as lightweight scalar summaries.
func (v *PassReadView) PassesForProject(ctx context.Context, projectID string, opts PassStatusOptions) ([]PassWithScans, error) {
	projectID = strings.TrimSpace(projectID)
	if v == nil || projectID == "" {
		return nil, nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	qtx, err := v.queries()
	if err != nil {
		return nil, err
	}
	folders, err := encodeFolders(opts.Folders...)
	if err != nil {
		return nil, err
	}
	raw, err := qtx.ListFullPassesInOrder(ctx, db.ListFullPassesInOrderParams{ProjectID: projectID, FoldersJson: folders})
	if err != nil {
		return nil, err
	}
	all, err := v.store.readPassSummaries(ctx, qtx, raw, "")
	if err != nil {
		return nil, err
	}
	// Filter to eligible passes before computing current/latest so selection
	// and hydration agree on the exact same set.
	summaries := make([]passSummary, 0, len(all))
	for _, sum := range all {
		if sum.damaged != nil || sum.rec.ProjectID == projectID && len(sum.rec.RequiredRoots) > 0 {
			summaries = append(summaries, sum)
		}
	}
	current := slices.IndexFunc(summaries, func(item passSummary) bool { return item.rec.Complete })
	out := make([]PassWithScans, 0, len(summaries))
	for i, sum := range summaries {
		selected := opts.wantsPass(i, current, sum.rec)
		scans, damaged := summaryScansFromRows(sum.rec.PassID, sum.scanRows)
		hydrated := false
		if selected {
			hydrated = opts.HydrateFindings && v.store.reads != nil
			scans, err = hydratePassScanRows(ctx, qtx, sum.rec.PassID, sum.scanRows, hydrated)
			if err != nil && !db.IsDamaged(err) {
				return nil, err
			}
			damaged = errors.Join(damaged, err)
		}
		out = append(out, PassWithScans{
			Pass:             sum.rec,
			Scans:            scans,
			OwedOnPath:       sum.owedOnPath,
			Damaged:          errors.Join(sum.damaged, damaged),
			FindingsHydrated: hydrated,
		})
	}
	return out, nil
}

// ScopedScans lists authorized folder scans up to limit from the pinned snapshot.
func (v *PassReadView) ScopedScans(ctx context.Context, projectID, rootID, incarnation, canonicalPath string, limit int, hydrateFindings bool) ([]api.CodeScan, bool, error) {
	projectID = strings.TrimSpace(projectID)
	rootID = strings.TrimSpace(rootID)
	incarnation = strings.TrimSpace(incarnation)
	canonicalPath = strings.TrimSpace(canonicalPath)
	if v == nil || projectID == "" || rootID == "" || canonicalPath == "" {
		return nil, false, nil
	}
	if limit <= 0 {
		limit = 500
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	qtx, err := v.queries()
	if err != nil {
		return nil, false, err
	}
	folders, err := encodeFolders(canonicalPath)
	if err != nil {
		return nil, false, err
	}
	passes, err := qtx.ListFullPassesInOrder(ctx, db.ListFullPassesInOrderParams{
		ProjectID: projectID, RootID: rootID, Incarnation: incarnation, FoldersJson: folders,
	})
	if err != nil {
		return nil, false, err
	}
	encoded, err := encodePassOrder(passes)
	if err != nil {
		return nil, false, err
	}
	refs, err := qtx.ListScansWithPass(ctx, db.ListScansWithPassParams{
		CanonicalPath: canonicalPath, PassesJson: encoded, MaxScans: int64(limit) + 1,
	})
	if err != nil {
		return nil, false, err
	}
	truncated := len(refs) > limit
	if truncated {
		refs = refs[:limit]
	}
	out := make([]api.CodeScan, 0, len(refs))
	for _, ref := range refs {
		row, gErr := qtx.GetCodeScan(ctx, ref.ID)
		if gErr != nil {
			if db.IsNoRows(gErr) {
				continue
			}
			return nil, false, gErr
		}
		scan := codeScanFromRow(row)
		if _, hErr := hydrateStoredScan(ctx, qtx, scan, hydrateFindings); hErr != nil {
			return nil, false, hErr
		}
		scan.AssessmentID = ref.PassID
		out = append(out, *scan)
	}
	return out, truncated, nil
}

// ScanByID loads and hydrates one scan on the pinned snapshot.
func (v *PassReadView) ScanByID(ctx context.Context, scanID string) (*api.CodeScan, error) {
	scanID = strings.TrimSpace(scanID)
	if v == nil || scanID == "" {
		return nil, nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	qtx, err := v.queries()
	if err != nil {
		return nil, err
	}
	row, err := qtx.GetCodeScan(ctx, scanID)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return hydrateStoredScan(ctx, qtx, codeScanFromRow(row), true)
}

// SessionScans loads the scans that a session asked for, oldest first, or only
// the one that scanID names, from the pinned snapshot. A scan has its stored
// counts, and its findings, without their history, if withFindings names its
// folder.
func (v *PassReadView) SessionScans(ctx context.Context, sessionID, scanID string, withFindings func(canonicalPath string) bool) ([]api.CodeScan, error) {
	sessionID = strings.TrimSpace(sessionID)
	scanID = strings.TrimSpace(scanID)
	if v == nil || sessionID == "" {
		return nil, nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	qtx, err := v.queries()
	if err != nil {
		return nil, err
	}
	states, err := qtx.ListSessionScanStates(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	out := make([]api.CodeScan, 0, len(states))
	for _, state := range states {
		if scanID != "" && state.ID != scanID {
			continue
		}
		row, err := qtx.GetCodeScan(ctx, state.ID)
		if err != nil {
			return nil, err
		}
		scan, err := hydrateStoredScan(ctx, qtx, codeScanFromRow(row), false)
		if err != nil {
			return nil, err
		}
		if scan.DetailPrunedAt == "" && scan.FindingSetID != "" && withFindings(scan.CanonicalPath) {
			if scan.Findings, err = loadFindingEntries(ctx, qtx, scan.FindingSetID); err != nil {
				return nil, err
			}
		}
		out = append(out, *scan)
	}
	return out, nil
}

// ResolveScanPass resolves the newest authorized pass binding scanID on the
// pinned snapshot without loading findings.
func (v *PassReadView) ResolveScanPass(ctx context.Context, projectID, rootID, incarnation, canonicalPath, scanID string) (string, bool, error) {
	projectID = strings.TrimSpace(projectID)
	rootID = strings.TrimSpace(rootID)
	incarnation = strings.TrimSpace(incarnation)
	canonicalPath = strings.TrimSpace(canonicalPath)
	scanID = strings.TrimSpace(scanID)
	if v == nil || projectID == "" || rootID == "" || scanID == "" {
		return "", false, nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	qtx, err := v.queries()
	if err != nil {
		return "", false, err
	}
	folders, err := encodeFolders(canonicalPath)
	if err != nil {
		return "", false, err
	}
	passes, err := qtx.ListFullPassesInOrder(ctx, db.ListFullPassesInOrderParams{
		ProjectID: projectID, RootID: rootID, Incarnation: incarnation, FoldersJson: folders, ScanID: scanID,
	})
	if err != nil {
		return "", false, err
	}
	if len(passes) > 0 {
		return passes[0].ID, true, nil
	}
	outside, err := qtx.ListScansWithPass(ctx, db.ListScansWithPassParams{
		CanonicalPath: canonicalPath, ScanID: scanID, PassesJson: "[]", MaxScans: 1,
	})
	return "", len(outside) > 0 && err == nil, err
}

// UnplacedPasses lists the passes requested for canonicalPath that name no
// project, using the pinned snapshot.
func (v *PassReadView) UnplacedPasses(ctx context.Context, canonicalPath string) ([]UnplacedPass, error) {
	canonicalPath = strings.TrimSpace(canonicalPath)
	if v == nil || canonicalPath == "" {
		return nil, nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	qtx, err := v.queries()
	if err != nil {
		return nil, err
	}
	folders, err := encodeFolders(canonicalPath)
	if err != nil {
		return nil, err
	}
	passes, err := qtx.ListFullPassesInOrder(ctx, db.ListFullPassesInOrderParams{FoldersJson: folders})
	if err != nil {
		return nil, err
	}
	unplaced := make([]UnplacedPass, 0, len(passes))
	for _, pass := range passes {
		unplaced = append(unplaced, UnplacedPass{PassID: pass.ID, Damaged: pass.RootsState == passRootsUnreadable})
	}
	return unplaced, nil
}
