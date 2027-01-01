// Package deliverytest reads worker deliveries from what a test holds in memory.
package deliverytest

import (
	"context"

	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/pkg/api"
)

type reports func() []*api.WorkerReportAcceptance

func (r reports) Get(_ context.Context, jobID string) (workerdeliveries.Delivery, bool, error) {
	for _, report := range r() {
		if report.WorkerID == jobID {
			return workerdeliveries.Delivery{JobID: jobID, Report: report}, true, nil
		}
	}
	return workerdeliveries.Delivery{}, false, nil
}

// Of reads the given reports.
func Of(accepted ...*api.WorkerReportAcceptance) workerdeliveries.Reader {
	return reports(func() []*api.WorkerReportAcceptance { return accepted })
}

// FromCalls reads the reports that the results of a scripted transcript carry.
func FromCalls(transcript func() []api.Message) workerdeliveries.Reader {
	return reports(func() []*api.WorkerReportAcceptance {
		var out []*api.WorkerReportAcceptance
		for _, msg := range transcript() {
			if msg.ToolResult != nil && msg.ToolResult.WorkerReport != nil {
				out = append(out, msg.ToolResult.WorkerReport)
			}
		}
		return out
	})
}
