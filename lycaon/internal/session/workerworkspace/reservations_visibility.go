package workerworkspace

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/pkg/api"
)

// maxReservationPromptRunes bounds the one-line brief shown beside a reservation.
const maxReservationPromptRunes = 48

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
		path := row.Path
		jobID := strings.TrimSpace(row.Agent)
		if path == "" || jobID == "" {
			continue
		}
		out = append(out, api.BoardReservationEntry{
			RootID:   row.RootID,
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
		if !attached[hold.RootID] {
			continue
		}
		out = append(out, inject.ReservedPath{Path: hold.Path, Worker: worker, LegLabel: hold.LegLabel})
	}
	return out, nil
}

// OtherWorkers reports whether a worker's chat has other workers that have not
// ended. A worker's own other rounds are not others, also while one waits
// without a chat of its own.
func (m *Service) OtherWorkers(ctx context.Context, childSessionID string) (inject.OtherWorkers, error) {
	if m == nil || m.siblings == nil || m.store == nil {
		return inject.OtherWorkersNone, nil
	}
	child, err := m.store.Get(ctx, strings.TrimSpace(childSessionID))
	if err != nil {
		return inject.OtherWorkersUnread, fmt.Errorf("worker session: %w", err)
	}
	if child == nil || strings.TrimSpace(child.ParentSessionID) == "" {
		return inject.OtherWorkersNone, nil
	}
	jobs, err := m.siblings.ListBySession(ctx, child.ProjectID, child.ParentSessionID)
	if err != nil {
		return inject.OtherWorkersUnread, fmt.Errorf("workers of the chat: %w", err)
	}
	own := func(job api.WorkerTask) bool {
		return job.ID == workercontext.Job(ctx) || job.ChildSessionID == child.ID
	}
	worker := ""
	if i := slices.IndexFunc(jobs, own); i >= 0 {
		worker = jobs[i].WorkerRecordID
	}
	for _, job := range jobs {
		if !job.Status.IsTerminal() && !own(job) && (worker == "" || job.WorkerRecordID != worker) {
			return inject.OtherWorkersOpen, nil
		}
	}
	return inject.OtherWorkersNone, nil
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
