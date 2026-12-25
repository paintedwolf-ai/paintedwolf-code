package catalog

import (
	"context"
	"errors"
	"fmt"
	"strings"

	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type SessionReader interface {
	Get(context.Context, string) (*api.Session, error)
}

// Registry merges request-scoped tiers with the explicitly supplied host registry.
func (r Resolver) Registry(ctx context.Context, projectDir, sessionID string) (*workflowdef.Registry, error) {
	base, _, err := r.Resolve(ctx, projectDir, sessionID)
	if err != nil {
		return nil, err
	}
	if r.Overlay == nil {
		return base, nil
	}
	overlay := r.Overlay.All()
	if len(overlay) == 0 {
		return base, nil
	}
	entries := base.All()
	merged := make(map[string]workflowdef.Manifest, len(entries)+len(overlay))
	for key, manifest := range entries {
		merged[key] = manifest
	}
	for key, manifest := range overlay {
		merged[key] = manifest
	}
	return workflowdef.NewRegistry(merged), nil
}

func (r Resolver) ForSession(ctx context.Context, projectDir, sessionID, workflowID, version string) (workflowdef.Manifest, error) {
	registry, err := r.Registry(ctx, projectDir, sessionID)
	if err != nil {
		return workflowdef.Manifest{}, err
	}
	return registry.Get(workflowID, version)
}

func (r Resolver) SessionScoped(ctx context.Context, projectDir, sessionID, workflowID, version string) (bool, error) {
	_, scopes, err := r.Resolve(ctx, projectDir, sessionID)
	return scopes[workflowdef.ManifestKey(workflowID, version)] == string(api.WorkflowScopeSession), err
}

func (r Resolver) ForRun(ctx context.Context, run *api.WorkflowRun) (workflowdef.Manifest, error) {
	if run == nil {
		return workflowdef.Manifest{}, fmt.Errorf("workflow run required")
	}
	unavailable := &runstate.WorkflowVersionUnavailableError{WorkflowID: run.WorkflowID, Version: run.WorkflowVersion}
	if r.Runs != nil {
		data, err := r.Runs.RunManifest(ctx, run.ID)
		if err != nil {
			return workflowdef.Manifest{}, err
		}
		if data != "" {
			m, err := workflowdef.DecodeRunManifest(data)
			if err != nil {
				unavailable.StoredDefinition = fmt.Errorf("read stored workflow: %w", err)
				return workflowdef.Manifest{}, unavailable
			}
			if workflowdef.ManifestKey(m.ID, m.Version) != workflowdef.ManifestKey(run.WorkflowID, run.WorkflowVersion) {
				unavailable.StoredDefinition = fmt.Errorf("stored workflow differs from run %s", run.ID)
				return workflowdef.Manifest{}, unavailable
			}
			return m, nil
		}
	}
	projectDir, err := r.ProjectDirForRun(ctx, run)
	if err != nil {
		return workflowdef.Manifest{}, err
	}
	manifest, err := r.ForSession(ctx, projectDir, run.SessionID, run.WorkflowID, run.WorkflowVersion)
	if errors.Is(err, workflowdef.ErrUnknownWorkflow) {
		return workflowdef.Manifest{}, unavailable
	}
	return manifest, err
}

func (r Resolver) ProjectDirForRun(ctx context.Context, run *api.WorkflowRun) (string, error) {
	if run == nil {
		return "", nil
	}
	return r.ProjectDir(ctx, run.SessionID)
}

// ProjectDir names the folder a chat works in, empty when it has none.
func (r Resolver) ProjectDir(ctx context.Context, sessionID string) (string, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return "", nil
	}
	var unread error
	if r.Sessions != nil {
		session, err := r.Sessions.Get(ctx, sessionID)
		if err == nil && session != nil && strings.TrimSpace(session.WorkspacePath) != "" {
			return strings.TrimSpace(session.WorkspacePath), nil
		}
		unread = err
	}
	if r.ProjectDirFallback != nil {
		dir, err := r.ProjectDirFallback(ctx, sessionID)
		if dir = strings.TrimSpace(dir); err == nil && dir != "" {
			return dir, nil
		}
		unread = errors.Join(unread, err)
	}
	return "", runstate.Unread("project folder of chat", unread)
}
