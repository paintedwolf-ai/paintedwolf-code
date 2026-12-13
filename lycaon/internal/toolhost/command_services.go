package toolhost

import (
	"context"
	"fmt"
	"github.com/lycaon/lycaon/internal/progress"
	"slices"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/sshproxy"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools/native/command"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
)

// CommandServices owns native command configuration and background lifecycle.
type CommandServices struct {
	owners            programOwnerTools
	bgRegistry        *bgprocess.Registry
	commandTool       *command.CommandTool
	verifyTool        *native.VerifyTool
	commandOutputTool *command.CommandOutputTool
	commandStopTool   *command.CommandStopTool
	pythonRunner      *PortablePythonRunner
	reviews           *toolexecution.Approvals
	paths             *toolexecution.Boundary
}

// SetPortablePython attaches a live Portable Python service to command-stage Python execution.
func (r *CommandServices) SetPortablePython(svc *portablepython.Service) {
	if r == nil || r.pythonRunner == nil {
		return
	}
	r.pythonRunner.SetService(svc)
}

// PortablePython returns the active Portable Python service, if configured.
func (r *CommandServices) PortablePython() *portablepython.Service {
	if r == nil || r.pythonRunner == nil {
		return nil
	}
	return r.pythonRunner.Service()
}

// PortablePythonAvailable reports whether this command host has an attached service.
func (r *CommandServices) PortablePythonAvailable() bool {
	return r.PortablePython() != nil
}

// PortablePythonInventory returns the sorted, deduplicated public import names
// and active image ID from the attached Portable Python service's validated
// manifest. Returns (nil, "") when the service is unavailable.
func (r *CommandServices) PortablePythonInventory() ([]string, string) {
	svc := r.PortablePython()
	if svc == nil {
		return nil, ""
	}
	manifest := svc.CatalogManifest()
	return manifest.PublicImportNames(), manifest.ImageID
}

// ActivePythonPreviewJobs returns active supervised Python preview listeners.
func (r *CommandServices) ActivePythonPreviewJobs() []pythonadmission.PreviewListenerRecord {
	svc := r.PortablePython()
	if svc == nil {
		return nil
	}
	return svc.ActivePreviewJobs()
}

// ActivePythonPreviewJobsForSession returns active supervised Python preview
// listeners owned by sessionID.
func (r *CommandServices) ActivePythonPreviewJobsForSession(sessionID string) []pythonadmission.PreviewListenerRecord {
	svc := r.PortablePython()
	if svc == nil {
		return nil
	}
	return svc.ActivePreviewJobsForSession(sessionID)
}

// StopPythonPreviewJob stops an active supervised Python preview listener by JobID.
func (r *CommandServices) StopPythonPreviewJob(ctx context.Context, jobID string) error {
	svc := r.PortablePython()
	if svc == nil {
		return fmt.Errorf("portable python service is not configured")
	}
	return svc.StopPreviewJob(ctx, jobID)
}

// StopPythonPreviewJobForSession stops an active supervised Python preview
// listener only when owned by sessionID.
func (r *CommandServices) StopPythonPreviewJobForSession(ctx context.Context, sessionID, jobID string) error {
	svc := r.PortablePython()
	if svc == nil {
		return fmt.Errorf("%w: portable python service is not configured", pythonadmission.ErrPreviewJobNotFound)
	}
	return svc.StopPreviewJobForSession(ctx, sessionID, jobID)
}

// StopSessionPythonPreviewJobs stops all active supervised Python preview
// listeners owned by sessionID.
func (r *CommandServices) StopSessionPythonPreviewJobs(ctx context.Context, sessionID string) error {
	svc := r.PortablePython()
	if svc == nil {
		return nil
	}
	return svc.StopSessionPreviewJobs(ctx, sessionID)
}

// PythonDenProjection projects a persisted Portable Python execution for
// Den/Files inspection under scope through the composed service.
func (r *CommandServices) PythonDenProjection(executionID string, scope pythonevidence.ViewerScope) (pythonevidence.PythonActivityProjection, error) {
	svc := r.PortablePython()
	if svc == nil {
		return pythonevidence.PythonActivityProjection{}, fmt.Errorf("portable python service is not configured")
	}
	return svc.DenProjectionForSession(executionID, scope)
}

