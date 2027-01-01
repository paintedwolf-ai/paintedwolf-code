// Package requests is the scan_requests relation: a scan that an agent asked
// for. The request is stored in the commit that asks, and the scan starts after
// it, so a start that the app did not finish is finished when it opens again.
package requests

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// State is how far a request has come.
type State string

const (
	StateRequested State = "requested"
	StateStarted   State = "started"
	StateFailed    State = "failed"
)

// stateSettled is what a started request reads as once its scans have ended. It
// is never stored.
const stateSettled = "settled"

// Rows stores the requests and starts their scans.
type Rows struct {
	Database    db.Handle
	Coordinator scanbase.ScanCoordinator
	Registry    scanbase.CodeScannerRegistry
	Full        scanbase.FullScanRequester
	Passes      *scanbase.FullPassStore
	Settings    *settings.SecurityScannersStore
}

var (
	_ recordcommits.Service  = (*Rows)(nil)
	_ recordcommits.Notified = (*Rows)(nil)
)

func (s *Rows) off() bool { return s.Settings != nil && !s.Settings.Effective().Enabled }

// Act states which categories of which files are scanned.
func (s *Rows) Act(r recordrelations.WriteRequest) (recordcommits.Act, error) {
	row, err := decode(r)
	if err != nil {
		return recordcommits.Act{}, err
	}
	act := recordcommits.Act{Args: map[string]any{"categories": row.Categories}}
	if len(row.Paths) > 0 {
		act.Args["paths"] = row.Paths
	}
	for _, file := range row.Files {
		act.Files = append(act.Files, recordcommits.ActFile{Path: file})
	}
	return act, nil
}

// Validate refuses a request that was never completed.
func (s *Rows) Validate(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, _ recordcommits.Owed, requests []recordrelations.WriteRequest) error {
	for _, r := range requests {
		if _, err := decode(r); err != nil {
			return err
		}
	}
	return nil
}

// Apply stores the requests. Committed starts them.
func (s *Rows) Apply(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	out := make([]recordcommits.RowResult, len(requests))
	for i, r := range requests {
		row, err := decode(r)
		if err != nil {
			return nil, err
		}
		id, _ := r.ID.(string)
		params := db.InsertScanRequestParams{
			ID: id, SessionID: c.SessionID, SelectionFault: row.SelectionFault, CreatedAt: timelayout.Format(time.Now().UTC()),
		}
		if params.CategoriesJson, err = encode(row.Categories); err != nil {
			return nil, err
		}
		if params.StartJson, err = encode(row.Start); err != nil {
			return nil, err
		}
		if row.Paths != nil {
			paths, err := encode(row.Paths)
			if err != nil {
				return nil, err
			}
			params.PathsJson = sql.NullString{String: paths, Valid: true}
		}
		if err := db.New(tx).InsertScanRequest(ctx, params); err != nil {
			return nil, err
		}
		out[i] = recordcommits.RowResult{RowID: id, Changed: true, Outcome: string(StateRequested)}
	}
	return out, nil
}

// Committed starts the scans, so that the command which asked can read what
// became of them.
func (s *Rows) Committed(ctx context.Context, _ recordcommits.Commit, rows []recordcommits.RowResult) {
	for _, row := range rows {
		if err := s.Start(ctx, row.RowID); err != nil {
			slog.ErrorContext(ctx, "scan request not started", "request_id", row.RowID, "error", err)
		}
	}
}

// Recover starts the requests that were stored and not started.
func (s *Rows) Recover(ctx context.Context) error {
	ids, err := db.New(s.Database).ListUnstartedScanRequests(ctx)
	if err != nil {
		return err
	}
	return bootrecovery.Each(ctx, "scan_request", ids, func(id string) string { return id }, s.Start)
}

// Start runs a stored request and stores what became of it. Starting one again
// finds the pass or the scans that the first start made.
func (s *Rows) Start(ctx context.Context, id string) error {
	queries := db.New(s.Database)
	stored, err := queries.GetScanRequest(ctx, id)
	if err != nil || State(stored.State) != StateRequested {
		return err
	}
	ids, err := s.run(ctx, stored)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return errors.Join(err, ctx.Err())
	}
	scans, encodeErr := encode(ids)
	if encodeErr != nil {
		return errors.Join(err, encodeErr)
	}
	return queries.FailScanRequest(ctx, db.FailScanRequestParams{ID: id, Error: err.Error(), ScanIdsJson: scans})
}

// run starts what was asked for. An error comes with the scans started before it.
func (s *Rows) run(ctx context.Context, stored db.ScanRequests) ([]string, error) {
	ids := []string{}
	var what start
	if err := json.Unmarshal([]byte(stored.StartJson), &what); err != nil {
		return ids, fmt.Errorf("read scan request: %w", err)
	}
	if len(what.Targets) == 0 {
		// The pass and the request are linked in one transaction.
		_, err := s.Full.RequestFull(ctx, what.Folder, nil, api.ScanTriggerScanPack, scanbase.FullScanContext{
			SessionID: what.SessionID, ProjectID: what.ProjectID, Categories: what.Categories, RequestID: stored.ID,
		})
		return ids, err
	}
	for _, t := range what.Targets {
		records, err := s.enqueue(ctx, what.SessionID, t)
		for _, record := range records {
			ids = append(ids, record.ID)
		}
		if err != nil {
			return ids, err
		}
	}
	encoded, err := encode(ids)
	if err != nil {
		return ids, err
	}
	return ids, db.New(s.Database).StartScanRequestAsScans(ctx, db.StartScanRequestAsScansParams{ID: stored.ID, ScanIdsJson: encoded})
}

func (s *Rows) enqueue(ctx context.Context, sessionID string, t target) ([]*api.CodeScan, error) {
	policyRoot := scanbase.PolicyRoot(t.Folder, t.Worker)
	selected := scanbase.SelectedScanners(ctx, s.Registry, policyRoot).ForCategories(t.Categories).Scanners(scanbase.LogUnreadSelection(ctx, policyRoot))
	scanners := make([]scanbase.ScannerMeta, 0, len(t.Scanners))
	for _, id := range t.Scanners {
		i := slices.IndexFunc(selected, func(m scanbase.ScannerMeta) bool { return m.ID == id })
		if i < 0 {
			return nil, fmt.Errorf("scanner %s is no longer selected for this project", id)
		}
		scanners = append(scanners, selected[i])
	}
	return scanbase.EnqueueMatchingScanners(ctx, s.Coordinator, scanners, scanbase.EnqueueRequest{
		WorkerSource: t.Worker, ProjectDir: t.Folder, Paths: t.Paths, TargetKind: api.ScanTargetPaths,
		SourceSnapshotID: t.SnapshotID, HeadSHA: t.HeadSHA, SessionID: sessionID, Trigger: api.ScanTriggerScanPack,
	})
}

func decode(r recordrelations.WriteRequest) (prepared, error) {
	var row prepared
	if r.Op != recordrelations.RequestInsert {
		return row, fmt.Errorf("scan requests do not take %s", r.Op)
	}
	if err := json.Unmarshal(r.Prepared, &row); err != nil {
		return row, fmt.Errorf("%w: scan request %d: %w", recordcommits.ErrPreparedUnreadable, r.Position, err)
	}
	return row, nil
}

func encode(v any) (string, error) {
	raw, err := literaljson.Marshal(v)
	return strings.TrimSpace(string(raw)), err
}
