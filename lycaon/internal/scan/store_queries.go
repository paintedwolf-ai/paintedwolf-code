package scan

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

func (s *ReadStore) readOne(ctx context.Context, fetch func(*db.Queries) (db.CodeScans, error)) (*api.CodeScan, error) {
	var out *api.CodeScan
	err := s.tx.readSnapshot(ctx, func(qtx *db.Queries) error {
		row, err := fetch(qtx)
		if db.IsNoRows(err) {
			return nil
		}
		if err != nil {
			return err
		}
		out, err = storedScanFromRow(ctx, qtx, row, true)
		return err
	})
	return out, err
}

func (s *ReadStore) readMany(ctx context.Context, fetch func(*db.Queries) ([]db.CodeScans, error)) ([]api.CodeScan, error) {
	var out []api.CodeScan
	err := s.tx.readSnapshot(ctx, func(qtx *db.Queries) error {
		rows, err := fetch(qtx)
		if err != nil {
			return err
		}
		scans := make([]api.CodeScan, 0, len(rows))
		for _, row := range rows {
			scan, err := storedScanFromRow(ctx, qtx, row, true)
			if err != nil {
				return err
			}
			scans = append(scans, *scan)
		}
		out = scans
		return nil
	})
	return out, err
}

// Get returns a scan by id, or (nil, nil) when no row exists.
func (s *ReadStore) Get(ctx context.Context, id string) (*api.CodeScan, error) {
	return s.readOne(ctx, func(q *db.Queries) (db.CodeScans, error) {
		return q.GetCodeScan(ctx, id)
	})
}

// State returns a scan without its result, or (nil, nil) when no row exists.
func (s *ReadStore) State(ctx context.Context, id string) (*api.CodeScan, error) {
	var out *api.CodeScan
	err := s.tx.readSnapshot(ctx, func(qtx *db.Queries) error {
		row, err := qtx.GetCodeScan(ctx, id)
		if db.IsNoRows(err) {
			return nil
		}
		if err != nil {
			return err
		}
		scan, err := scanStateFromRow(row)
		if err != nil {
			return err
		}
		if _, err := hydrateScanFacts(ctx, qtx, scan); err != nil {
			return err
		}
		out = scan
		return nil
	})
	return out, err
}

// Folder returns the canonical folder a scan read, or "" when no row exists.
func (s *ReadStore) Folder(ctx context.Context, id string) (string, error) {
	folder, err := s.tx.queries.GetScanCanonicalPath(ctx, id)
	if db.IsNoRows(err) {
		return "", nil
	}
	return folder, err
}

// FindReusableByPathScanner returns matching active or complete evidence.
func (s *ReadStore) FindReusableByPathScanner(ctx context.Context, canonicalPath, snapshotID, scannerID, reuseKey string) (*api.CodeScan, error) {
	canonicalPath = strings.TrimSpace(canonicalPath)
	scannerID = strings.TrimSpace(scannerID)
	snapshotID = strings.TrimSpace(snapshotID)
	if canonicalPath == "" || scannerID == "" {
		return nil, nil
	}
	scan, err := s.readOne(ctx, func(q *db.Queries) (db.CodeScans, error) {
		return q.FindReusableScanByPathScanner(ctx, db.FindReusableScanByPathScannerParams{
			CanonicalPath:    canonicalPath,
			ScannerID:        db.NullString(scannerID),
			SourceSnapshotID: snapshotID,
			ReuseKey:         strings.TrimSpace(reuseKey),
		})
	})
	if err != nil || !AnswersRequest(scan) {
		return nil, err
	}
	return scan, nil
}

// OpenScansForPath returns pending or running scans for a path across all triggers.
func (s *ReadStore) OpenScansForPath(ctx context.Context, canonicalPath string) ([]api.CodeScan, error) {
	return s.readMany(ctx, func(q *db.Queries) ([]db.CodeScans, error) {
		return q.OpenScansForPath(ctx, canonicalPath)
	})
}

// ListOpenIDs names every pending or running scan.
func (s *ReadStore) ListOpenIDs(ctx context.Context) ([]string, error) {
	return s.tx.queries.ListOpenScanIDs(ctx)
}

// ListByCanonicalPath returns scans for one canonical path.
func (s *ReadStore) ListByCanonicalPath(ctx context.Context, canonicalPath string) ([]api.CodeScan, error) {
	return s.readMany(ctx, func(q *db.Queries) ([]db.CodeScans, error) {
		return q.ListScansByCanonicalPath(ctx, canonicalPath)
	})
}

// ListByWorkflowRunID returns scans bound to a workflow run, newest first.
func (s *ReadStore) ListByWorkflowRunID(ctx context.Context, workflowRunID string) ([]api.CodeScan, error) {
	workflowRunID = strings.TrimSpace(workflowRunID)
	if workflowRunID == "" {
		return nil, nil
	}
	scans, err := s.readMany(ctx, func(q *db.Queries) ([]db.CodeScans, error) {
		return q.ListScansByWorkflowRunID(ctx, workflowRunID)
	})
	for i := range scans {
		scans[i].WorkflowRunID = workflowRunID
	}
	return scans, err
}

