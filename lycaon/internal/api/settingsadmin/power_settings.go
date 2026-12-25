package settingsadmin

import (
	"context"
	"log/slog"
	"net/http"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/projectview"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/hostpower"
	"github.com/lycaon/lycaon/internal/project"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Handler) HandleGetPowerSettings(w http.ResponseWriter, r *http.Request) {
	httpio.WriteJSON(w, http.StatusOK, s.powerSettingsResponse(r.Context(), s.Power.Snapshot()))
}

func (s *Handler) HandleUpdatePowerSettings(w http.ResponseWriter, r *http.Request) {
	var raw map[string]any
	var req wire.UpdatePowerSettingsRequest
	if err := httpio.DecodeJSONWithRaw(w, r, &req, &raw); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	if _, ok := raw["keep_awake_while_working"]; ok {
		enabled := false
		if raw["keep_awake_while_working"] != nil {
			enabled = req.KeepAwakeWhileWorking
		}
		if err := s.Service.Power.PutKeepAwakeWhileWorking(enabled); err != nil {
			s.responses.InternalError(w, r, err)
			return
		}
		s.Power.SetEnabled(enabled)
		projectview.PublishSettings(s.Events, s.Projects, r.Context(), wire.SettingsAreaPower, "global", "", "updated")
	}
	httpio.WriteJSON(w, http.StatusOK, s.powerSettingsResponse(r.Context(), s.Power.Snapshot()))
}

func (s *Handler) runningGitChanges(ctx context.Context) []wire.RunningGitChange {
	running, _ := gitstate.Running()
	if len(running) == 0 {
		return nil
	}
	// Without the projects a change is still named, by its folder.
	projects, err := s.Projects.List(ctx)
	if err != nil {
		slog.WarnContext(ctx, "projects of running Git changes unavailable", "err", err)
	}
	changes := make([]wire.RunningGitChange, 0, len(running))
	for _, change := range running {
		changes = append(changes, wire.RunningGitChange{Command: change.Command, ProjectName: changedProjectName(projects, change.Dir)})
	}
	return changes
}

// changedProjectName finds the project by the repository, because a chat's
// worktree lies outside the project folder.
func changedProjectName(projects []project.Project, dir string) string {
	if repo, ok := gitrepo.Discover(dir); ok && filepath.Base(repo.CommonDir) == ".git" {
		dir = filepath.Dir(repo.CommonDir)
	}
	for _, p := range projects {
		for _, root := range p.Roots {
			if contains(root.Path, dir) || contains(dir, root.Path) {
				return p.Name
			}
		}
	}
	return filepath.Base(dir)
}

func contains(folder, path string) bool {
	rel, err := filepath.Rel(folder, path)
	return err == nil && filepath.IsLocal(rel)
}

func (s *Handler) powerSettingsResponse(ctx context.Context, status hostpower.Status) wire.PowerSettingsResponse {
	resp := wire.PowerSettingsResponse{
		KeepAwakeWhileWorking: status.Enabled,
		Supported:             status.Supported,
		Inhibiting:            status.Inhibiting,
		ActiveWorkCount:       status.ActiveWorkCount,
		LastError:             status.LastError,
		GitChanges:            s.runningGitChanges(ctx),
	}
	if s.Sessions != nil && s.Sessions.ProjectControl != nil {
		if procs, err := s.Sessions.ProjectControl.AllRunningBackgroundProcesses(ctx); err == nil && len(procs) > 0 {
			resp.BackgroundProcesses = procs
		}
	}
	return resp
}
