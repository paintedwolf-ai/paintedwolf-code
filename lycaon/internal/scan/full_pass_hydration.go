package scan

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// fullPassRoot is the series state every pass of one root reads its waiting members from.
type fullPassRoot struct {
	series map[string]SeriesRow
	busy   map[string]bool
}

func loadFullPassRootWith(ctx context.Context, q *db.Queries, seriesStore *SeriesStore, canonicalPath string) (fullPassRoot, error) {
	seriesRows, err := listSeriesForPath(ctx, q, seriesStore, canonicalPath)
	if err != nil {
		return fullPassRoot{}, err
	}
	open, err := q.OpenScansForPath(ctx, canonicalPath)
	if err != nil {
		return fullPassRoot{}, err
	}
	root := fullPassRoot{series: make(map[string]SeriesRow, len(seriesRows)), busy: make(map[string]bool, len(open))}
	for _, series := range seriesRows {
		root.series[series.ScannerID] = series
	}
	for _, scan := range open {
		root.busy[db.StringFromNull(scan.ScannerID)] = true
	}
	return root, nil
}

func fullPassRootWith(ctx context.Context, q *db.Queries, seriesStore *SeriesStore, cache map[string]fullPassRoot, canonicalPath string) (fullPassRoot, error) {
	if canonicalPath == "" {
		return fullPassRoot{}, nil
	}
	if root, loaded := cache[canonicalPath]; loaded {
		return root, nil
	}
	root, err := loadFullPassRootWith(ctx, q, seriesStore, canonicalPath)
	if err != nil {
		return fullPassRoot{}, err
	}
	cache[canonicalPath] = root
	return root, nil
}

func memberPhasesWith(
	ctx context.Context,
	q *db.Queries,
	seriesStore *SeriesStore,
	passID, canonicalPath string,
	scanners []string,
	requiredRoots []RequiredRoot,
	obligations []FullPassMemberObligation,
	scans []api.CodeScan,
	roots map[string]fullPassRoot,
) (map[FullPassTarget]api.FullPassMemberPhase, error) {
	targets := PassTargets(canonicalPath, scanners, requiredRoots)
	newest := make(map[FullPassTarget]*api.CodeScan, len(scans))
	for i := range scans {
		key := FullPassTarget{CanonicalPath: scans[i].CanonicalPath, ScannerID: scans[i].ScannerID}
		if _, seen := newest[key]; !seen {
			newest[key] = &scans[i]
		}
	}
	obligationByTarget := make(map[FullPassTarget]FullPassObligationState, len(obligations))
	for _, ob := range obligations {
		if ob.State == FullPassObligationNotStarted || ob.State == FullPassObligationPutBack {
			obligationByTarget[FullPassTarget{CanonicalPath: ob.CanonicalPath, ScannerID: ob.ScannerID}] = ob.State
		}
	}
	if roots == nil {
		roots = make(map[string]fullPassRoot)
	}
	phases := make(map[FullPassTarget]api.FullPassMemberPhase, len(targets))
	for _, target := range targets {
		root, err := fullPassRootWith(ctx, q, seriesStore, roots, target.CanonicalPath)
		if err != nil {
			return nil, err
		}
		series := root.series[target.ScannerID]
		obligation := obligationByTarget[target]
		if obligation == "" {
			obligation = FullPassObligationDone
		}
		phases[target] = fullPassMemberPhase(passID, newest[target], series, obligation, root.busy[target.ScannerID])
	}
	return phases, nil
}

func readFullPassWith(ctx context.Context, q *db.Queries, seriesStore *SeriesStore, row db.SecurityFullPasses, roots map[string]fullPassRoot) (FullPass, error) {
	return readFullPassWithHydration(ctx, q, seriesStore, row, roots, false)
}

