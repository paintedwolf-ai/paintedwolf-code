package app

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

func watchChoiceError(field, message string) error {
	return &watch.ValidationError{Code: policycode.WatchConditionInvalid, Field: field, Fields: []string{field}, Message: message}
}

func resolveWatchExecution(ctx context.Context, b *serveBuilder, sw watch.StandingWatch) (string, error) {
	model := sw.ModelID
	if sw.Target.Kind == api.StandingWatchTargetKindExistingChat {
		if b.storage.Sessions == nil || b.storage.Sessions.Sessions == nil {
			return "", watchChoiceError("target.session_id", "choose an available project chat")
		}
		sess, err := b.storage.Sessions.Sessions.Get(ctx, sw.Target.SessionID)
		if err != nil {
			return "", err
		}
		if sess == nil || sess.ProjectID != sw.ProjectID || sess.ArchivedAt != nil || sess.IsWorkerChild() {
			return "", watchChoiceError("target.session_id", "choose an available project chat")
		}
		if sess.ProviderID != "" && sess.Model != "" {
			model = sess.ProviderID + ":" + sess.Model
		} else {
			_, model, _ = standingProjectDefaults(b, sw.Authority.RootPaths)
		}
	} else if sw.WorkflowID != "" && sw.WorkflowID != api.DefaultWorkflowID {
		if b.workflows == nil || b.workflows.Manager == nil {
			return "", watchChoiceError("workflow_id", "choose an available workflow")
		}
		if _, _, err := watchWorkflow(ctx, b.workflows.Manager.Ambient, sw.Authority.ProjectDir, "", sw.WorkflowID); err != nil {
			return "", err
		}
	}
	providerID, name := splitProviderModelID(model)
	if providerID == "" || name == "" {
		return "", watchChoiceError("model_id", "choose a provider and model or configure a project default")
	}
	if err := b.providers.Service.ValidateModelRef(ctx, llm.ModelRef{ProviderID: providerID, Model: name}, llm.PolicySlotCoordinator); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", watchChoiceError("model_id", "choose a model available to the project coordinator")
	}
	return model, nil
}

// Registry.List orders versions newest first. Explicit versions never fall through to another selection.
func watchWorkflow(ctx context.Context, ambient *workflow.Ambient, projectDir, sessionID, selection string) (string, string, error) {
	unavailable := watchChoiceError("workflow_id", "choose a registered, startable workflow")
	if ambient == nil || ambient.Resolver == nil {
		return "", "", unavailable
	}
	registry, err := ambient.Resolver.Registry(ctx, projectDir, sessionID)
	if err != nil {
		return "", "", err
	}
	id, version, pinned := strings.Cut(selection, "@")
	var candidates []workflowdef.Manifest
	if pinned {
		manifest, err := registry.Get(id, version)
		if err != nil {
			return "", "", unavailable
		}
		candidates = []workflowdef.Manifest{manifest}
	} else {
		candidates = registry.List()
	}
	for _, manifest := range candidates {
		if manifest.ID != id || manifest.Retired {
			continue
		}
		if err := ambient.Resolver.ValidateUserFacingStart(ctx, projectDir, sessionID, id, manifest.Version); err == nil {
			return id, manifest.Version, nil
		}
	}
	return "", "", unavailable
}

func attachWatchWorkflow(ctx context.Context, ambient *workflow.Ambient, sessionID string, sw watch.StandingWatch) error {
	if sw.Target.Kind == api.StandingWatchTargetKindExistingChat || sw.WorkflowID == "" || sw.WorkflowID == api.DefaultWorkflowID {
		_, err := ambient.EnsureSessionWorkflow(ctx, sessionID)
		return err
	}
	id, version, err := watchWorkflow(ctx, ambient, sw.Authority.ProjectDir, sessionID, sw.WorkflowID)
	if err != nil {
		return err
	}
	active, err := ambient.Runs.ActiveBySession(ctx, sessionID)
	if err != nil {
		return err
	}
	key := workflowdef.ManifestKey(id, version)
	if active != nil {
		if workflowdef.ManifestKey(active.WorkflowID, active.WorkflowVersion) == key {
			return nil
		}
		return watchChoiceError("workflow_id", "the new chat is already using a different workflow")
	}
	started, err := ambient.StartAmbient(ctx, sessionID, id, version)
	if err != nil {
		return err
	}
	if started == nil || workflowdef.ManifestKey(started.WorkflowID, started.WorkflowVersion) != key {
		return watchChoiceError("workflow_id", "the selected workflow could not start")
	}
	return nil
}
