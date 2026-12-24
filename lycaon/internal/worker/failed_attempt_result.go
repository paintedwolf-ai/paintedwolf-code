package worker

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/pkg/api"
)

// failedAttemptResult reads only findings committed to this job's root worklog
// and the report that the host accepted from this job. Raw
// child input, command output and unaccepted model reports remain child-local.
func failedAttemptResult(ctx context.Context, q *db.Queries, jobID string) (api.WorkerResult, error) {
	result := api.WorkerResult{Status: "failed"}
	report := &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusBlocked}
	delivery, delivered, err := workerdeliveries.Read(ctx, q, jobID)
	if err != nil {
		return result, err
	}
	if delivered {
		report = delivery.Report.Report
		result.Grounding = delivery.Report.Grounding
		result.ReportEvaluated = true
	}
	notes, err := q.ListFailedWorkerFindingNotes(ctx, jobID)
	if err != nil {
		return result, err
	}
	var text strings.Builder
	text.WriteString("Worker coverage is incomplete.")
	if len(notes) > 0 {
		fmt.Fprintf(&text, " Retained %d committed worklog findings.", notes[0].Total)
		for _, note := range notes {
			fmt.Fprintf(&text, "\nFinding %d: %s (%s)", note.ID, note.Summary, note.Ref)
		}
	}
	if report.Brief != "" {
		text.WriteString("\n")
		text.WriteString(report.Brief)
	}
	report.Brief = text.String()
	report.LegStatus = api.CompletionLegStatusBlocked
	result.Summary = report.Brief
	result.CompletionReport = report
	return result, nil
}