// ReadPythonRetainedOutput reads disk-backed retained stdout/stderr bytes for
// artifactID after enforcing fail-closed ViewerScope authorization.
func (r *CommandServices) ReadPythonRetainedOutput(ctx context.Context, scope pythonevidence.ViewerScope, artifactID string) ([]byte, error) {
	svc := r.PortablePython()
	if svc == nil {
		return nil, fmt.Errorf("portable python service is not configured")
	}
	return svc.ReadRetainedOutputForSession(ctx, scope, artifactID)
}

// PythonPersistedAdmissions returns durable LedgerAdmission records for
// executionID after enforcing fail-closed ViewerScope authorization.
func (r *CommandServices) PythonPersistedAdmissions(executionID string, scope pythonevidence.ViewerScope) ([]pythonevidence.LedgerAdmission, error) {
	svc := r.PortablePython()
	if svc == nil {
		return nil, fmt.Errorf("portable python service is not configured")
	}
	return svc.PersistedAdmissionsForExecution(executionID, scope)
}

func (r *CommandServices) SetBackgroundRegistry(reg *bgprocess.Registry) {
	if r == nil {
		return
	}
	r.bgRegistry = reg
	if r.commandTool != nil {
		r.commandTool.Background = reg
	}
	if r.commandOutputTool != nil {
		r.commandOutputTool.Registry = reg
	}
	if r.commandStopTool != nil {
		r.commandStopTool.Registry = reg
	}
	if programs := r.programs(); programs != nil {
		programs.Supervisor.Background = reg
	}
	if r.reviews != nil {
		r.reviews.SetBackgroundCommandResolver(r.backgroundCommandLine)
	}
}

func (r *CommandServices) SetSandboxWriteRootGate(writeRoot command.SandboxWriteRootGate) {
	if r == nil {
		return
	}
	if programs := r.programs(); programs != nil {
		programs.PathRefusals = writeRoot
	}
	if r.paths != nil {
		r.paths.SetSessionWriteRootOverlay(writeRoot.SessionWriteRoots)
		r.paths.SetWriteRootPreflight(func(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext, root string) (toolexecution.PathPreflightResult, error) {
			declared, _ := capabilityrequest.ParseCapabilityRequest(args)
			inputs := tools.ActionConfineInputsForContext(tc, nil)
			executionID, scope := controlPlaneReviewScope(tc, inputs)
			var subjectPtr *pathgrant.Subject
			if s, ok := toolexecution.RedirectReviewSubject(ctx); ok {
				subjectPtr = &s
			}
			result, err := writeRoot.Authorize(ctx, command.SandboxWriteRootAsk{
				SessionID: tc.Identity.SessionID, ParentSessionID: tc.Identity.ParentSessionID,
				ProjectID: tc.Identity.ProjectID, ToolCallID: tc.Identity.ToolCallID, ProjectDir: tc.ActiveRootPath(),
				ToolName: tool, Command: commandsurface.PrimaryCommandLine(args, nil), ProposedWriteRoot: root,
				Subject:           subjectPtr,
				CreateDirectory:   declared != nil && slices.Contains(declared.DirectoryWriteRoots, root),
				ReviewExecutionID: toolexecution.RedirectReviewExecution(ctx),
				ExecutionID:       executionID, ControlPlaneScope: scope,
				SessionScratchRoot: tc.Host.SessionScratchDir,
				SessionOutputRoot:  tc.Host.SessionOutputDir,
			})
			out := toolexecution.PathPreflightResult{
				Authorized:         result.Authorized,
				DenialCause:        result.DenialCause,
				ApprovalResolvedBy: result.ApprovalResolvedBy,
				DeniedRules:        result.DeniedRules,
				UserGuidance:       result.UserGuidance,
				ControlPlanePermit: result.ControlPlanePermit,
			}
			if result.Access != nil {
				out.FileAccess = []pathgrant.Path{*result.Access}
			}
			return out, err
		})
		r.paths.SetSessionReadPathOverlay(writeRoot.SessionReadPaths)
		r.paths.SetReadPathPreflight(func(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext, path string) (toolexecution.PathPreflightResult, error) {
			inputs := tools.ActionConfineInputsForContext(tc, nil)
			executionID, scope := controlPlaneReviewScope(tc, inputs)
			result, err := writeRoot.AuthorizeRead(ctx, command.SandboxReadPathAsk{
				NativeRead: tc.NativeControlPlaneReadIdentity().NativeRead,
				SessionID:  tc.Identity.SessionID, ParentSessionID: tc.Identity.ParentSessionID,
				ProjectID: tc.Identity.ProjectID, ToolCallID: tc.Identity.ToolCallID, ProjectDir: tc.ActiveRootPath(),
				ToolName: tool, Command: commandsurface.PrimaryCommandLine(args, nil), ProposedReadPath: path,
				ExecutionID:        executionID,
				ReadDenyPaths:      inputs.ReadDenyPaths,
				ControlPlaneScope:  scope,
				SessionScratchRoot: tc.Host.SessionScratchDir,
				SessionOutputRoot:  tc.Host.SessionOutputDir,
			})
			return toolexecution.PathPreflightResult{
				Authorized:         result.Authorized,
				DenialCause:        result.DenialCause,
				ApprovalResolvedBy: result.ApprovalResolvedBy,
				DeniedRules:        result.DeniedRules,
				UserGuidance:       result.UserGuidance,
				ControlPlanePermit: result.ControlPlanePermit,
			}, err
		})
	}
}

