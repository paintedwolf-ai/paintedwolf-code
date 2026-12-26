package progressclosure

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

const unreadableResultReportSummary = "its report couldn't be read"

// Reconciliation returns all settled, unaccounted succeeded worker results for
// root (whether or not a reply has already shown them), for notices and
// next-request state.
func (m *Service) Reconciliation(ctx context.Context, root string) (*progress.Reconciliation, error) {
	return m.reconciliation(ctx, nil, root, false)
}

// ReconciliationTx returns all settled, unaccounted succeeded worker results
// for root inside tx, for update_progress responses.
func (m *Service) ReconciliationTx(ctx context.Context, tx *sql.Tx, root string) (*progress.Reconciliation, error) {
	return m.reconciliation(ctx, tx, root, false)
}

// PresentedReconciliation returns only settled, unaccounted succeeded worker
// results that a stored reply has already shown, for tool-start refusals.
func (m *Service) PresentedReconciliation(ctx context.Context, root string) (*progress.Reconciliation, error) {
	return m.reconciliation(ctx, nil, root, true)
}

func (m *Service) reconciliation(ctx context.Context, tx *sql.Tx, root string, onlyPresented bool) (*progress.Reconciliation, error) {
	if m == nil {
		return nil, nil
	}
	root = strings.TrimSpace(root)
	if root == "" {
		return nil, nil
	}
	rows, err := m.accounts.ListUnaccountedSucceededTx(ctx, tx, root)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	var (
		jobs        []string
		settled     []string
		unaccounted []progress.UnaccountedResult
	)
	for _, row := range rows {
		if onlyPresented && !row.Presented {
			continue
		}
		summary, include := decodeRowSummary(row)
		if !include {
			continue
		}
		jobs = append(jobs, row.JobID)
		detail := strings.TrimSpace(row.Brief)
		if summary == unreadableResultReportSummary {
			detail = unreadableResultReportSummary
		}
		if entry := formatSettledEntry(row.WorkerName, row.AgentType, detail); entry != "" {
			settled = append(settled, entry)
		}
		unaccounted = append(unaccounted, progress.UnaccountedResult{
			Handle:  strings.TrimSpace(row.ResultID),
			Worker:  strings.TrimSpace(row.WorkerName),
			Summary: runeclamp.Clamp(summary, 160),
		})
	}
	if len(jobs) == 0 {
		return nil, nil
	}
	slices.Sort(jobs)
	return &progress.Reconciliation{
		Jobs:        jobs,
		Settled:     settled,
		Unaccounted: unaccounted,
	}, nil
}

func decodeRowSummary(row workerrecords.UnaccountedSucceededResult) (string, bool) {
	raw := strings.TrimSpace(row.ResultJSON)
	if raw == "" {
		return unreadableResultReportSummary, true
	}
	var result api.WorkerResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return unreadableResultReportSummary, true
	}
	status, declared := result.DeclaredStatus()
	if !declared {
		return unreadableResultReportSummary, true
	}
	if !status.IsSucceeded() {
		return "", false
	}
	if s := strings.TrimSpace(result.Summary); s != "" {
		return s, true
	}
	return strings.TrimSpace(row.Brief), true
}

func formatSettledEntry(name, agent, detail string) string {
	name, agent, detail = strings.TrimSpace(name), strings.TrimSpace(agent), strings.TrimSpace(detail)
	entry := agent
	if name != "" {
		entry = "`" + name + "`"
		if agent != "" {
			entry += " (" + agent + ")"
		}
	}
	if detail != "" {
		if entry == "" {
			entry = detail
		} else {
			entry += ": " + detail
		}
	}
	return entry
}

// AcknowledgeTx resolves result handles in coordinator history and records durable
// accounting inside tx.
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
		if errors.Is(err, workerrecords.ErrResultNotFound) || errors.Is(err, workerrecords.ErrCoordinatorOnly) {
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
	return progress.AckOutcome{AccountedJobIDs: jobIDs}, nil
}
