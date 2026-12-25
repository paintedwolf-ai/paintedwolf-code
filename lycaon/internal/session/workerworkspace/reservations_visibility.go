package workerworkspace

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/pkg/api"
)

// maxReservationPromptRunes bounds the one-line brief shown beside a reservation.
const maxReservationPromptRunes = 48

// ReservationEntries returns handoff reservations for pack_board peer digest.
// The board is advisory, so it shows no holds when they cannot be read.
func (m *Service) ReservationEntries(sessionID string) []api.BoardReservationEntry {
	entries, err := m.Reservations(context.Background(), sessionID)
	if err != nil {
		return nil
	}
	return entries
}

// Reservations returns a coordinator session's active path holds.
func (m *Service) Reservations(ctx context.Context, sessionID string) ([]api.BoardReservationEntry, error) {
	if m == nil || m.calls == nil {
		return nil, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, nil
	}
	rows, err := m.calls.ListActiveReservations(ctx, sessionID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	out := make([]api.BoardReservationEntry, 0, len(rows))
	for _, row := range rows {
		path := strings.TrimSpace(row.Path)
		jobID := strings.TrimSpace(row.Agent)
		if path == "" || jobID == "" {
			continue
		}
		out = append(out, api.BoardReservationEntry{
			Path:     path,
			JobID:    jobID,
			LegLabel: m.legLabel(jobID),
		})
	}
	return out, nil
}

// PeerReservations returns the paths sibling workers hold in the folders this
// worker works in, the same ones path_reservations gives it.
func (m *Service) PeerReservations(ctx context.Context, childSessionID string) ([]inject.ReservedPath, error) {
	if m == nil || m.calls == nil || m.store == nil {
		return nil, nil
	}
	childSessionID = strings.TrimSpace(childSessionID)
	if childSessionID == "" {
		return nil, nil
	}
	child, err := m.store.Get(ctx, childSessionID)
	if err != nil {
		return nil, fmt.Errorf("worker session: %w", err)
	}
	if child == nil || strings.TrimSpace(child.ParentSessionID) == "" {
		return nil, nil
	}
	holds, err := m.Reservations(ctx, child.ParentSessionID)
	if err != nil || len(holds) == 0 {
		return nil, err
	}
	roots, err := m.BoardRoots(ctx, child)
	if err != nil {
		return nil, fmt.Errorf("worker folders: %w", err)
	}
	attached := projectroot.AttachedRootIDs(roots)
	ownJob := strings.TrimSpace(workercontext.Job(ctx))
	ownWorker := m.names.Name(ctx, ownJob)
	out := make([]inject.ReservedPath, 0, len(holds))
	for _, hold := range holds {
		if hold.JobID == ownJob {
			continue
		}
		// The worker's own earlier rounds are not siblings.
		worker := m.names.Name(ctx, hold.JobID)
		if ownWorker != "" && worker == ownWorker {
			continue
		}
		folder, err := m.taskRoot(ctx, hold.JobID)
		if err != nil {
			return nil, fmt.Errorf("folder of the holding task: %w", err)
		}
		if rootID, _ := projectroot.BindWorkerPath(roots, folder, hold.Path); !attached[rootID] {
			continue
		}
		out = append(out, inject.ReservedPath{Path: hold.Path, Worker: worker, LegLabel: hold.LegLabel})
	}
	return out, nil
}

func (m *Service) taskRoot(ctx context.Context, jobID string) (string, error) {
	if m.tasks == nil {
		return "", nil
	}
	task, found, err := m.tasks.ReadTask(ctx, jobID)
	if err != nil || !found || task == nil {
		return "", err
	}
	return task.WorkspaceRootID, nil
}

func (m *Service) legLabel(jobID string) string {
	if m == nil || m.tasks == nil {
		return ""
	}
	task, ok := m.tasks.Get(strings.TrimSpace(jobID))
	if !ok || task == nil {
		return ""
	}
	if leg := strings.TrimSpace(task.LegID); leg != "" {
		return leg
	}
	prompt := strings.TrimSpace(task.Brief)
	if prompt == "" {
		return ""
	}
	if i := strings.IndexByte(prompt, '\n'); i >= 0 {
		prompt = strings.TrimSpace(prompt[:i])
	}
	return runeclamp.Clamp(prompt, maxReservationPromptRunes)
}