func controlPlaneReviewScope(tc tools.ToolContext, inputs hitl.ActionConfineInputs) (string, confine.ControlPlaneAccessScope) {
	executionID := tc.EffectActionID()
	if executionID == tc.Identity.ToolCallID {
		executionID = ""
	}
	return executionID, confine.ControlPlaneAccessScope{
		Roots: inputs.Roots, View: inputs.View, SessionScratch: inputs.SessionScratchRoot, SessionOutput: inputs.SessionOutputRoot,
	}
}

func (r *CommandServices) SetVerifyDeclaredCommand(resolve command.DeclaredVerifyCommand) {
	if r == nil {
		return
	}
	if r.verifyTool != nil {
		r.verifyTool.DeclaredCommand = resolve
	}
	if r.commandTool != nil {
		r.commandTool.DeclaredCommand = resolve
	}
}

func (r *CommandServices) SetVerifyDeclaredRecipe(resolve command.DeclaredVerifyRecipe) {
	if r == nil {
		return
	}
	if r.verifyTool != nil {
		r.verifyTool.DeclaredRecipe = resolve
	}
	if r.commandTool != nil {
		r.commandTool.DeclaredCommand = func(projectDir string) string {
			if resolve == nil {
				return ""
			}
			cmd, _ := resolve(projectDir)
			return cmd
		}
	}
}

func (r *CommandServices) backgroundCommandLine(sessionID, handle string) string {
	if r == nil {
		return ""
	}
	for _, rec := range r.ActivePythonPreviewJobsForSession(sessionID) {
		if rec.Active && rec.JobID == handle {
			return fmt.Sprintf("python3 -m http.server --bind 127.0.0.1 %d (%s)", rec.Port, rec.Directory)
		}
	}
	if r.bgRegistry == nil {
		return ""
	}
	command, err := r.bgRegistry.CommandLine(sessionID, handle)
	if err != nil {
		return ""
	}
	return command
}

// ProgramServices are the host owners the command program entry composes.
type ProgramServices struct {
	Recorder       *invocation.SQLRecorder
	Blobs          blobstore.Store
	Projector      *captureprojection.Projector
	Progress       toolexecution.ProgramProgressFacts
	Sessions       command.SessionOwners
	Provenance     command.ProgramProvenance
	SourceObserver invocation.ProgramSourceObserver
	// SourceRuns records the run evidence of a program that ended parked.
	SourceRuns command.SourceRunRecorder
	// ExternalHidden withdraws the explicit external selector.
	ExternalHidden bool
	// Clock times program waits; nil is the system clock.
	Clock commandprogram.Clock
	// GitStartSSH starts the managed Git SSH service; nil uses gitexec.StartAgentSSH.
	GitStartSSH func(context.Context, sshproxy.DialFunc) (*gitexec.AgentSSH, error)
}

func (r *CommandServices) programs() *command.ProgramRuntime {
	if r == nil || r.commandTool == nil {
		return nil
	}
	return r.commandTool.Programs
}

