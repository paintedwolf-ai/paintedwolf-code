package coordinationrecords

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
)

// DeliverySource lists what the jobs of a worker's session delivered.
type DeliverySource interface {
	OfSession(ctx context.Context, sessionID string) ([]workerdeliveries.Delivery, error)
}

// readDeliveries returns the reading session's own deliveries. What other
// workers delivered is in worker_reports.
func (d Deps) readDeliveries(ctx context.Context, req recordrelations.Request) ([]recordrelations.DeliveriesRow, []recordrelations.Incomplete, error) {
	deliveries, err := d.Deliveries.OfSession(ctx, d.SessionID)
	if err != nil {
		return nil, nil, err
	}
	taskID, filtered := req.Equal["task_id"].(string)
	out := make([]recordrelations.DeliveriesRow, 0, len(deliveries))
	for _, delivery := range deliveries {
		if filtered && delivery.JobID != taskID {
			continue
		}
		report := delivery.Report.Report
		out = append(out, recordrelations.DeliveriesRow{
			TaskId:            delivery.JobID,
			LegStatus:         string(report.LegStatus),
			Summary:           report.Brief,
			Findings:          jsonPtr(report.Findings),
			CoverageGaps:      jsonPtr(report.CoverageGaps),
			CoverageReview:    jsonPtr(report.CoverageReview),
			Verification:      jsonPtr(report.Verification),
			CitedUrls:         jsonPtr(report.CitedURLs),
			CitedResults:      jsonPtr(report.CitedResults),
			ObjectivesMet:     jsonPtr(report.ObjectivesMet),
			RemainingRisk:     jsonPtr(report.RemainingRisk),
			SuggestedNextTask: strPtr(report.SuggestedNextTask),
			DeliveredAt:       delivery.AcceptedAt.UTC().Format(time.RFC3339Nano),
			RowUntrusted:      true,
		})
	}
	return out, nil, nil
}
