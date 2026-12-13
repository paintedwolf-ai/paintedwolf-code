package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/httpevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolcontract"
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
			"command": cmdName,
			"reason":  "portable python runtime is not configured",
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

// BoundPythonInvocation aliases commandprogram.BoundPythonInvocation.
type BoundPythonInvocation = commandprogram.BoundPythonInvocation

// BindPythonArgv binds a `python` or `python3` argv via commandprogram.BindPythonArgv.
func BindPythonArgv(argv []string) (BoundPythonInvocation, error) {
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
			return BoundPythonInvocation{}, toolrejection.RejectInvalidArguments(pyErr.Code, data)
		}
		return BoundPythonInvocation{}, err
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
				return NativePrepared{}, toolrejection.RejectInvalidArguments("COMMAND_OPTION_UNSUPPORTED", map[string]any{
					"command": bound.Command,
					"word":    bound.UnsupportedOption,
					"reason":  "unsupported python interpreter option",
				})
			}
			scriptPath := bound.Script
			if bound.Mode == pythonruntime.ModeScript && frame != nil {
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
						req.Mode = bound.Mode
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
	activeVenv   *activePythonVenv
}

func newPythonRoutingState(runner PythonRunner, launchLookup func(string, lycexec.ExecOpts) (string, error), runtime string, tc tools.ToolContext) pythonRoutingState {
	return pythonRoutingState{
		runner:       runner,
		launchLookup: launchLookup,
		runtime:      runtime,
		activeVenv:   captureActivePythonVenv(os.LookupEnv, tc),
	}
}
type activePythonVenv struct {
	RootDir    string
	BinDir     string
	EvalBinDir string
}

type matchedActiveVenv struct {
	RootDir           string
	BinDir            string
	ExecPath          string
	SymlinkTarget     string
	BinDirInfo        os.FileInfo
	EntryInfo         os.FileInfo
	TargetInfo        os.FileInfo
	TargetModTimeUnix int64
	TargetSize        int64
}

func captureActivePythonVenv(lookupEnv func(string) (string, bool), tc tools.ToolContext) *activePythonVenv {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	raw, ok := lookupEnv("VIRTUAL_ENV")
	raw = strings.TrimSpace(raw)
	if !ok || raw == "" || !filepath.IsAbs(raw) {
		return nil
	}
	rootDir := filepath.Clean(raw)
	if info, err := os.Stat(rootDir); err != nil || !info.IsDir() {
		return nil
	}
	// Distinct worker scope guard: when running inside an isolated worker branch,
	// do not inherit a VIRTUAL_ENV that lives inside a different project root.
	if workerRoot := strings.TrimSpace(tc.Source.WorkerBranchRoot); workerRoot != "" {
		if !pathWithinDir(rootDir, workerRoot) {
			for _, r := range tc.Source.Roots {
				if r.Path != "" && !sameEvalDir(r.Path, workerRoot) && pathWithinDir(rootDir, r.Path) {
					return nil
				}
			}
		}
	}
	binName := "bin"
	if runtime.GOOS == "windows" {
		binName = "Scripts"
	}
	binDir := filepath.Join(rootDir, binName)
	if info, err := os.Stat(binDir); err != nil || !info.IsDir() {
		return nil
	}
	return &activePythonVenv{
		RootDir:    rootDir,
		BinDir:     binDir,
		EvalBinDir: evalExistingDir(binDir),
	}
}

func evalExistingDir(dir string) string {
	cleaned := filepath.Clean(dir)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	return cleaned
}

func sameEvalDir(a, b string) bool {
	return evalExistingDir(a) == evalExistingDir(b)
}

