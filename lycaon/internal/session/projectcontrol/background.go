package projectcontrol

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/pkg/api"
)

type hydratedSessionMeta struct {
	id       string
	title    string
	archived bool
}

func (m *Service) resolveOwningSessionMeta(
	ctx context.Context,
	sessionID, rootSessionID string,
	cache map[string]hydratedSessionMeta,
) hydratedSessionMeta {
	ownerID := strings.TrimSpace(rootSessionID)
	if ownerID == "" && m != nil {
		ownerID, _ = sessiontree.RootOf(ctx, m.sessionStore, sessionID)
	}
	if ownerID == "" {
		return hydratedSessionMeta{}
	}
	if cached, ok := cache[ownerID]; ok {
		return cached
	}
	meta := hydratedSessionMeta{id: ownerID}
	if m != nil && (m.sessionStore != nil) {
		if sess, err := m.sessionStore.Get(ctx, ownerID); err == nil && sess != nil {
			meta.title = strings.TrimSpace(sess.Title)
			meta.archived = sess.ArchivedAt != nil
		} else if sessionID != "" && sessionID != ownerID {
			if sess, err := m.sessionStore.Get(ctx, sessionID); err == nil && sess != nil {
				meta.title = strings.TrimSpace(sess.Title)
				meta.archived = sess.ArchivedAt != nil
			}
		}
	}
	if cache != nil {
		cache[ownerID] = meta
	}
	return meta
}

func (m *Service) hydrateProjectProcess(
	ctx context.Context,
	row bgprocess.ProjectProcess,
	roots []projectroot.RootRef,
	sessionCache map[string]hydratedSessionMeta,
) api.ProjectBackgroundProcess {
	meta := m.resolveOwningSessionMeta(ctx, row.SessionID, row.RootSessionID, sessionCache)
	var rootID, workingDir string
	if attached, ok := projectroot.RootRefByID(roots, row.RootID); ok {
		rootID = attached.ID
	}
	if matched, rel, ok := projectroot.MatchRoot(roots, row.Cwd); ok {
		rootID = matched.ID
		workingDir = rel
	} else if strings.TrimSpace(row.Cwd) != "" {
		workingDir = row.Cwd
	}
	item := api.ProjectBackgroundProcess{
		ProcessID:       row.Handle,
		ProjectID:       row.ProjectID,
		SessionID:       meta.id,
		SessionTitle:    meta.title,
		SessionArchived: meta.archived,
		Command:         row.Command,
		RootID:          rootID,
		WorkingDir:      workingDir,
		Ports:           append([]string{}, row.Ports...),
		StartedAt:       row.StartedAt,
		EndedAt:         row.EndedAt,
		Running:         row.Running,
		Liveness:        row.Liveness,
	}
	if row.HasExit {
		code := row.ExitCode
		item.ExitCode = &code
		item.TerminationReason = api.BackgroundProcessTerminationReason(row.TerminationReason)
	}
	return item
}

// ListProjectBackground returns the running and recently ended background commands for projectID.
func (m *Service) ListProjectBackground(
	ctx context.Context,
	projectID string,
) (api.ProjectBackgroundProcessListResponse, error) {
	if m == nil || m.projects == nil {
		return api.ProjectBackgroundProcessListResponse{}, fmt.Errorf("project registry not configured")
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return api.ProjectBackgroundProcessListResponse{}, project.ErrNotFound
	}
	// A removal can leave a project without folders while its commands still run.
	p, err := project.GetForRemoval(ctx, m.projects, projectID)
	if err != nil {
		return api.ProjectBackgroundProcessListResponse{}, err
	}
	return m.listBackgroundOf(ctx, p), nil
}

func (m *Service) listBackgroundOf(ctx context.Context, p *project.Project) api.ProjectBackgroundProcessListResponse {
	roots := project.RootRefsFrom(p)
	if m.processes == nil {
		return api.ProjectBackgroundProcessListResponse{
			Processes: []api.ProjectBackgroundProcess{},
			Revision:  0,
		}
	}
	rows, rev := m.processes.ListProjectBackground(ctx, p.ID)
	sessionCache := make(map[string]hydratedSessionMeta, len(rows))
	items := make([]api.ProjectBackgroundProcess, 0, len(rows))
	for _, row := range rows {
		items = append(items, m.hydrateProjectProcess(ctx, row, roots, sessionCache))
	}
	return api.ProjectBackgroundProcessListResponse{
		Processes: items,
		Revision:  rev,
	}
}

