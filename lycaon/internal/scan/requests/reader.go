package requests

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/pkg/api"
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
				row, err := readRow(ctx, queries, item, req.Reads("scan_ids") || req.Reads("state"))
				if err != nil {
					return err
				}
				out = append(out, row)
			}
			return nil
		})
		if err != nil || !req.Reads("state") {
			return out, nil, err
		}
		gaps, err := s.settlePasses(ctx, out)
		return out, gaps, err
	}
}

// settlePasses marks the requests whose pass has nothing left to run.
func (s *Rows) settlePasses(ctx context.Context, rows []recordrelations.ScanRequestsRow) ([]recordrelations.Incomplete, error) {
	var gaps []recordrelations.Incomplete
	for i := range rows {
		if rows[i].PassId == nil || *rows[i].State != string(StateStarted) {
			continue
		}
		pass, err := s.Passes.PassRecord(ctx, *rows[i].PassId)
		if errors.Is(err, scanbase.ErrCorruptPassRoots) {
			gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonUnreadable, Subject: *rows[i].PassId, Count: 1})
			continue
		}
		if err != nil {
			return nil, err
		}
		if pass == nil || pass.State == scanbase.PassStateSettled {
			rows[i].State = text(stateSettled)
		}
	}
	return gaps, nil
}

func readRow(ctx context.Context, queries *db.Queries, item db.ScanRequests, withScans bool) (recordrelations.ScanRequestsRow, error) {
	scans, state := item.ScanIdsJson, item.State
	if withScans {
		ids, settled, err := scansOf(ctx, queries, item)
		if err != nil {
			return recordrelations.ScanRequestsRow{}, err
		}
		if settled {
			state = stateSettled
		}
		if scans, err = encode(ids); err != nil {
			return recordrelations.ScanRequestsRow{}, err
		}
	}
	return recordrelations.ScanRequestsRow{
		RequestId: item.ID, Categories: &item.CategoriesJson, Paths: text(item.PathsJson.String), State: &state,
		PassId: text(item.PassID), ScanIds: &scans, SelectionFault: text(item.SelectionFault), Error: text(item.Error),
		CreatedAt: &item.CreatedAt, RowUntrusted: item.SelectionFault != "" || item.Error != "",
	}, nil
}

// scansOf lists the scans that answer a request, and reports whether a request
// without a pass has none left to wait for. A replaced scan is answered by the
// scan that took its place.
func scansOf(ctx context.Context, queries *db.Queries, item db.ScanRequests) ([]string, bool, error) {
	if item.PassID != "" {
		started, err := queries.ListFullPassScans(ctx, item.PassID)
		if err != nil {
			return nil, false, err
		}
		ids := make([]string, len(started))
		for i, scan := range started {
			ids[i] = scan.ID
		}
		return ids, false, nil
	}
	var ids []string
	if err := json.Unmarshal([]byte(item.ScanIdsJson), &ids); err != nil {
		return nil, false, fmt.Errorf("read the scans of request %s: %w", item.ID, err)
	}
	settled := State(item.State) == StateStarted
	for i := range ids {
		for {
			scan, err := queries.GetScanSuccession(ctx, ids[i])
			if db.IsNoRows(err) {
				break
			}
			if err != nil {
				return nil, false, err
			}
			if scan.ReplacementScanID != "" && scan.ReplacementScanID != ids[i] {
				ids[i] = scan.ReplacementScanID
				continue
			}
			settled = settled && scanbase.StatusTerminal(api.CodeScanStatus(scan.Status))
			break
		}
	}
	return ids, settled, nil
}

func text(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
