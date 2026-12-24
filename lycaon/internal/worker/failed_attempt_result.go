package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// latestAcceptedReport reads the report the host accepted for a job and when;
// it is nil when there is none.
func latestAcceptedReport(ctx context.Context, q *db.Queries, jobID string) (*api.WorkerReportAcceptance, string, error) {
	row, err := q.LatestAcceptedWorkerReport(ctx, jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var acceptance api.WorkerReportAcceptance
	if err := json.Unmarshal([]byte(row.Acceptance), &acceptance); err != nil {
		return nil, "", err
	}
	if acceptance.WorkerID != jobID || acceptance.Report == nil || acceptance.Grounding == nil {
		return nil, "", nil
	}
	return &acceptance, row.AcceptedAt, nil
}

// failedAttemptResult reads only findings committed to this job's root worklog
// and a host-accepted report attached to this job's child tool result. Raw
// child input, command output and unaccepted model reports remain child-local.
func failedAttemptResult(ctx context.Context, q *db.Queries, jobID string) (api.WorkerResult, error) {
	result := api.WorkerResult{Status: "failed"}
	report := &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusBlocked}
	acceptance, _, err := latestAcceptedReport(ctx, q, jobID)
	if err != nil {
		return result, err
	}
	if acceptance != nil {
		report = acceptance.Report
		result.Grounding = acceptance.Grounding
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
