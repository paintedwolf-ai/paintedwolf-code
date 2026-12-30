package sweeps

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/filebriefing"
	"github.com/lycaon/lycaon/internal/fileops"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *conformanceSweep) checkAcceptedFiles(ctx context.Context, ex conformanceExchange) error {
	if s.host == nil {
		return errors.New("no host to verify accepted operation")
	}
	if ex.req.op.ID == "startFullScan" {
		return s.checkAcceptedFullScan(ctx, ex)
	}
	if err := s.host.Server.WaitForBackground(ctx); err != nil {
		return fmt.Errorf("settle accepted operation: %w", err)
	}
	if ex.req.op.ID == "requestFileBriefing" {
		return s.checkAcceptedFileBriefing(ctx, ex)
	}
	return s.checkAcceptedSourceOperation(ctx, ex)
}

func (s *conformanceSweep) checkAcceptedSourceOperation(ctx context.Context, ex conformanceExchange) error {
	var accepted wire.SourceOperationStatus
	if err := json.Unmarshal(ex.body, &accepted); err != nil {
		return fmt.Errorf("decode accepted source operation: %w", err)
	}
	var id string
	switch ex.req.op.ID {
	case "retrySourceOperation":
		// Retry returns the original journal entry, even if it already completed.
		id = ex.req.params["operation_id"]
	case "deleteProjectSource":
		id = ex.req.query.Get("operation_id")
	case "createProjectSourceEntry", "copyProjectSource", "renameProjectSource", "undoProjectSourceHistory", "redoProjectSourceHistory":
		var request struct {
			OperationID string `json:"operation_id"`
		}
		if err := json.Unmarshal(ex.req.body, &request); err != nil {
			return fmt.Errorf("decode source operation ID: %w", err)
		}
		id = request.OperationID
	default:
		return fmt.Errorf("unknown accepted source operation %q", ex.req.op.ID)
	}
	if id == "" || accepted.OperationID != id {
		return errors.New("accepted source operation does not match requested ID")
	}
	job, err := fileops.NewStore(s.host.DB).Get(ctx, id)
	if err != nil {
		return fmt.Errorf("read accepted source operation %s: %w", id, err)
	}
	if job.ProjectID != ex.req.params["id"] || job.Operation != accepted.Operation ||
		(ex.req.op.ID != "retrySourceOperation" && job.Operation != ex.req.op.ID) {
		return fmt.Errorf("journal entry %s does not match accepted project and operation", id)
	}
	if job.State != wire.SourceOperationStateCompleted || job.ResponseStatus/100 != 2 {
		return fmt.Errorf("source operation %s settled in state %q with HTTP %d", id, job.State, job.ResponseStatus)
	}
	return nil
}

func (s *conformanceSweep) checkAcceptedFileBriefing(ctx context.Context, ex conformanceExchange) error {
	var accepted wire.FileBriefingResponse
	if err := json.Unmarshal(ex.body, &accepted); err != nil {
		return fmt.Errorf("decode accepted file briefing: %w", err)
	}
	if accepted.TargetKey == "" || accepted.AttemptID == "" {
		return errors.New("accepted file briefing lacks target or attempt ID")
	}
	// Read the attempt without updating last access or starting another job.
	row, err := db.New(s.host.DB).GetFileBriefing(ctx, db.GetFileBriefingParams{
		ProjectID: ex.req.params["id"], RootID: accepted.RootID, Path: accepted.Path, TargetKey: accepted.TargetKey,
	})
	if err != nil {
		return fmt.Errorf("read accepted file briefing: %w", err)
	}
	if row.AttemptID != accepted.AttemptID {
		return errors.New("another attempt replaced the accepted file briefing")
	}
	if row.Status != string(filebriefing.StatusComplete) {
		return fmt.Errorf("file briefing attempt %s settled in state %q", accepted.AttemptID, row.Status)
	}
	return nil
}

