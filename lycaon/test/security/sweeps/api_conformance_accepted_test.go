package sweeps

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"

	"github.com/google/uuid"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *conformanceSweep) checkAccepted(ctx context.Context, ex conformanceExchange) error {
	ctx, cancel := context.WithTimeout(ctx, conformanceRequestBudget)
	defer cancel()
	switch ex.req.op.ID {
	case "createProjectRemoval":
		return s.checkFixtureRemoval(ctx, ex)
	case "cancelProjectRemoval":
		return s.checkAcceptedProjectRemovalCancel(ctx, ex)
	case "promoteProject":
		return s.checkAcceptedPromotion(ctx, ex)
	case "createSession", "sendPrompt", "invokeSessionCommand", "cancelWorker", "reserveHomeStart":
		return s.checkAcceptedChat(ctx, ex)
	case "createProjectSourceEntry", "copyProjectSource", "renameProjectSource", "deleteProjectSource",
		"undoProjectSourceHistory", "redoProjectSourceHistory", "retrySourceOperation", "requestFileBriefing", "startFullScan":
		return s.checkAcceptedFiles(ctx, ex)
	default:
		return fmt.Errorf("accepted operation has no completion check")
	}
}

func (s *conformanceSweep) checkAcceptedPromotion(ctx context.Context, ex conformanceExchange) error {
	var request wire.PromoteProjectRequest
	if err := json.Unmarshal(ex.req.body, &request); err != nil {
		return err
	}
	if err := s.host.Server.WaitForBackground(ctx); err != nil {
		return err
	}
	read := s.send(ctx, conformanceRequest{op: s.op("getProject"), probe: "promotion completion", params: ex.req.params})
	var project wire.Project
	if read.status != http.StatusOK || json.Unmarshal(read.body, &project) != nil ||
		project.ID != ex.req.params["id"] || project.IsDraft || project.Promotion != nil {
		return fmt.Errorf("promotion did not settle into a saved project")
	}
	want, err := os.Stat(request.RootPath)
	if err != nil {
		return err
	}
	for _, root := range project.Roots {
		if root.IsPrimary {
			got, err := os.Stat(root.Path)
			if err == nil && os.SameFile(want, got) {
				return nil
			}
		}
	}
	return fmt.Errorf("saved project has no primary root at the requested destination")
}

// Acceptance starts detached work. Check this project's operation before
// clearLocalData can remove the evidence of its outcome.
func (s *conformanceSweep) checkFixtureRemoval(ctx context.Context, ex conformanceExchange) error {
	projectID := s.fixture.project.ID
	if ex.status != http.StatusAccepted || ex.req.params["id"] != projectID {
		return fmt.Errorf("expected fixture project acceptance, status=%d project_match=%t", ex.status, ex.req.params["id"] == projectID)
	}
	var request wire.ProjectRemovalRequest
	if err := json.Unmarshal(ex.req.body, &request); err != nil || request.OperationID == "" {
		return fmt.Errorf("missing fixture removal operation ID")
	}
	settle := func() (wire.ProjectRemovalResult, error) {
		if err := s.host.Server.WaitForBackground(ctx); err != nil {
			return wire.ProjectRemovalResult{}, fmt.Errorf("settle fixture removal: %w", err)
		}
		result, err := s.host.Server.Admin.Project.Removal.Owner.Result(ctx, projectID, request.OperationID)
		if err != nil {
			return result, fmt.Errorf("read settled fixture removal: %w", err)
		}
		if result.OperationID != request.OperationID || result.ProjectID != projectID || result.Progress != nil {
			return result, fmt.Errorf("fixture operation did not return its own terminal result")
		}
		return result, nil
	}
	result, err := settle()
	if err != nil {
		return err
	}
	// Confirm the fixture's open documents and background work just as
	// the client does. A changed set must surface as a new refusal.
	if result.ProjectState == "retained" && result.FailureCode == "root_busy" && result.DependentsDigest != "" {
		request.OperationID = uuid.NewString()
		request.Force = true
		request.DependentsDigest = result.DependentsDigest
		body, err := json.Marshal(request)
		if err != nil {
			return err
		}
		if _, err := s.prerequisite(ctx, "createProjectRemoval", successInputs{
			params: ex.req.params, body: body, contentType: "application/json",
		}); err != nil {
			return err
		}
		result, err = settle()
		if err != nil {
			return err
		}
	}
	if result.ProjectState != "deleted" || result.FailureCode != "" {
		return fmt.Errorf("state=%s failure=%s digest_present=%t documents=%d sessions=%d workers=%d overlays=%d background=%d",
			result.ProjectState, result.FailureCode, result.DependentsDigest != "",
			result.Documents, result.Sessions, result.Workers, result.Overlays, len(result.BackgroundProcesses))
	}
	return nil
}

func (s *conformanceSweep) checkAcceptedProjectRemovalCancel(ctx context.Context, ex conformanceExchange) error {
	projectID := ex.req.params["id"]
	operationID := ex.req.params["operation_id"]
	if ex.status != http.StatusAccepted || projectID == "" || operationID == "" {
		return fmt.Errorf("expected accepted cancelProjectRemoval, status=%d project=%q operation=%q", ex.status, projectID, operationID)
	}
	if err := s.host.Server.WaitForBackground(ctx); err != nil {
		return fmt.Errorf("settle canceled project removal: %w", err)
	}
	result, err := s.host.Server.Admin.Project.Removal.Owner.Result(ctx, projectID, operationID)
	if err != nil {
		return fmt.Errorf("read settled canceled project removal: %w", err)
	}
	if result.OperationID != operationID || result.ProjectID != projectID || result.Progress != nil {
		return fmt.Errorf("canceled removal did not return its own terminal result: op=%q project=%q active=%t",
			result.OperationID, result.ProjectID, result.Progress != nil)
	}
	wantCode := string(wire.ApiErrorCodeProjectRemovalCanceled)
	if result.ProjectState != "retained" || result.FailureCode != wantCode {
		return fmt.Errorf("canceled removal settled as state=%s failure=%s, want retained/%s",
			result.ProjectState, result.FailureCode, wantCode)
	}
	read := s.send(ctx, conformanceRequest{op: s.op("getProject"), probe: "cancel removal completion", params: map[string]string{"id": projectID}})
	var project wire.Project
	if read.status != http.StatusOK || json.Unmarshal(read.body, &project) != nil || project.ID != projectID {
		return fmt.Errorf("canceled removal did not retain project %q (getProject status=%d)", projectID, read.status)
	}
	return nil
}