// RunningProjectBackground returns the running background commands of a project
// that is being removed, including one whose earlier removal was interrupted.
func (m *Service) RunningProjectBackground(
	ctx context.Context,
	projectID string,
) ([]api.ProjectBackgroundProcess, error) {
	if m == nil || m.projects == nil {
		return nil, fmt.Errorf("project registry not configured")
	}
	p, err := project.GetForRemoval(ctx, m.projects, strings.TrimSpace(projectID))
	if err != nil {
		return nil, err
	}
	var running []api.ProjectBackgroundProcess
	for _, proc := range m.listBackgroundOf(ctx, p).Processes {
		if proc.Running {
			running = append(running, proc)
		}
	}
	return running, nil
}

// StopProjectBackgroundProcess stops a background command belonging to projectID, recording stopped_by_user.
func (m *Service) StopProjectBackgroundProcess(
	ctx context.Context,
	projectID, handle string,
) (*api.BackgroundProcessStopResult, error) {
	if m == nil || m.projects == nil {
		return nil, fmt.Errorf("project registry not configured")
	}
	projectID = strings.TrimSpace(projectID)
	handle = strings.TrimSpace(handle)
	if projectID == "" {
		return nil, project.ErrNotFound
	}
	if _, err := project.GetForRemoval(ctx, m.projects, projectID); err != nil {
		return nil, err
	}
	if m.processes == nil {
		return nil, bgprocess.ErrProcessNotFound
	}
	return m.processes.Lifecycle.StopProjectProcess(projectID, handle, bgprocess.TerminationStoppedByUser)
}

// FenceProjectBackground blocks new background command starts in projectID until the returned release function runs.
func (m *Service) FenceProjectBackground(projectID string) func() {
	if m == nil || m.processes == nil {
		return func() {}
	}
	return m.processes.Lifecycle.FenceProject(strings.TrimSpace(projectID))
}

// FenceRootBackground blocks new background command starts in folder of
// projectID until the returned release function runs.
func (m *Service) FenceRootBackground(projectID string, folder bgprocess.Folder) func() {
	if m == nil || m.processes == nil {
		return func() {}
	}
	return m.processes.Lifecycle.FenceRoot(strings.TrimSpace(projectID), folder)
}

// settledStop logs what an otherwise settled stop could not end. Nobody who deletes a
// project or removes a folder from it can do anything about such a program.
func settledStop(ctx context.Context, projectID string, err error) error {
	if !exec.OnlyProgramsLeft(err) {
		return err
	}
	slog.WarnContext(ctx, "a program of a project may still run", "project_id", projectID, "err", err)
	return nil
}

// StopProjectBackground stops and removes all background processes in projectID for project deletion.
func (m *Service) StopProjectBackground(ctx context.Context, projectID string) error {
	if m == nil || m.processes == nil {
		return nil
	}
	err := m.processes.Lifecycle.DisposeProject(ctx, strings.TrimSpace(projectID), bgprocess.TerminationProjectDeleted)
	return settledStop(ctx, projectID, err)
}

// AllRunningBackgroundProcesses returns every live background command across all active projects.
func (m *Service) AllRunningBackgroundProcesses(ctx context.Context) ([]api.ProjectBackgroundProcess, error) {
	if m == nil || m.processes == nil {
		return nil, nil
	}
	rows := m.processes.AllRunningBackgroundProcesses(ctx)
	if len(rows) == 0 {
		return nil, nil
	}
	rootsCache := make(map[string][]projectroot.RootRef)
	projectNames := make(map[string]string)
	sessionCache := make(map[string]hydratedSessionMeta, len(rows))
	items := make([]api.ProjectBackgroundProcess, 0, len(rows))
	for _, row := range rows {
		roots, ok := rootsCache[row.ProjectID]
		if !ok && m.projects != nil && row.ProjectID != "" {
			if p, err := m.projects.Get(ctx, row.ProjectID); err == nil && p != nil {
				roots = project.RootRefsFrom(p)
				projectNames[row.ProjectID] = p.Name
			}
			rootsCache[row.ProjectID] = roots
		}
		item := m.hydrateProjectProcess(ctx, row, roots, sessionCache)
		if name := projectNames[row.ProjectID]; name != "" {
			item.ProjectName = name
		}
		items = append(items, item)
	}
	return items, nil
}
