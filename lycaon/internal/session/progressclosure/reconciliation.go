package progressclosure

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// Reconciliation returns the results the root session's checklist waits for, or
// nil when it waits for none.
func (m *Service) Reconciliation(ctx context.Context, root string) (*progress.Reconciliation, error) {
	return m.read(ctx, root, false)
}

// Shown returns those of them that a message has shown the session. Only these
// may hold its work back.
func (m *Service) Shown(ctx context.Context, root string) (*progress.Reconciliation, error) {
	return m.read(ctx, root, true)
}

func (m *Service) read(ctx context.Context, root string, onlyShown bool) (*progress.Reconciliation, error) {
	if m == nil || strings.TrimSpace(root) == "" {
		return nil, nil
	}
	tx, err := m.accounts.ReadSnapshot(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the results a checklist waits for: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := m.accounts.ChecklistResultsTx(ctx, tx, strings.TrimSpace(root))
	if err != nil {
		return nil, fmt.Errorf("read the results a checklist waits for: %w", err)
	}
	jobs := make([]string, len(rows))
	for i, row := range rows {
		jobs[i] = row.JobID
	}
	standings, err := workeroutcomes.ReadResultStandings(ctx, tx, jobs)
	if err != nil {
		return nil, err
	}
	var out progress.Reconciliation
	for _, row := range rows {
		if (onlyShown && row.Shown == 0) || !waitsFor(row, standings[row.JobID]) {
			continue
		}
		out.Jobs = append(out.Jobs, row.JobID)
		out.Settled = append(out.Settled, describe(row))
		out.Unaccounted = append(out.Unaccounted, progress.UnaccountedResult{
			Handle: row.ResultID, Worker: row.WorkerName, Summary: runeclamp.Clamp(cmp.Or(strings.TrimSpace(row.Summary), strings.TrimSpace(row.Brief)), 160),
		})
	}
	if len(out.Jobs) == 0 {
		return nil, nil
	}
	return &out, nil
}

// waitsFor reports a finish that is its coordinator's to account for. A result
// that cannot be read is not taken for one that needs nothing.
func waitsFor(row db.ListChecklistResultsRow, standing workeroutcomes.JobStanding) bool {
	switch standing.Kind {
	case workeroutcomes.StandingUnreadable:
		return true
	case workeroutcomes.StandingKnown:
		return standing.Standing.StartsCoordinatorTurn() && api.WorkerSummaryStatus(row.Status).IsSucceeded()
	case workeroutcomes.StandingRunning, workeroutcomes.StandingGone:
	}
	return false
}

func describe(row db.ListChecklistResultsRow) string {
	entry := "`" + row.WorkerName + "` (" + row.AgentType + ")"
	if brief := strings.TrimSpace(row.Brief); brief != "" {
		entry += ": " + brief
	}
	return entry
}

// stoppedWorker names the worker behind a result when it stopped with work left.
func (m *Service) stoppedWorker(ctx context.Context, actor workerrecords.Actor, handle string) (string, error) {
	if m.stoppedWithWorkLeft == nil {
		return "", nil
	}
	name, stopped, err := m.stoppedWithWorkLeft(ctx, actor, handle)
	if err != nil || !stopped {
		return "", err
	}
	return name, nil
}
