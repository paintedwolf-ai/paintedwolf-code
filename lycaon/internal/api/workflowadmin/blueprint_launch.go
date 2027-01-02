package workflowadmin

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/plantasks"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/workerplan"
	workflowblueprints "github.com/lycaon/lycaon/internal/workflow/blueprints"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *BlueprintRoutes) HandleApproveBlueprint(w http.ResponseWriter, r *http.Request) {
	p, path, ok := s.blueprintAddress(w, r)
	if !ok {
		return
	}
	projectID := p.ID
	var req wire.BlueprintApproveRequest
	if err := httpio.DecodeJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}

	rm := s.Workflows
	projectPath := project.PrimaryRootPath(p)
	ctx, action := actionoutcome.CaptureOperation(r.Context(), wire.ContinuationActionPlanApproval, projectID, path, strings.TrimSpace(req.WorkflowRunID), strconv.FormatInt(req.ExpectedRevision, 10), strings.TrimSpace(req.ContentDigest))
	run, err := rm.Approvals.ApprovePlan(ctx, projectID, path, projectPath, req.WorkflowRunID, req.ExpectedRevision, req.ContentDigest)
	if err != nil {
		if errors.Is(err, blueprint.ErrNotFound) {
			s.responses.Fail(w, wire.ApiErrorCodeBlueprintNotFound, "blueprint not found")
			return
		}
		if errors.Is(err, runstate.ErrNotFound) {
			s.responses.Fail(w, wire.ApiErrorCodeWorkflowRunNotFound, "workflow run not found")
			return
		}
		var tasksErr *plantasks.GraphError
		if errors.As(err, &tasksErr) {
			details := map[string]any{"reason": tasksErr.Reason, "problem": tasksErr.Message()}
			if tasksErr.Task != "" {
				details["task"] = tasksErr.Task
			}
			if tasksErr.Other != "" {
				details["other_task"] = tasksErr.Other
			}
			s.responses.FailDetails(w, wire.ApiErrorCodeHumanApprovalNotReady, details, tasksErr.Message())
			return
		}
		if errors.Is(err, runstate.ErrHumanApprovalNotReady) {
			s.responses.Fail(w, wire.ApiErrorCodeHumanApprovalNotReady, "human approval is not ready")
			return
		}
		if errors.Is(err, runstate.ErrRevisionConflict) {
			s.responses.Fail(w, wire.ApiErrorCodeWorkflowRevisionConflict, "workflow run changed; reload it")
			return
		}
		if errors.Is(err, runstate.ErrBlueprintApprovalConflict) {
			s.responses.Fail(w, wire.ApiErrorCodeBlueprintContentConflict, "blueprint changed; reload it")
			return
		}
		if errors.Is(err, runstate.ErrNoActiveRun) {
			s.responses.Fail(w, wire.ApiErrorCodeWorkflowRunNotActive, "no active workflow run")
			return
		}
		s.responses.InternalError(w, r, err)
		return
	}
	continuationID := s.RunControl.commitAction(ctx, action, run)
	out, err := s.Blueprints.Get(r.Context(), projectID, path)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	_ = rm.Blueprints.SyncBlueprintTranscript(r.Context(), projectID, out.Path, false)
	response := *out
	workerplan.PopulateBlueprintTasks(&response)
	response.ContinuationID = continuationID
	httpio.WriteJSON(w, http.StatusOK, response)
}

func (s *BlueprintRoutes) HandleLaunchBlueprint(w http.ResponseWriter, r *http.Request) {
	rm := s.Workflows
	proj, path, ok := s.blueprintAddress(w, r)
	if !ok {
		return
	}
	projectID := proj.ID
	var req wire.LaunchBlueprintRequest
	if _, err := httpio.DecodeOptionalJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	source, err := s.Blueprints.Get(r.Context(), projectID, path)
	if err != nil {
		if errors.Is(err, blueprint.ErrNotFound) {
			s.responses.Fail(w, wire.ApiErrorCodeBlueprintNotFound, "blueprint not found")
			return
		}
		s.responses.InternalError(w, r, err)
		return
	}
	sourceContent := source.Content
	sourcePath := source.Path

	p, ok := requestscope.ProjectByID(s.Projects, s.responses, w, r, source.ProjectID)
	if !ok {
		return
	}
	projectDir := project.PrimaryRootPath(p)
	manifests, err := s.blueprintCatalogManifests(r.Context(), projectDir)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	target, err := workflowblueprints.ResolveLaunchTarget(source.Path, req.TargetWorkflowID, manifests)
	if err != nil {
		s.writeBlueprintLaunchError(w, r, err)
		return
	}

	posture := wire.SessionPostureSpec
	if ip := strings.TrimSpace(target.InitialPosture); ip != "" {
		posture = wire.SessionPosture(ip)
	}
	sess, err := s.SessionAdmin.MaterializeSession(r.Context(), wire.CreateSessionRequest{
		ProjectID: source.ProjectID,
		Posture:   posture,
	})
	if err != nil {
		s.SessionAdmin.WriteSessionCreationError(w, r, err)
		return
	}
	keepSession := false
	cleanupCtx := context.WithoutCancel(r.Context())
	defer func(ctx context.Context) {
		if !keepSession {
			s.SessionAdmin.DiscardMaterializedSession(ctx, sess.ID)
		}
	}(cleanupCtx)
	projectDir = strings.TrimSpace(sess.WorkspacePath)
	if projectDir == "" {
		projectDir = project.PrimaryRootPath(p)
	}

	run, seed, err := rm.Blueprints.LaunchFromBlueprint(r.Context(), sess.ID, source, target, s.Blueprints, projectDir, req.DeferStart)
	if err != nil {
		s.writeBlueprintLaunchError(w, r, err)
		return
	}
	reloaded, err := s.Blueprints.Get(r.Context(), source.ProjectID, sourcePath)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	if reloaded.Content != sourceContent {
		s.responses.InternalError(w, r, errors.New("source blueprint mutated during launch"))
		return
	}
	resp := wire.LaunchBlueprintResponse{
		SessionID:   sess.ID,
		BlueprintID: seed.ID,
	}
	if run != nil {
		if err := s.Topology.StartOrchestratedTopologyForRun(r.Context(), sess.ID, run); err != nil {
			slog.ErrorContext(r.Context(), "workflowadmin: start orchestrated topology after blueprint launch failed",
				"session_id", sess.ID,
				"run_id", run.ID,
				"error", err,
			)
			if held := rm.Children.HoldForRecovery(context.WithoutCancel(r.Context()), run, err); held != nil {
				run = held
			}
		}
		resp.WorkflowRunID = run.ID
	}
	keepSession = true
	httpio.WriteJSON(w, http.StatusCreated, resp)
}

func (s *BlueprintRoutes) writeBlueprintLaunchError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, runstate.ErrBlueprintLaunchIncompatible):
		s.responses.Fail(w, wire.ApiErrorCodeBlueprintLaunchIncompatible, "this blueprint cannot launch the selected workflow")
	case errors.Is(err, runstate.ErrBlueprintLaunchUnsupported):
		s.responses.Fail(w, wire.ApiErrorCodeBlueprintLaunchUnsupported, "this workflow cannot launch from a blueprint")
	default:
		s.RunControl.WriteWorkflowError(w, r, err)
	}
}