func readFullPassWithHydration(ctx context.Context, q *db.Queries, seriesStore *SeriesStore, row db.SecurityFullPasses, roots map[string]fullPassRoot, hydrateFindings bool) (FullPass, error) {
	var scanners []string
	if err := json.Unmarshal([]byte(row.ScannersJson), &scanners); err != nil {
		return FullPass{}, fmt.Errorf("full pass %s scanners: %w", row.ID, err)
	}
	requiredRoots, err := parseRequiredRoots(row.ID, row.RequiredRootsJson)
	if err != nil {
		return FullPass{}, err
	}
	targets := PassTargets(row.CanonicalPath, scanners, requiredRoots)
	// Read obligations before scans inside the caller's snapshot so a concurrent
	// scan bind cannot leave scans empty while obligations report done.
	obligations, err := listFullPassMemberObligations(ctx, q, seriesStore, row.ID, "", "")
	if err != nil {
		return FullPass{}, err
	}
	scanRows, err := q.ListFullPassScans(ctx, row.ID)
	if err != nil {
		return FullPass{}, err
	}
	// Rows arrive newest first; a replacement run supersedes its predecessor within its (folder, scanner) pair.
	newest := make(map[FullPassTarget]*api.CodeScan, len(scanRows))
	scans := make([]api.CodeScan, 0, len(scanRows))
	for _, scanRow := range scanRows {
		scan, err := codeScanFromRow(scanRow)
		if err != nil {
			return FullPass{}, err
		}
		key := FullPassTarget{CanonicalPath: scan.CanonicalPath, ScannerID: scan.ScannerID}
		if _, seen := newest[key]; seen {
			continue
		}
		if hydrateFindings {
			if _, err := hydrateStoredScan(ctx, q, scan, true); err != nil {
				return FullPass{}, err
			}
		} else if _, err := hydrateScanFacts(ctx, q, scan); err != nil {
			return FullPass{}, err
		}
		// A reused execution is projected in the pass that requested this read.
		scan.AssessmentID = row.ID
		newest[key] = scan
		scans = append(scans, *scan)
	}
	phases, err := memberPhasesWith(ctx, q, seriesStore, row.ID, row.CanonicalPath, scanners, requiredRoots, obligations, scans, roots)
	if err != nil {
		return FullPass{}, err
	}
	requestedAt, err := db.ParseTime(row.RequestedAt)
	if err != nil {
		return FullPass{}, fmt.Errorf("full pass %s request time: %w", row.ID, err)
	}
	startedAt, err := db.ParseTime(row.StartedAt)
	if err != nil {
		return FullPass{}, fmt.Errorf("full pass %s start time: %w", row.ID, err)
	}
	pass := FullPass{
		ID: row.ID, CanonicalPath: row.CanonicalPath, Trigger: api.ScanTrigger(row.Trigger),
		RequestedAt: requestedAt, StartedAt: startedAt,
		StartOrder:    row.StartOrder,
		Members:       make([]FullPassMember, 0, len(targets)),
		RequiredRoots: requiredRoots,
	}
	for _, target := range targets {
		pass.Members = append(pass.Members, FullPassMember{
			CanonicalPath: target.CanonicalPath,
			ScannerID:     target.ScannerID,
			Phase:         phases[target],
			Scan:          newest[target],
		})
	}
	return pass, nil
}

func readFullPassByIDWith(ctx context.Context, q *db.Queries, seriesStore *SeriesStore, passID string) (*FullPass, error) {
	row, err := q.GetFullPass(ctx, passID)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	pass, err := readFullPassWith(ctx, q, seriesStore, row, nil)
	if err != nil {
		return nil, err
	}
	return &pass, nil
}

func (s *FullPassStore) fullPasses(ctx context.Context, q *db.Queries, rows []db.SecurityFullPasses) ([]FullPass, error) {
	roots := make(map[string]fullPassRoot)
	out := make([]FullPass, 0, len(rows))
	for _, row := range rows {
		pass, err := s.readFullPass(ctx, q, row, roots)
		if err != nil {
			return nil, err
		}
		out = append(out, pass)
	}
	return out, nil
}

func (s *FullPassStore) readFullPass(ctx context.Context, q *db.Queries, row db.SecurityFullPasses, roots map[string]fullPassRoot) (FullPass, error) {
	return readFullPassWith(ctx, q, s.series, row, roots)
}
