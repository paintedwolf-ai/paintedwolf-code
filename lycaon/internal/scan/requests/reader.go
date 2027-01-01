package requests

import (
	"context"
	"database/sql"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// BindReader lists the requests of one session.
func (s *Rows) BindReader(readers *recordrelations.Readers, sessionID string) {
	readers.ScanRequests = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanRequestsRow, []recordrelations.Incomplete, error) {
		if sessionID == "" {
			return nil, nil, nil
		}
		wanted, _ := req.Equal["request_id"].(string)
		var out []recordrelations.ScanRequestsRow
		err := db.InReadSnapshot(ctx, s.Database, func(tx *sql.Tx) error {
			queries := db.New(tx)
			stored, err := queries.ListSessionScanRequests(ctx, db.ListSessionScanRequestsParams{SessionID: sessionID, RequestID: wanted})
			if err != nil {
				return err
			}
			for _, item := range stored {
				row, err := readRow(ctx, queries, item, req.Reads("scan_ids"))
				if err != nil {
					return err
				}
				out = append(out, row)
			}
			return nil
		})
		return out, nil, err
	}
}

func readRow(ctx context.Context, queries *db.Queries, item db.ScanRequest, withScans bool) (recordrelations.ScanRequestsRow, error) {
	scans := item.ScanIdsJson
	if withScans && item.PassID != "" {
		started, err := queries.ListFullPassScans(ctx, item.PassID)
		if err != nil {
			return recordrelations.ScanRequestsRow{}, err
		}
		ids := make([]string, len(started))
		for i, scan := range started {
			ids[i] = scan.ID
		}
		if scans, err = encode(ids); err != nil {
			return recordrelations.ScanRequestsRow{}, err
		}
	}
	return recordrelations.ScanRequestsRow{
		RequestId: item.ID, Categories: &item.CategoriesJson, Paths: text(item.PathsJson.String), State: &item.State,
		PassId: text(item.PassID), ScanIds: &scans, SelectionFault: text(item.SelectionFault), Error: text(item.Error),
		CreatedAt: &item.CreatedAt, RowUntrusted: item.SelectionFault != "" || item.Error != "",
	}, nil
}

func text(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
