package pythonevidence

import (
	"strings"

	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolreach"
)

// OAR policy and ordinary-failure codes handled by the PY05 recovery contract.
const (
	StopPythonToolRequired   pythonruntime.StopCode = "PYTHON_TOOL_REQUIRED"
	StopHTTPHostDenied       pythonruntime.StopCode = "HTTP_REQUEST_HOST_DENIED"
	StopWritePathDenied      pythonruntime.StopCode = "WRITE_PATH_DENIED"
	StopPythonException      pythonruntime.StopCode = "PYTHON_RUNTIME_EXCEPTION"
	StopProjectRunnerFailure pythonruntime.StopCode = "PROJECT_RUNNER_FAILURE"
	StopShellStageFailure    pythonruntime.StopCode = "SHELL_STAGE_FAILURE"
	StopPlatformUnavailable  pythonruntime.StopCode = "COMMAND_PLATFORM_UNAVAILABLE"
)

// RuntimeKind classifies the child operation or stage independently of the
// initiating model tool (`Invocation.Tool`).
const (
	RuntimeKindPortablePython = "portable_python"
	RuntimeKindProjectRunner  = "project_runner"
	RuntimeKindShellStage     = "shell_stage"
	RuntimeKindHTTP           = "http"
	RuntimeKindWorkspaceWrite = "workspace_write"
)

// ReachableSurface describes the caller's currently reachable tool and
// environment surface. Pack OAR facts MUST be derived strictly from this
// surface and NEVER reference an unreachable tool or unadmitted runner.
type ReachableSurface struct {
	BundledPythonStageOffered bool     `json:"bundled_python_stage_offered"`
	CommandOffered            bool     `json:"command_offered"`
	ExternalPythonAllowed     bool     `json:"external_python_allowed"`
	PathPythonAllowed         bool     `json:"path_python_allowed"`
	ProjectRunnerAvailable    bool     `json:"project_runner_available"`
	ProjectRunnerCommand      string   `json:"project_runner_command,omitempty"`
	RequestToolsAvailable     bool     `json:"request_tools_available"`
	RequestableTools          []string `json:"requestable_tools,omitempty"`
	NativeReadOffered         bool     `json:"native_read_offered"`
	ReadOnly                  bool     `json:"read_only"`
}

// ReachableSurfaceFromRequest derives a ReachableSurface directly from Painted
// Wolf's frozen toolreach.Request without any parallel reachability table.
func ReachableSurfaceFromRequest(req toolreach.Request, readOnly bool, admittedProjectRunner string) ReachableSurface {
	commandOffered := req.Status(toolreach.ProgramTool) == toolreach.Callable
	_, hasCommandSchema := req.ToolSchema(toolreach.ProgramTool)
	bundledOffered := commandOffered && req.BundledPythonAvailable()
	if bundledOffered && hasCommandSchema && !req.AcceptsEnumValue(toolreach.ProgramTool, "python_runtime", "bundled") {
		bundledOffered = false
	}
	externalAllowed := !readOnly && commandOffered && req.ProgramMode("external", "dispatch")
	pathAllowed := externalAllowed
	if pathAllowed && hasCommandSchema && !req.AcceptsEnumValue(toolreach.ProgramTool, "python_runtime", "path") {
		pathAllowed = false
	}
	surface := ReachableSurface{
		BundledPythonStageOffered: bundledOffered,
		CommandOffered:            commandOffered,
		ExternalPythonAllowed:     externalAllowed,
		PathPythonAllowed:         pathAllowed,
		RequestToolsAvailable:     req.Status(toolreach.LoaderTool) == toolreach.Callable,
		NativeReadOffered:         req.Status("read") == toolreach.Callable,
		ReadOnly:                  readOnly,
	}
	if req.Status(toolreach.ProgramTool) == toolreach.Loadable {
		surface.RequestableTools = []string{toolreach.ProgramTool}
	}
	if cmd := strings.TrimSpace(admittedProjectRunner); cmd != "" && externalAllowed {
		surface.ProjectRunnerAvailable = true
		surface.ProjectRunnerCommand = cmd
	}
	return surface
}

// RecoveryStopContext captures the initiating tool, stopped stage/child facts,
// and prior effects needed to populate pack-owned OAR recovery facts.
type RecoveryStopContext struct {
	PolicyCode            pythonruntime.StopCode          `json:"policy_code"`
	InitiatingTool        string                          `json:"initiating_tool,omitempty"`
	StageName             string                          `json:"stage_name,omitempty"`
	ChildOperation        string                          `json:"child_operation,omitempty"`
	RuntimeKind           string                          `json:"runtime_kind,omitempty"`
	BundledUnavailable    bool                            `json:"bundled_unavailable,omitempty"`
	StoppedOperationID    string                          `json:"stopped_operation_id"`
	StoppedOperation      string                          `json:"stopped_operation,omitempty"`
	PriorCompletedEffects int                             `json:"prior_completed_effects,omitempty"`
	PriorUncertainEffects int                             `json:"prior_uncertain_effects,omitempty"`
	ExitCode              int                             `json:"exit_code,omitempty"`
	HeldOperationID       string                          `json:"held_operation_id,omitempty"`
	Target                string                          `json:"target,omitempty"`
	Conflict              *pythonruntime.RevisionConflict `json:"conflict,omitempty"`
}