// SetProgramServices completes the program runtime at host composition. An
// owner that cannot be composed fails host startup rather than leaving
// programs without their native utilities.
func (r *CommandServices) SetProgramServices(services ProgramServices) error {
	programs := r.programs()
	if programs == nil {
		return nil
	}
	if services.Provenance == nil || services.SourceObserver == nil {
		return fmt.Errorf("command program evidence services are not configured")
	}
	programs.Provenance, programs.SourceObserver = services.Provenance, services.SourceObserver
	programs.Recorder, programs.Blobs, programs.Projector = services.Recorder, services.Blobs, services.Projector
	programs.Progress, programs.Sessions, programs.SourceRuns = services.Progress, services.Sessions, services.SourceRuns
	programs.Supervisor.Interrupter = services.Recorder
	if r.verifyTool != nil && services.Recorder != nil {
		receipts := services.Recorder.VerificationReceipts()
		r.verifyTool.ChildReceipt = receipts.ReadChild
		r.verifyTool.SingleChild = receipts.SingleChild
		r.verifyTool.MatchingChild = receipts.MatchingChild
	}
	programs.ExternalHidden = services.ExternalHidden
	programs.Clock = services.Clock
	r.owners.startSSH = services.GitStartSSH
	if programs.Executor != nil {
		programs.Executor.Metadata.SetCommandExternalHidden(services.ExternalHidden)
		r.owners.reviewRoot = programs.Executor.Boundary.ReviewRedirectRoot
		r.owners.reviewRead = programs.Executor.Boundary.ReviewRedirectRead
	}
	owners, err := r.owners.compose(services.Recorder)
	if err != nil {
		return fmt.Errorf("compose command program owners: %w", err)
	}
	programs.Owners = owners
	return nil
}

// SetProgramParking lets command calls whose program waits park their turn.
func (r *CommandServices) SetProgramParking(parking tools.ProgramParking) {
	if programs := r.programs(); programs != nil {
		programs.Parking = parking
	}
}

// SetProgramEffects records a detached program's later file edits on the
// result of the call that started it.
func (r *CommandServices) SetProgramEffects(effects tools.ProgramEffectSink) {
	if programs := r.programs(); programs != nil {
		programs.Effects = effects
	}
}

// SetDerivedWatches connects command job handoffs and shell joins to the watch store.
func (r *CommandServices) SetDerivedWatches(registrar command.DerivedWatchRegistrar) {
	if programs := r.programs(); programs != nil {
		programs.SetDerivedWatches(registrar)
	}
}

// SetProgramPostTool enriches settled parked programs with post-tool policy guidance.
func (r *CommandServices) SetProgramPostTool(fn func(context.Context, *api.Session, string, map[string]any, string, int, guidance.ToolResultFacts) (string, guidance.ToolResultFacts)) {
	if programs := r.programs(); programs != nil {
		programs.PostTool = fn
	}
}

// ProgramReceiptResult reports a program the host no longer runs from its
// durable receipts.
func (r *CommandServices) ProgramReceiptResult(ctx context.Context, sessionID, programID string) (string, error) {
	programs := r.programs()
	if programs == nil {
		return "", fmt.Errorf("command program runtime is not configured")
	}
	return programs.ReceiptResult(ctx, sessionID, programID)
}

// RecoverProgramPublications reconciles staged output across a host restart.
func (r *CommandServices) RecoverProgramPublications(ctx context.Context, outputDir func(context.Context, string) (string, error)) error {
	if programs := r.programs(); programs != nil {
		return programs.RecoverProgramPublications(ctx, outputDir)
	}
	return nil
}

// setProgramExecutor binds the executor that admits each native child.
func (r *CommandServices) setProgramExecutor(executor *toolexecution.Executor) {
	if r.reviews != nil {
		r.reviews.SetBackgroundCommandResolver(r.backgroundCommandLine)
	}
	if programs := r.programs(); programs != nil {
		programs.Executor = executor
		if r.pythonRunner != nil {
			r.pythonRunner.mu.Lock()
			r.pythonRunner.http.ReviewLoopback = executor.Capabilities.ReviewHTTPPort
			r.pythonRunner.secrets = executor.Secrets
			r.pythonRunner.mu.Unlock()
		}
		executor.SetProgramEntry("command", command.CaptureInvocation)
		executor.SetProgramEntry("verify", nil)
		for _, tool := range formTools {
			executor.SetProgramEntry(tool.name, nil)
		}
	}
}

// DisposeProgramSession releases the session's program job owner after closing
// admission and draining its registered jobs, then seals and stops any owned
// Python preview listeners.
func (r *CommandServices) DisposeProgramSession(ctx context.Context, sessionID string) error {
	var firstErr error
	if programs := r.programs(); programs != nil {
		if err := programs.Supervisor.DisposeSession(ctx, sessionID); err != nil {
			firstErr = err
		}
	}
	if err := r.StopSessionPythonPreviewJobs(ctx, sessionID); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// SetVerificationProgress connects verification receipts to the root progress document.
func (r *CommandServices) SetVerificationProgress(store progress.Store, root func(context.Context, string) string) {
	if r != nil && r.verifyTool != nil {
		r.verifyTool.Progress = store
		r.verifyTool.RootSession = root
	}
}
