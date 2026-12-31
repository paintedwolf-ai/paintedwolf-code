package records

import (
	"context"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/pkg/api"
)

// readScanDetails returns the scans that the session asked for. A count is of
// the findings that the reader may see, and NULL until the scan has recorded any
// result and once that number is no longer known.
func (p *Provider) readScanDetails(ctx context.Context, scope SessionSummaryScope, req recordrelations.Request) ([]recordrelations.ScanDetailsRow, []recordrelations.Incomplete, error) {
	if !scope.admits() {
		return nil, withheldGap(string(recordrelations.ScanDetails), true), nil
	}
	if p.Passes == nil {
		return nil, nil, nil
	}
	counted := req.Reads("finding_count")
	var rows []recordrelations.ScanDetailsRow
	var gaps []recordrelations.Incomplete
	err := p.inView(ctx, func(view PassReadSession) error {
		if view == nil {
			return nil
		}
		scans, err := view.SessionScans(ctx, scope.SessionID, reqString(req, "id"), func(folder string) bool {
			return counted && scope.filtersPaths(folder)
		})
		if err != nil {
			return err
		}
		for _, scan := range scans {
			row := recordrelations.ScanDetailsRow{Id: scan.ID, Categories: marshalJSONPtr(scan.Categories)}
			if counted {
				visible, withheld := scope.narrow([]api.CodeScan{scan})
				for _, item := range visible {
					row.FindingCount = item.counts.Stored
					if !item.counts.Known && item.counts.Unchecked {
						gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonNotRetained, Subject: scan.ID, Count: 1})
					}
				}
				gaps = append(gaps, withheldGap(scan.ID, withheld)...)
			}
			rows = append(rows, row)
		}
		return nil
	})
	return rows, gaps, err
}