// OARRecoveryFacts supplies structured, reachability-filtered facts consumed by
// the OAR guard context and pack-owned policy templates.
// InitiatingTool (`Invocation.Tool`) and stage/runtime facts are preserved
// independently; no inline Go recovery prose or parallel recovery forms are generated.
type OARRecoveryFacts struct {
	PolicyCode                 pythonruntime.StopCode          `json:"policy_code"`
	InitiatingTool             string                          `json:"initiating_tool,omitempty"`
	StageName                  string                          `json:"stage_name,omitempty"`
	ChildOperation             string                          `json:"child_operation,omitempty"`
	RuntimeKind                string                          `json:"runtime_kind,omitempty"`
	BundledUnavailable         bool                            `json:"bundled_unavailable,omitempty"`
	StoppedOperationID         string                          `json:"stopped_operation_id"`
	StoppedOperation           string                          `json:"stopped_operation,omitempty"`
	PriorEffects               int                             `json:"prior_effects"`
	PriorUncertainEffects      int                             `json:"prior_uncertain_effects,omitempty"`
	HasPriorEffects            bool                            `json:"has_prior_effects,omitempty"`
	HasPriorUncertain          bool                            `json:"has_prior_uncertain,omitempty"`
	ExitCode                   int                             `json:"exit_code,omitempty"`
	PendingHeldOperationID     string                          `json:"pending_held_operation_id,omitempty"`
	PathAlternativeAllowed     bool                            `json:"path_alternative_allowed,omitempty"`
	ExternalAlternativeAllowed bool                            `json:"external_alternative_allowed,omitempty"`
	ReadOnlyFormOnly           bool                            `json:"read_only_form_only,omitempty"`
	Conflict                   *pythonruntime.RevisionConflict `json:"conflict,omitempty"`
}

// BuildOARRecoveryFacts populates structured pack OAR facts strictly from
// surface. Unreachable tools, unadmitted external runners, cross-language
// permission bypasses, and mutating routes on read-only surfaces are suppressed.
func BuildOARRecoveryFacts(surface ReachableSurface, ctx RecoveryStopContext) OARRecoveryFacts {
	facts := OARRecoveryFacts{
		PolicyCode:             ctx.PolicyCode,
		InitiatingTool:         strings.TrimSpace(ctx.InitiatingTool),
		StageName:              strings.TrimSpace(ctx.StageName),
		ChildOperation:         strings.TrimSpace(ctx.ChildOperation),
		RuntimeKind:            strings.TrimSpace(ctx.RuntimeKind),
		BundledUnavailable:     ctx.BundledUnavailable,
		StoppedOperationID:     ctx.StoppedOperationID,
		StoppedOperation:       ctx.StoppedOperation,
		PriorEffects:           ctx.PriorCompletedEffects,
		PriorUncertainEffects:  ctx.PriorUncertainEffects,
		HasPriorEffects:        ctx.PriorCompletedEffects > 0,
		HasPriorUncertain:      ctx.PriorUncertainEffects > 0,
		ExitCode:               ctx.ExitCode,
		PendingHeldOperationID: strings.TrimSpace(ctx.HeldOperationID),
		Conflict:               ctx.Conflict,
	}

	if facts.PendingHeldOperationID == "" && !facts.HasPriorUncertain {
		if ctx.BundledUnavailable && ctx.PolicyCode == StopPlatformUnavailable {
			facts.PathAlternativeAllowed = surface.PathPythonAllowed
			facts.ExternalAlternativeAllowed = surface.ExternalPythonAllowed
		}
		if ctx.PolicyCode == pythonruntime.StopEffectNotAllowed && surface.ReadOnly {
			facts.ReadOnlyFormOnly = true
		}
	}
	return facts
}

// DiscoveryHint represents a Python-emitted AST or line coordinate. It is
// strictly a discovery hint and NEVER grounds a finding on its own.
type DiscoveryHint struct {
	ExecutionID string                        `json:"execution_id"`
	Target      pythonruntime.CanonicalTarget `json:"target"`
	StartLine   int                           `json:"start_line"`
	EndLine     int                           `json:"end_line"`
	Symbol      string                        `json:"symbol,omitempty"`
	Note        string                        `json:"note,omitempty"`
}

// GroundedFindingCheckResult reports whether a DiscoveryHint has been backed
// by a bounded native source range delivery at the current document revision.
type GroundedFindingCheckResult struct {
	Hint              DiscoveryHint          `json:"hint"`
	Delivery          *NativeSourceRangeFact `json:"delivery,omitempty"`
	Grounded          bool                   `json:"grounded"`
	NeedsRevalidation bool                   `json:"needs_revalidation"`
}