func pathWithinDir(target, dir string) bool {
	if strings.TrimSpace(target) == "" || strings.TrimSpace(dir) == "" {
		return false
	}
	evalDir := evalExistingDir(dir)
	evalTarget := evalPathParent(target)
	rel, err := filepath.Rel(evalDir, evalTarget)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func evalPathParent(p string) string {
	cleaned := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	parent := filepath.Dir(cleaned)
	if parent == cleaned {
		return cleaned
	}
	return filepath.Join(evalPathParent(parent), filepath.Base(cleaned))
}

func isSessionScratchPath(absPath, scratchDir string) bool {
	if strings.TrimSpace(absPath) == "" || strings.TrimSpace(scratchDir) == "" {
		return false
	}
	return pathWithinDir(absPath, scratchDir)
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

func (r pythonStageRouter) matchActivePythonVenv(cmdName string, requestEnv []string) (lookupPath string, lookupErr error, lookedUp bool, matched *matchedActiveVenv) {
	if r.d == nil || r.d.run == nil || r.d.run.pythonState.activeVenv == nil {
		return "", nil, false, nil
	}
	lookupPath, lookupErr = r.lookupExternalExecutable(cmdName, requestEnv)
	lookedUp = true
	if lookupErr != nil || lookupPath == "" {
		return lookupPath, lookupErr, lookedUp, nil
	}
	// Match the venv's bin directory against the effective PATH lookup BEFORE
	// resolving any interpreter symlink to its base installation.
	if evalExistingDir(filepath.Dir(lookupPath)) != r.d.run.pythonState.activeVenv.EvalBinDir {
		return lookupPath, nil, lookedUp, nil
	}
	binDirInfo, err := os.Stat(r.d.run.pythonState.activeVenv.BinDir)
	if err != nil {
		return lookupPath, nil, lookedUp, nil
	}
	entryInfo, err := os.Lstat(lookupPath)
	if err != nil {
		return lookupPath, nil, lookedUp, nil
	}
	targetInfo, err := os.Stat(lookupPath)
	if err != nil {
		return lookupPath, nil, lookedUp, nil
	}
	target, _ := os.Readlink(lookupPath)
	return lookupPath, nil, lookedUp, &matchedActiveVenv{
		RootDir:           r.d.run.pythonState.activeVenv.RootDir,
		BinDir:            r.d.run.pythonState.activeVenv.BinDir,
		ExecPath:          lookupPath,
		SymlinkTarget:     target,
		BinDirInfo:        binDirInfo,
		EntryInfo:         entryInfo,
		TargetInfo:        targetInfo,
		TargetModTimeUnix: targetInfo.ModTime().UnixNano(),
		TargetSize:        targetInfo.Size(),
	}
}

func (m *matchedActiveVenv) verifyUnchanged(cmdName string) error {
	if m == nil {
		return nil
	}
	// Revalidate the already-selected path and venv directory identities
	// directly without performing a second PATH lookup.
	binDirInfo, err := os.Stat(m.BinDir)
	if err != nil {
		return toolrejection.RejectInvalidArguments("POLICY_CONTEXT_CHANGED", map[string]any{
			"command":     cmdName,
			"active_venv": m.RootDir,
			"reason":      "active Python virtual environment disappeared while awaiting approval",
		})
	}
	entryInfo, err := os.Lstat(m.ExecPath)
	if err != nil {
		return toolrejection.RejectInvalidArguments("POLICY_CONTEXT_CHANGED", map[string]any{
			"command":     cmdName,
			"active_venv": m.RootDir,
			"reason":      "active Python interpreter disappeared while awaiting approval",
		})
	}
	targetInfo, err := os.Stat(m.ExecPath)
	if err != nil {
		return toolrejection.RejectInvalidArguments("POLICY_CONTEXT_CHANGED", map[string]any{
			"command":     cmdName,
			"active_venv": m.RootDir,
			"reason":      "active Python interpreter target disappeared while awaiting approval",
		})
	}
	target, _ := os.Readlink(m.ExecPath)
	if target != m.SymlinkTarget ||
		!os.SameFile(binDirInfo, m.BinDirInfo) ||
		!os.SameFile(entryInfo, m.EntryInfo) ||
		!os.SameFile(targetInfo, m.TargetInfo) ||
		targetInfo.ModTime().UnixNano() != m.TargetModTimeUnix ||
		targetInfo.Size() != m.TargetSize {
		return toolrejection.RejectInvalidArguments("POLICY_CONTEXT_CHANGED", map[string]any{
			"command":     cmdName,
			"active_venv": m.RootDir,
			"reason":      "active Python interpreter or environment identity changed while awaiting approval",
		})
	}
	return nil
}

type pythonExternalRoute struct {
	RequestedSelection string
	RuntimeSource      string
	MatchedVenv        *matchedActiveVenv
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
		lookupPath, lookupErr, lookedUp, matched := r.matchActivePythonVenv(cmdName, request.Environment)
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
		lookupPath, lookupErr, lookedUp, matched := r.matchActivePythonVenv(cmdName, request.Environment)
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
			case bound.Version || bound.Help || bound.Mode == pythonruntime.ModeCode || bound.Mode == pythonruntime.ModeStdin:
				routeToPath = false
			case bound.Mode == pythonruntime.ModeModule:
				routeToPath = true
			case bound.Mode == pythonruntime.ModeScript:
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
		writeHostRefusal(streams, cmdName, "", "COMMAND_PLATFORM_UNAVAILABLE")
		return refusedResult("COMMAND_PLATFORM_UNAVAILABLE"), toolrejection.RejectInvalidArguments("COMMAND_PLATFORM_UNAVAILABLE", map[string]any{
			"command":      cmdName,
			"reason":       "bundled Python runtime is unavailable",
			"alternatives": []string{"python_runtime=path", "external -- " + cmdName},
		})
	}
	return d.invokeNative(ctx, spec, d.natives["python3"], request, streams)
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
	if lookupErr != nil && confine.IsCommandNotFound(lookupErr) {
		_, _ = fmt.Fprintf(nonNilWriter(streams.Error), "bash: %s: command not found\n", cmdName)
		return toolcontract.ProducerResult{Status: 127, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.NoEffect}, nil
	}
	result, err := d.invokeExternalWithHooks(ctx, request, streams, externalStageHooks{
		resolvedExecutable:  resolvedExec,
		skipPreflightLookup: true,
		preLaunchCheck: func() error {
			if route.MatchedVenv != nil {
				return route.MatchedVenv.verifyUnchanged(cmdName)
			}
			return nil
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
	if _, _, _, matched := r.matchActivePythonVenv(name, requestEnv); matched != nil && requested != PythonRuntimeBundled {
		return "active_venv", false, matched.ExecPath
	}
	if requested == PythonRuntimePath || d.run.pythonState.runner == nil {
		return "path", false, ""
	}
	return requested, true, ""
}
