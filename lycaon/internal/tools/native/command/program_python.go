package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/httpevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

const (
	// PythonRuntimeAuto selects an active venv first, then bundled Python for
	// inline code/stdin/session-scratch scripts, and PATH for workspace scripts
	// and -m modules.
	PythonRuntimeAuto = "auto"
	// PythonRuntimeBundled forces bare python/python3 stages to use bundled Python.
	PythonRuntimeBundled = "bundled"
	// PythonRuntimePath forces bare python/python3 stages to use the PATH interpreter.
	PythonRuntimePath = "path"
)

// ParsePythonRuntime validates a python_runtime selector value. Empty means auto.
func ParsePythonRuntime(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	switch trimmed {
	case "", PythonRuntimeAuto:
		return PythonRuntimeAuto, nil
	case PythonRuntimeBundled, PythonRuntimePath:
		return trimmed, nil
	default:
		return "", toolrejection.RejectInvalidArguments("COMMAND_OPERAND_INVALID", map[string]any{
			"field":    "python_runtime",
			"value":    raw,
			"expected": "auto, bundled, or path",
		})
	}
}

func extractPythonRuntimeArg(args map[string]any) (string, error) {
	if len(args) == 0 {
		return PythonRuntimeAuto, nil
	}
	raw, present := args["python_runtime"]
	if !present || raw == nil {
		return PythonRuntimeAuto, nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", toolrejection.RejectInvalidArguments("COMMAND_OPERAND_INVALID", map[string]any{
			"field":    "python_runtime",
			"expected": "auto, bundled, or path",
		})
	}
	return ParsePythonRuntime(s)
}

// PythonExecutionRequest carries a managed Portable Python command invocation
// from the command evaluator to the Portable Python runtime service.
type PythonExecutionRequest struct {
	InitiatingTool     string
	CommandName        string
	ProgramID          string
	StageExecutionID   string
	RequestedSelection string
	RuntimeSource      string
	Mode               pythonruntime.ExecutionMode
	Code               string
	Script             string
	Module             string
	CLI                string
	CWD                string
	Args               []string
	InterpreterFlags   []string
	Env                map[string]string
	Stdin              io.Reader
	Stdout             io.Writer
	Stderr             io.Writer
	ReadOnly           bool
	RootPath           string
	RootID             string
	ToolCtx            tools.ToolContext
}

// PythonExecutionResponse carries the outcome of a managed Portable Python run.
type PythonExecutionResponse struct {
	HTTPRequest              bool
	Port                     uint16
	InvalidPreparedURL       bool
	ControlledHeader         string
	Redirects                httpevidence.RedirectHops
	ExitCode                 int
	Stdout                   string
	Stderr                   string
	StdoutTruncated          bool
	StderrTruncated          bool
	StageStdoutUsed          bool
	StageStderrUsed          bool
	StageStdoutDelivered     bool
	StageStderrDelivered     bool
	StageStdoutErr           error
	StageStderrErr           error
	ExecutionID              string
	ReceiptID                string
	Backend                  string
	EngineTag                string
	RuntimeImageID           string
	EffectCertainty          toolcontract.EffectCertainty
	BeforeEffect             bool
	StopCode                 string
	StopMsg                  string
	RedirectSecretReferences []string
	SecretRequestPosition    string
	SettlementPublishedCount int
}

// PythonIncompleteStreamError reports that a Portable Python stage's stdout or
// stderr was truncated before it could be delivered to a pipe, redirect, or
// substitution.
type PythonIncompleteStreamError struct {
	Command         string
	StdoutTruncated bool
	StderrTruncated bool
	ExecutionID     string
	ReceiptID       string
	Reject          *toolrejection.ToolReject
}

func (e *PythonIncompleteStreamError) Error() string {
	if e == nil {
		return ""
	}
	switch {
	case e.StdoutTruncated && e.StderrTruncated:
		return fmt.Sprintf("%s stdout and stderr were truncated before downstream delivery", e.Command)
	case e.StderrTruncated:
		return fmt.Sprintf("%s stderr was truncated before downstream delivery", e.Command)
	default:
		return fmt.Sprintf("%s stdout was truncated before downstream delivery", e.Command)
	}
}

func (e *PythonIncompleteStreamError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Reject
}

