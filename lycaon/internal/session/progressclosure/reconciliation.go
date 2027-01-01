package progressclosure

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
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
	return m.reconciliation(ctx, tx, root, onlyShown)
}

// ReconciliationTx is Reconciliation as tx sees it.
func (m *Service) ReconciliationTx(ctx context.Context, tx *sql.Tx, root string) (*progress.Reconciliation, error) {
	if m == nil {
		return nil, nil
	}
	return m.reconciliation(ctx, tx, root, false)
}

func (m *Service) reconciliation(ctx context.Context, tx *sql.Tx, root string, onlyShown bool) (*progress.Reconciliation, error) {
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

// AcknowledgeTx resolves result handles in coordinator history and accounts for
// them inside tx.
func (m *Service) AcknowledgeTx(ctx context.Context, tx *sql.Tx, root, principalID string, handles []string) (progress.AckOutcome, error) {
	if m == nil || len(handles) == 0 {
		return progress.AckOutcome{}, nil
	}
	root = strings.TrimSpace(root)
	principalID = strings.TrimSpace(principalID)
	if principalID == "" {
		principalID = root
	}
	actor := workerrecords.Actor{
		SessionID:   root,
		Role:        workerrecords.RoleCoordinator,
		PrincipalID: principalID,
	}
	var jobIDs []string
	var unknown []string
	for _, h := range handles {
		h = strings.TrimSpace(h)
		ref, err := m.accounts.ResolveResultForAckTx(ctx, tx, actor, h)
		if errors.Is(err, workerrecords.ErrResultNotFound) {
			unknown = append(unknown, h)
			continue
		}
		if err != nil {
			return progress.AckOutcome{}, err
		}
		if !slices.Contains(jobIDs, ref.JobID) {
			jobIDs = append(jobIDs, ref.JobID)
		}
	}
	if len(unknown) > 0 {
		return progress.AckOutcome{UnknownHandles: unknown}, nil
	}
	if err := m.accounts.AccountJobsTx(ctx, tx, jobIDs); err != nil {
		return progress.AckOutcome{}, err
	}
	var stoppedWorkers []string
	for _, h := range handles {
		name, err := m.stoppedWorker(ctx, actor, strings.TrimSpace(h))
		if err != nil {
			return progress.AckOutcome{}, err
		}
		if name != "" && !slices.Contains(stoppedWorkers, name) {
			stoppedWorkers = append(stoppedWorkers, name)
		}
	}
	return progress.AckOutcome{StoppedWithWorkLeft: stoppedWorkers}, nil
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