// ListBySessionID returns scans the session asked for, newest first.
func (s *ReadStore) ListBySessionID(ctx context.Context, sessionID string) ([]api.CodeScan, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, nil
	}
	scans, err := s.readMany(ctx, func(q *db.Queries) ([]db.CodeScans, error) {
		return q.ListScansBySessionID(ctx, sessionID)
	})
	for i := range scans {
		scans[i].SessionID = sessionID
	}
	return scans, err
}

// SessionScanStates returns the state of each scan the session asked for.
func (s *ReadStore) SessionScanStates(ctx context.Context, sessionID string) ([]db.ListSessionScanStatesRow, error) {
	return s.tx.queries.ListSessionScanStates(ctx, strings.TrimSpace(sessionID))
}

// LatestCompleteForSessionSnapshot returns the newest complete scan bound to sessionID for a snapshot.
func (s *ReadStore) LatestCompleteForSessionSnapshot(ctx context.Context, sessionID, snapshotID string, categories []api.ScanCategory) (*api.CodeScan, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, fmt.Errorf("session_id required")
	}
	categoriesJSON, err := categoriesJSON(categories)
	if err != nil {
		return nil, err
	}
	scan, err := s.readOne(ctx, func(q *db.Queries) (db.CodeScans, error) {
		return q.LatestCompleteScanForSessionSnapshot(ctx, db.LatestCompleteScanForSessionSnapshotParams{
			SessionID:        sessionID,
			CategoriesJson:   categoriesJSON,
			SourceSnapshotID: strings.TrimSpace(snapshotID),
		})
	})
	if scan != nil {
		scan.SessionID = sessionID
	}
	return scan, err
}

// FindInFlightForSessionSnapshot returns a matching pending or running scan bound to sessionID.
func (s *ReadStore) FindInFlightForSessionSnapshot(ctx context.Context, sessionID, snapshotID string, categories []api.ScanCategory, paths []string) (*api.CodeScan, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, nil
	}
	categoriesJSON, err := categoriesJSON(categories)
	if err != nil {
		return nil, err
	}
	pathsJSON, err := db.MarshalJSON(NormalizeScanPaths(paths))
	if err != nil {
		return nil, err
	}
	scan, err := s.readOne(ctx, func(q *db.Queries) (db.CodeScans, error) {
		return q.FindInFlightScanForSessionSnapshot(ctx, db.FindInFlightScanForSessionSnapshotParams{
			SessionID:        sessionID,
			CategoriesJson:   categoriesJSON,
			SourceSnapshotID: strings.TrimSpace(snapshotID),
			PathsJson:        pathsJSON.String,
		})
	})
	if scan != nil {
		scan.SessionID = sessionID
	}
	return scan, err
}

// LatestCompleteForDelegationSnapshot returns the newest complete scan for a delegation snapshot.
func (s *ReadStore) LatestCompleteForDelegationSnapshot(ctx context.Context, delegationID, snapshotID string, categories []api.ScanCategory) (*api.CodeScan, error) {
	if delegationID == "" {
		return nil, fmt.Errorf("delegation_id required")
	}
	categoriesJSON, err := categoriesJSON(categories)
	if err != nil {
		return nil, err
	}
	return s.readOne(ctx, func(q *db.Queries) (db.CodeScans, error) {
		return q.LatestCompleteScanForDelegationSnapshot(ctx, db.LatestCompleteScanForDelegationSnapshotParams{
			DelegationID:     delegationID,
			CategoriesJson:   categoriesJSON,
			SourceSnapshotID: strings.TrimSpace(snapshotID),
		})
	})
}

// FindInFlightForDelegationSnapshot returns a matching pending or running scan.
func (s *ReadStore) FindInFlightForDelegationSnapshot(ctx context.Context, delegationID, snapshotID string, categories []api.ScanCategory, paths []string) (*api.CodeScan, error) {
	if delegationID == "" {
		return nil, nil
	}
	categoriesJSON, err := categoriesJSON(categories)
	if err != nil {
		return nil, err
	}
	// Paths are part of the delegation snapshot identity.
	pathsJSON, err := db.MarshalJSON(NormalizeScanPaths(paths))
	if err != nil {
		return nil, err
	}
	return s.readOne(ctx, func(q *db.Queries) (db.CodeScans, error) {
		return q.FindInFlightScanForDelegationSnapshot(ctx, db.FindInFlightScanForDelegationSnapshotParams{
			DelegationID:     delegationID,
			CategoriesJson:   categoriesJSON,
			SourceSnapshotID: strings.TrimSpace(snapshotID),
			PathsJson:        pathsJSON.String,
		})
	})
}