// PythonRunner executes managed pytest and markdown-it forms in the curated WASI image.
type PythonRunner interface {
	ExecuteCommand(ctx context.Context, req PythonExecutionRequest) (PythonExecutionResponse, error)
}

func pytestNativeOperation(spec toolcontract.CommandSpecification, runner PythonRunner, run *programRun) NativeOperation {
	return NativeOperation{
		ClosedForms: true,
		Prepare: func(_ context.Context, frame *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (NativePrepared, error) {
			argv := request.Argv.Values()
			args := append([]string(nil), argv[1:]...)
			mode, err := selectPythonEffectMode(spec, run)
			if err != nil {
				return NativePrepared{}, err
			}
			review := commandprogram.BoundArgv{Command: spec.Name}.Review(spec.Name)
			return NativePrepared{
				Mode:   mode,
				Review: review,
				Invoke: func(ctx context.Context, tc tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
					return runManagedPython(ctx, runToolName(run), spec.Name, runner, frame, tc, mode == "read-only", request, streams, func(req *PythonExecutionRequest) error {
						req.Mode = pythonruntime.ModeCLI
						req.CLI = "pytest"
						req.Args = args
						return nil
					})
				},
			}, nil
		},
	}
}

func markdownItNativeOperation(spec toolcontract.CommandSpecification, runner PythonRunner, run *programRun) NativeOperation {
	return NativeOperation{
		ClosedForms: true,
		Prepare: func(_ context.Context, frame *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (NativePrepared, error) {
			argv := request.Argv.Values()
			args := append([]string(nil), argv[1:]...)
			review := commandprogram.BoundArgv{Command: spec.Name}.Review(spec.Name)
			return NativePrepared{
				Mode:   "default",
				Review: review,
				Invoke: func(ctx context.Context, tc tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
					return runManagedPython(ctx, runToolName(run), spec.Name, runner, frame, tc, true, request, streams, func(req *PythonExecutionRequest) error {
						req.Mode = pythonruntime.ModeCLI
						req.CLI = "markdown-it"
						req.Args = args
						req.Stdin = streams.Input
						return nil
					})
				},
			}, nil
		},
	}
}

func runToolName(run *programRun) string {
	if run != nil && strings.TrimSpace(run.tool) != "" {
		return strings.TrimSpace(run.tool)
	}
	return "command"
}

func selectPythonEffectMode(spec toolcontract.CommandSpecification, run *programRun) (string, error) {
	mutation, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	readOnly := run != nil && (run.tc.Source.ReadOnly || run.tc.Source.AskMode || !run.surface.AllowsEffects(mutation))
	mode, ok := commandmode.SelectPythonMode(spec, readOnly)
	if !ok {
		return "", fmt.Errorf("native %s contract has no mode for the selected authority", spec.Name)
	}
	return mode, nil
}

func runManagedPython(
	ctx context.Context,
	initiatingTool string,
	cmdName string,
	runner PythonRunner,
	frame *projectpaths.ProgramPaths,
	tc tools.ToolContext,
	readOnly bool,
	request commandprogram.OperationRequest,
	streams commandprogram.Streams,
	configure func(*PythonExecutionRequest) error,
) (toolcontract.ProducerResult, error) {
	if runner == nil {
		writeHostRefusal(streams, cmdName, "", "COMMAND_PLATFORM_UNAVAILABLE")
		return refusedResult("COMMAND_PLATFORM_UNAVAILABLE"), toolrejection.RejectInvalidArguments("COMMAND_PLATFORM_UNAVAILABLE", map[string]any{
			"command": cmdName, "reason": "portable python runtime is not configured",
			"python_bundled_unavailable": true, "python_path_alternative_available": false, "python_external_alternative_available": false,
		})
	}
	cwd := frame.Cwd()
	rootID, rel := cwd.Root.ID, cwd.ScopeRel
	if root, scopedRel, ok := tc.SourceLocation(cwd.Abs); ok {
		rootID, rel = root.ID, scopedRel
	}
	env := make(map[string]string, len(request.Environment))
	for _, entry := range request.Environment {
		if k, v, ok := strings.Cut(entry, "="); ok {
			env[k] = v
		}
	}
	req := PythonExecutionRequest{
		InitiatingTool:   initiatingTool,
		CommandName:      cmdName,
		ProgramID:        request.Invocation.Identity.ProgramID,
		StageExecutionID: request.Invocation.Identity.ExecutionID,
		ReadOnly:         readOnly || tc.Source.ReadOnly || tc.Source.AskMode,
		RootPath:         cwd.Root.Path,
		RootID:           rootID,
		CWD:              rel,
		Env:              env,
		Stdin:            streams.Input,
		Stdout:           streams.Output,
		Stderr:           streams.Error,
		ToolCtx:          tc,
	}
	if err := configure(&req); err != nil {
		return refusedResult("COMMAND_OPERAND_INVALID"), err
	}
	resp, err := runner.ExecuteCommand(ctx, req)
	if err != nil {
		if reject := toolrejection.AsToolReject(err); reject != nil && reject.BeforeEffect {
			return refusedResult(reject.Code), err
		}
		return toolcontract.ProducerResult{
			Status:          1,
			Terminal:        toolcontract.ProducerFailed,
			EffectCertainty: toolcontract.EffectUnknown,
		}, err
	}
	outClass, errClass, hasClasses := outputStreamClassesFromContext(ctx)
	if !hasClasses {
		outClass = classifyOutputStream(streams.Output)
		errClass = classifyOutputStream(streams.Error)
	}
	stdoutOwned := resp.StageStdoutUsed || resp.StageStdoutDelivered || resp.StageStdoutErr != nil
	stderrOwned := resp.StageStderrUsed || resp.StageStderrDelivered || resp.StageStderrErr != nil
	stdoutIncomplete := !stdoutOwned && resp.StdoutTruncated && outClass.feedsDownstream()
	stderrIncomplete := !stderrOwned && resp.StderrTruncated && errClass.feedsDownstream()
	effectCertainty := resp.EffectCertainty
	if effectCertainty == "" {
		effectCertainty = toolcontract.NoEffect
	}
	evidence := toolcontract.OperationEvidence{
		OwnerRef:    resp.ReceiptID,
		Kind:        "bundled_python",
		EvidenceRef: resp.ExecutionID,
	}

	// Never forward a preview to a sink that was already attached/attempted by
	// the Python runtime (including partial writes followed by an error).
	if !stdoutOwned && !stdoutIncomplete && resp.Stdout != "" && streams.Output != nil {
		if _, werr := io.WriteString(streams.Output, resp.Stdout); werr != nil {
			return stageWriteFailureResult(werr, effectCertainty, evidence), werr
		}
	}
	if !stderrOwned && !stderrIncomplete && resp.Stderr != "" && streams.Error != nil {
		if _, werr := io.WriteString(streams.Error, resp.Stderr); werr != nil {
			return stageWriteFailureResult(werr, effectCertainty, evidence), werr
		}
	}
	if resp.StopCode != "" {
		return pythonStopRejection(cmdName, resp, effectCertainty, evidence)
	}
	if resp.StageStdoutErr != nil {
		return stageWriteFailureResult(resp.StageStdoutErr, effectCertainty, evidence), resp.StageStdoutErr
	}
	if resp.StageStderrErr != nil {
		return stageWriteFailureResult(resp.StageStderrErr, effectCertainty, evidence), resp.StageStderrErr
	}
	if stdoutIncomplete || stderrIncomplete {
		return pythonIncompleteStreamResult(cmdName, resp, stdoutIncomplete, stderrIncomplete, effectCertainty, evidence)
	}
	return toolcontract.ProducerResult{
		Status:              resp.ExitCode,
		Terminal:            toolcontract.ProducerCompleted,
		Complete:            true,
		PublicationEligible: resp.ExitCode == 0,
		EffectCertainty:     effectCertainty,
		Evidence:            evidence,
	}, nil
}

func pythonStopRejection(
	cmdName string,
	resp PythonExecutionResponse,
	effectCertainty toolcontract.EffectCertainty,
	evidence toolcontract.OperationEvidence,
) (toolcontract.ProducerResult, error) {
	facts := map[string]any{
		"python_guest":        true,
		"python_http_request": resp.HTTPRequest,
		"command":             cmdName,
		"reason":              resp.StopMsg,
	}
	if resp.ExecutionID != "" {
		facts["execution_id"] = resp.ExecutionID
	}
	if resp.ReceiptID != "" {
		facts["receipt_id"] = resp.ReceiptID
	}
	if resp.StdoutTruncated {
		facts["stdout_truncated"] = true
	}
	if resp.StderrTruncated {
		facts["stderr_truncated"] = true
	}
	if resp.Port != 0 {
		facts["port"] = resp.Port
	}
	if resp.InvalidPreparedURL {
		facts["python_invalid_prepared_url"] = true
	}
	if resp.ControlledHeader != "" {
		facts["controlled_header"] = resp.ControlledHeader
	}
	if len(resp.Redirects) > 0 {
		facts["redirects"] = resp.Redirects.Facts()
	}
	if len(resp.RedirectSecretReferences) > 0 {
		facts["redirect_secret_references"] = resp.RedirectSecretReferences
	}
	if resp.SecretRequestPosition != "" {
		facts["secret_request_position"] = resp.SecretRequestPosition
	}
	if resp.SettlementPublishedCount > 0 {
		facts["published_count"] = resp.SettlementPublishedCount
	}
	result := refusedResult(resp.StopCode)
	result.EffectCertainty = effectCertainty
	result.Evidence = evidence
	return result, &toolrejection.ToolReject{
		Code:         resp.StopCode,
		Data:         facts,
		BeforeEffect: resp.BeforeEffect && effectCertainty == toolcontract.NoEffect,
	}
}

func pythonIncompleteStreamResult(
	cmdName string,
	resp PythonExecutionResponse,
	stdoutIncomplete, stderrIncomplete bool,
	effectCertainty toolcontract.EffectCertainty,
	evidence toolcontract.OperationEvidence,
) (toolcontract.ProducerResult, error) {
	facts := map[string]any{
		"python_guest":      true,
		"command":           cmdName,
		"incomplete_stream": true,
		"stdout_truncated":  stdoutIncomplete,
		"stderr_truncated":  stderrIncomplete,
	}
	if resp.ExecutionID != "" {
		facts["execution_id"] = resp.ExecutionID
	}
	if resp.ReceiptID != "" {
		facts["receipt_id"] = resp.ReceiptID
	}
	status := resp.ExitCode
	if status == 0 {
		status = 1
	}
	code := string(pythonruntime.StopOutputLimitExceeded)
	reject := &toolrejection.ToolReject{Code: code, Data: facts}
	return toolcontract.ProducerResult{
		Status:              status,
		Terminal:            toolcontract.ProducerFailed,
		Complete:            false,
		PublicationEligible: false,
		StopCode:            code,
		EffectCertainty:     effectCertainty,
		Evidence:            evidence,
	}, &PythonIncompleteStreamError{
		Command:         cmdName,
		StdoutTruncated: stdoutIncomplete,
		StderrTruncated: stderrIncomplete,
		ExecutionID:     resp.ExecutionID,
		ReceiptID:       resp.ReceiptID,
		Reject:          reject,
	}
}

func stageWriteFailureResult(werr error, effectCertainty toolcontract.EffectCertainty, evidence toolcontract.OperationEvidence) toolcontract.ProducerResult {
	status := 1
	var streamLimit *commandprogram.StreamLimitError
	switch {
	case errors.Is(werr, commandprogram.ErrConsumerClosed):
		status = 141
	case errors.As(werr, &streamLimit):
		status = 2
	}
	return toolcontract.ProducerResult{
		Status:              status,
		Terminal:            toolcontract.ProducerFailed,
		Complete:            false,
		PublicationEligible: false,
		EffectCertainty:     effectCertainty,
		Evidence:            evidence,
	}
}

var pythonRuntimeModes = map[commandprogram.PythonExecutionMode]pythonruntime.ExecutionMode{
	commandprogram.PythonModeCode:   pythonruntime.ModeCode,
	commandprogram.PythonModeScript: pythonruntime.ModeScript,
	commandprogram.PythonModeModule: pythonruntime.ModeModule,
	commandprogram.PythonModeStdin:  pythonruntime.ModeStdin,
}

func pythonRuntimeExecutionMode(mode commandprogram.PythonExecutionMode) pythonruntime.ExecutionMode {
	return pythonRuntimeModes[mode]
}

// BindPythonArgv binds a `python` or `python3` argv via commandprogram.BindPythonArgv.
func BindPythonArgv(argv []string) (commandprogram.BoundPythonInvocation, error) {
	bound, err := commandprogram.BindPythonArgv(argv)
	if err != nil {
		var pyErr *commandprogram.PythonArgvError
		if errors.As(err, &pyErr) {
			data := map[string]any{"reason": pyErr.Reason}
			if pyErr.Command != "" {
				data["command"] = pyErr.Command
			}
			if pyErr.Option != "" {
				data["option"] = pyErr.Option
			}
			return commandprogram.BoundPythonInvocation{}, toolrejection.RejectInvalidArguments(pyErr.Code, data)
		}
		return commandprogram.BoundPythonInvocation{}, err
	}
	return bound, nil
}

// NewPythonNativeOperation binds a `python` or `python3` command stage to
// Portable Python using the catalog grammar, per-stage cwd, admitted frame
// environment, and live command byte streams.
func NewPythonNativeOperation(spec toolcontract.CommandSpecification, runner PythonRunner, run *programRun) NativeOperation {
	return NativeOperation{
		ClosedForms: true,
		Prepare: func(ctx context.Context, frame *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (NativePrepared, error) {
			argv := request.Argv.Values()
			bound, err := BindPythonArgv(argv)
			if err != nil {
				return NativePrepared{}, err
			}
			if bound.HasUnsupportedBundledOption {
				data := map[string]any{"command": bound.Command, "word": bound.UnsupportedOption, "reason": "unsupported python interpreter option"}
				if spec.Argv != "" {
					data["expected_form"] = spec.Argv
				}
				return NativePrepared{}, toolrejection.RejectInvalidArguments("COMMAND_OPTION_UNSUPPORTED", data)
			}
			scriptPath := bound.Script
			if bound.Mode == commandprogram.PythonModeScript && frame != nil {
				resolved, bindErr := frame.Bind(ctx, bound.Script, false)
				if bindErr != nil {
					return NativePrepared{}, bindErr
				}
				scriptPath = resolved.Resolved.Abs
			}
			mode := "default"
			if len(spec.Effects) > 0 {
				var modeErr error
				mode, modeErr = selectPythonEffectMode(spec, run)
				if modeErr != nil {
					return NativePrepared{}, modeErr
				}
			} else if run != nil && (run.tc.Source.ReadOnly || run.tc.Source.AskMode) {
				mode = "read-only"
			}
			cmdName := bound.Command
			if spec.Name != "" {
				cmdName = spec.Name
			}
			requestedSel := PythonRuntimeAuto
			if run != nil && run.pythonState.runtime != "" {
				requestedSel = run.pythonState.runtime
			}
			review := commandprogram.BoundArgv{Command: cmdName}.Review(cmdName)
			return NativePrepared{
				Mode:   mode,
				Review: review,
				Invoke: func(ctx context.Context, tc tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
					return runManagedPython(ctx, runToolName(run), bound.Command, runner, frame, tc, mode == "read-only", request, streams, func(req *PythonExecutionRequest) error {
						req.RequestedSelection = requestedSel
						req.RuntimeSource = "bundled_guest"
						req.InterpreterFlags = append([]string(nil), bound.InterpreterFlags...)
						if bound.Version {
							req.Mode = pythonruntime.ModeCode
							if bound.VersionVerbose {
								req.Code = `import sys; print("Python " + sys.version)`
							} else {
								req.Code = `import sys; print("Python " + sys.version.split()[0])`
							}
							return nil
						}
						if bound.Help {
							req.Mode = pythonruntime.ModeCode
							req.Code = `print("usage: python [option] ... [-c cmd | -m mod | file | -] [arg] ...")`
							return nil
						}
						req.Mode = pythonRuntimeExecutionMode(bound.Mode)
						req.Code = bound.Code
						req.Script = scriptPath
						req.Module = bound.Module
						req.Args = bound.Args
						return nil
					})
				},
			}, nil
		},
	}
}

type pythonRoutingState struct {
	runner       PythonRunner
	launchLookup func(string, lycexec.ExecOpts) (string, error)
	runtime      string
	activeVenv   *commandprogram.ActivePythonVenv
}

func newPythonRoutingState(runner PythonRunner, launchLookup func(string, lycexec.ExecOpts) (string, error), runtime string, tc tools.ToolContext) pythonRoutingState {
	return pythonRoutingState{
		runner:       runner,
		launchLookup: launchLookup,
		runtime:      runtime,
		activeVenv:   captureActivePythonVenv(os.LookupEnv, tc),
	}
}

func captureActivePythonVenv(lookupEnv func(string) (string, bool), tc tools.ToolContext) *commandprogram.ActivePythonVenv {
	roots := make([]string, 0, len(tc.Source.Roots))
	for _, r := range tc.Source.Roots {
		roots = append(roots, r.Path)
	}
	return commandprogram.CaptureActivePythonVenv(lookupEnv, tc.Source.WorkerBranchRoot, roots, hostos.Host{}.Conventions().PythonVenvBinDir)
}

func isSessionScratchPath(absPath, scratchDir string) bool {
	return commandprogram.IsSessionScratchPath(absPath, scratchDir)
}

// pythonStageRouter routes bare python/python3 stages across active venvs,
// bundled Portable Python, and PATH without expanding ProgramDispatcher's
// receiver surface.
type pythonStageRouter struct {
	d *ProgramDispatcher
}

func (r pythonStageRouter) lookupExternalExecutable(cmdName string, requestEnv []string) (string, error) {
	opts, err := lycexec.AgentLaunchOptions(
		lycexec.LaunchPlan{}.WithTrustedEnvironment(r.d.run.baseEnv),
		r.d.paths.Cwd().Abs,
		requestEnv,
		r.d.run.tc.Host.HostResourcePathExtra,
	)
	if err != nil {
		return "", err
	}
	lookup := lycexec.LaunchLookup
	if r.d != nil && r.d.run != nil && r.d.run.pythonState.launchLookup != nil {
		lookup = r.d.run.pythonState.launchLookup
	}
	return lookup(cmdName, opts)
}

func (r pythonStageRouter) matchActivePythonVenv(cmdName string, requestEnv []string) (lookupPath string, lookedUp bool, matched *commandprogram.MatchedActiveVenv, lookupErr error) {
	if r.d == nil || r.d.run == nil || r.d.run.pythonState.activeVenv == nil {
		return "", false, nil, nil
	}
	lookupPath, lookupErr = r.lookupExternalExecutable(cmdName, requestEnv)
	lookedUp = true
	if lookupErr != nil || lookupPath == "" {
		return lookupPath, lookedUp, nil, lookupErr
	}
	matched, _ = r.d.run.pythonState.activeVenv.MatchLookup(lookupPath)
	return lookupPath, lookedUp, matched, nil
}

func verifyActiveVenvUnchanged(m *commandprogram.MatchedActiveVenv, cmdName string) error {
	if m == nil {
		return nil
	}
	if reason, ok := m.VerifyUnchanged(); !ok {
		return toolrejection.RejectInvalidArguments("POLICY_CONTEXT_CHANGED", map[string]any{
			"command":     cmdName,
			"active_venv": m.RootDir,
			"reason":      reason,
		})
	}
	return nil
}

type pythonExternalRoute struct {
	RequestedSelection string
	RuntimeSource      string
	MatchedVenv        *commandprogram.MatchedActiveVenv
	ResolvedExec       string
	LookupErr          error
	LookedUp           bool
}

func isBarePythonCommand(name string) bool {
	return name == "python" || name == "python3"
}

func (r pythonStageRouter) invokePythonStage(ctx context.Context, spec toolcontract.CommandSpecification, request commandprogram.OperationRequest, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
	d := r.d
	argv := request.Argv.Values()
	cmdName := argv[0]
	requested := d.run.pythonState.runtime
	if requested == "" {
		requested = PythonRuntimeAuto
	}

	routeToPath := false
	route := pythonExternalRoute{
		RequestedSelection: requested,
		RuntimeSource:      "path",
	}

	switch requested {
	case PythonRuntimePath:
		routeToPath = true
		lookupPath, lookedUp, matched, lookupErr := r.matchActivePythonVenv(cmdName, request.Environment)
		route.LookedUp = lookedUp
		route.LookupErr = lookupErr
		if matched != nil {
			route.RuntimeSource = "active_venv"
			route.MatchedVenv = matched
			route.ResolvedExec = matched.ExecPath
		} else if lookupPath != "" {
			route.ResolvedExec = lookupPath
		}
	case PythonRuntimeBundled:
		routeToPath = false
	default: // PythonRuntimeAuto
		lookupPath, lookedUp, matched, lookupErr := r.matchActivePythonVenv(cmdName, request.Environment)
		route.LookedUp = lookedUp
		route.LookupErr = lookupErr
		if matched != nil {
			routeToPath = true
			route.RuntimeSource = "active_venv"
			route.MatchedVenv = matched
			route.ResolvedExec = matched.ExecPath
		} else {
			if lookupPath != "" {
				route.ResolvedExec = lookupPath
			}
			bound, err := BindPythonArgv(argv)
			if err != nil {
				return d.refuseArgv(ctx, spec, request, err, streams)
			}
			switch {
			case bound.Version || bound.Help || bound.Mode == commandprogram.PythonModeCode || bound.Mode == commandprogram.PythonModeStdin:
				routeToPath = false
			case bound.Mode == commandprogram.PythonModeModule:
				routeToPath = true
			case bound.Mode == commandprogram.PythonModeScript:
				resolved, bindErr := d.paths.Bind(ctx, bound.Script, false)
				if bindErr == nil && isSessionScratchPath(resolved.Resolved.Abs, d.run.tc.Host.SessionScratchDir) {
					routeToPath = false
				} else {
					routeToPath = true
				}
			}
		}
	}

	if routeToPath {
		return r.invokeExternalPython(ctx, request, streams, route)
	}
	if d.run.pythonState.runner == nil {
		return r.refuseBundledUnavailable(ctx, cmdName, request, route, streams)
	}
	return d.invokeNative(ctx, spec, d.natives["python3"], request, streams)
}

func (r pythonStageRouter) refuseBundledUnavailable(ctx context.Context, cmdName string, request commandprogram.OperationRequest, route pythonExternalRoute, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
	d := r.d
	extEff, _ := toolcontract.NewCommandEffects(toolcontract.CommandExternalExec)
	canExt := !d.run.tc.Source.ReadOnly && !d.run.tc.Source.AskMode && d.run.surface.AllowsEffects(extEff)
	reach := programRunOutputReach(ctx, d.run)
	pathSchemaOK := true
	if reach.Known() {
		if _, hasSchema := reach.ToolSchema(toolreach.ProgramTool); hasSchema && !reach.AcceptsEnumValue(toolreach.ProgramTool, "python_runtime", "path") {
			pathSchemaOK = false
		}
	}
	onPath := false
	if canExt && pathSchemaOK {
		if !route.LookedUp && route.ResolvedExec == "" {
			route.ResolvedExec, route.LookupErr = r.lookupExternalExecutable(cmdName, request.Environment)
		}
		onPath = route.LookupErr == nil && route.ResolvedExec != ""
	}
	pathAvail := canExt && pathSchemaOK && onPath
	extAvail := pathAvail && !d.run.externalHidden
	data := map[string]any{
		"command": cmdName, "reason": "bundled Python runtime is unavailable",
		"python_bundled_unavailable": true, "python_path_alternative_available": pathAvail, "python_external_alternative_available": extAvail,
	}
	var alts []string
	if pathAvail {
		alts = append(alts, "python_runtime=path")
	}
	if extAvail {
		alts = append(alts, "external -- "+cmdName)
	}
	if len(alts) > 0 {
		data["alternatives"] = alts
	}
	writeHostRefusal(streams, cmdName, "", "COMMAND_PLATFORM_UNAVAILABLE")
	return refusedResult("COMMAND_PLATFORM_UNAVAILABLE"), toolrejection.RejectInvalidArguments("COMMAND_PLATFORM_UNAVAILABLE", data)
}

func (r pythonStageRouter) invokeExternalPython(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams, route pythonExternalRoute) (toolcontract.ProducerResult, error) {
	d := r.d
	argv := externalArgv(request.Argv.Values())
	cmdName := "python3"
	if len(argv) > 0 {
		cmdName = argv[0]
	}
	var launched bool
	var launchedExecPath string
	resolvedExec := route.ResolvedExec
	lookupErr := route.LookupErr
	if route.MatchedVenv != nil {
		resolvedExec = route.MatchedVenv.ExecPath
	}
	if !route.LookedUp && resolvedExec == "" && !strings.ContainsRune(cmdName, '/') && !strings.ContainsRune(cmdName, filepath.Separator) {
		resolvedExec, lookupErr = r.lookupExternalExecutable(cmdName, request.Environment)
	}
	if lookupErr != nil {
		if confine.IsCommandNotFound(lookupErr) {
			_, _ = fmt.Fprintf(nonNilWriter(streams.Error), "bash: %s: command not found\n", cmdName)
			return toolcontract.ProducerResult{Status: 127, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.NoEffect}, nil
		}
		writeHostRefusal(streams, cmdName, "", "COMMAND_OPERAND_INVALID")
		return refusedResult("COMMAND_OPERAND_INVALID"), toolrejection.RejectInvalidArguments("COMMAND_OPERAND_INVALID", map[string]any{
			"command":              cmdName,
			"environment_rejected": errors.Is(lookupErr, lycexec.ErrBlockedEnvKey),
			"reason":               "python executable lookup failed",
		})
	}
	result, err := d.invokeExternalWithHooks(ctx, request, streams, externalStageHooks{
		resolvedExecutable:  resolvedExec,
		skipPreflightLookup: true,
		preLaunchCheck: func() error {
			return verifyActiveVenvUnchanged(route.MatchedVenv, cmdName)
		},
		onLaunched: func(execPath string) {
			launched = true
			launchedExecPath = execPath
		},
	})
	if launched {
		r.recordExternalPythonRuntimeFact(request, cmdName, route, launchedExecPath, result)
	}
	return result, err
}

func (r pythonStageRouter) recordExternalPythonRuntimeFact(request commandprogram.OperationRequest, cmdName string, route pythonExternalRoute, execPath string, result toolcontract.ProducerResult) {
	d := r.d
	if d == nil || d.run == nil || d.run.tc.Effects.Out == nil {
		return
	}
	runtimeKind := "path"
	activeVenv := ""
	if route.MatchedVenv != nil {
		runtimeKind = "active_venv"
		activeVenv = route.MatchedVenv.RootDir
	}
	fact := guidance.PythonStageRuntimeFact{
		Command:            cmdName,
		InitiatingTool:     runToolName(d.run),
		ProgramID:          request.Invocation.Identity.ProgramID,
		StageExecutionID:   request.Invocation.Identity.ExecutionID,
		RequestedSelection: route.RequestedSelection,
		RuntimeKind:        runtimeKind,
		RuntimeSource:      route.RuntimeSource,
		ExecutablePath:     execPath,
		ActiveVenv:         activeVenv,
		ExitCode:           result.Status,
		CleanCompletion:    result.Terminal == toolcontract.ProducerCompleted && result.Status == 0,
		StopCode:           result.StopCode,
	}
	d.run.tc.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
		out.Facts = out.Facts.WithPythonStageRuntimes(fact)
	})
}

// PythonBindingInfo reports how python/python3 is bound in this program frame
// for truthful which/type/command -v discovery.
func (d *ProgramDispatcher) PythonBindingInfo(name string, requestEnv []string) (string, bool, string) {
	return (pythonStageRouter{d: d}).bindingInfo(name, requestEnv)
}

func (r pythonStageRouter) bindingInfo(name string, requestEnv []string) (mode string, bundledAvailable bool, activeVenvPath string) {
	d := r.d
	if d == nil || d.run == nil || !isBarePythonCommand(name) {
		return "", false, ""
	}
	requested := d.run.pythonState.runtime
	if requested == "" {
		requested = PythonRuntimeAuto
	}
	if _, _, matched, _ := r.matchActivePythonVenv(name, requestEnv); matched != nil && requested != PythonRuntimeBundled {
		return "active_venv", false, matched.ExecPath
	}
	if requested == PythonRuntimePath || d.run.pythonState.runner == nil {
		return "path", false, ""
	}
	return requested, true, ""
}