func (s *conformanceSweep) checkAcceptedFullScan(ctx context.Context, ex conformanceExchange) error {
	var accepted wire.FullScanResponse
	if err := json.Unmarshal(ex.body, &accepted); err != nil {
		return fmt.Errorf("decode accepted full scan: %w", err)
	}
	if len(accepted.Passes) == 0 || accepted.Overview.ProjectID != ex.req.params["id"] {
		return errors.New("no full scan accepted for the requested project")
	}
	if err := hostRecipeDrainScans(ctx, s); err != nil {
		return fmt.Errorf("drain accepted scans: %w", err)
	}
	store := scan.NewSQLStore(s.host.DB)
	for _, receipt := range accepted.Passes {
		pass, err := store.FullPasses.FullPass(ctx, receipt.AssessmentID)
		if err != nil {
			return fmt.Errorf("read full scan %s: %w", receipt.AssessmentID, err)
		}
		if pass == nil || len(pass.Members) == 0 {
			return fmt.Errorf("no scan members for assessment %q", receipt.AssessmentID)
		}
		// Finished also permits members that never started.
		for _, member := range pass.Members {
			if member.Scan == nil {
				return fmt.Errorf("assessment %s scanner %s has no scan (phase %q)", pass.ID, member.ScannerID, member.Phase)
			}
			if member.Scan.Status != wire.CodeScanStatusComplete {
				return fmt.Errorf("assessment %s scan %s settled in state %q", pass.ID, member.Scan.ID, member.Scan.Status)
			}
		}
	}
	return nil
}

// File summaries use the project's lite provider, independently of the chat
// mock. Preserve the section boundaries consumed by the real briefing parser.
type fileBriefingProvider struct{ projectID string }

func (fileBriefingProvider) ID() string                       { return "conformance-file-briefing" }
func (fileBriefingProvider) Profile() providerprofile.Profile { return providerprofile.Profile{} }
func (fileBriefingProvider) Models() []modelcall.ModelInfo {
	return []modelcall.ModelInfo{{ID: "briefing"}}
}

func (fileBriefingProvider) Complete(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return nil, errors.New("file briefing requires streaming")
}

func (p fileBriefingProvider) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.Debug.ProducerKind != modelcall.ProducerFileBriefing || req.Debug.ProjectID != p.projectID {
		return nil, errors.New("unexpected request to the file briefing fixture")
	}
	out := make(chan modelcall.StreamChunk, 1)
	out <- modelcall.StreamChunk{Content: "Purpose: Identify the conformance project.\nStructure: One line of Markdown.\nKey behavior: Displays the project name.", Done: true}
	close(out)
	return out, nil
}

func sourceFileBriefingInputs(_ context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	root, err := sourceRootID(s)
	if err != nil {
		return successInputs{}, err
	}
	svc := s.host.Sessions.Manager.Coordinator.Model.LLMService
	overlay, err := svc.Policy.Overlay(llm.SettingsScopeProject, s.fixture.projectDir)
	if err != nil {
		return successInputs{}, err
	}
	sourceStateOf(s).briefingPolicy = overlay
	provider := fileBriefingProvider{projectID: s.fixture.project.ID}
	if err := svc.Registry.Register(provider); err != nil {
		return successInputs{}, err
	}
	overlay.Lite = llm.ModelRef{ProviderID: provider.ID(), Model: provider.Models()[0].ID}
	if err := svc.Policy.PutProject(s.fixture.projectDir, overlay); err != nil {
		restoreFileBriefingModel(s)
		return successInputs{}, err
	}
	return successInputs{
		params: map[string]string{"id": s.fixture.project.ID},
		fields: map[string]any{"root_id": root, "path": "README.md", "presentation": "current", "trigger": "manual"},
	}, nil
}

func restoreFileBriefingModel(s *conformanceSweep) {
	svc := s.host.Sessions.Manager.Coordinator.Model.LLMService
	original := sourceStateOf(s).briefingPolicy
	t := s.fixture.t
	testutil.FailErr(t, "restore project model policy", svc.Policy.PutProject(s.fixture.projectDir, original))
	testutil.FailErr(t, "remove file briefing provider", svc.Registry.ReloadProviderMutation(t.Context(), fileBriefingProvider{}.ID()))
}
