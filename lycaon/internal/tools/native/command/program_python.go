package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"

	"github.com/lycaon/lycaon/internal/httpevidence"
)

// PythonExecutionRequest carries a managed Portable Python command invocation
// from the command evaluator to the Portable Python runtime service.
type PythonExecutionRequest struct {
	InitiatingTool   string
	CommandName      string
	ProgramID        string
	StageExecutionID string
	Mode             pythonruntime.ExecutionMode
	Code             string
	Script           string
	Module           string
	CLI              string
	CWD              string
	Args             []string
	Env              map[string]string
	Stdin            io.Reader
	Stdout           io.Writer
	Stderr           io.Writer
	ReadOnly         bool
	RootPath         string
	RootID           string
	ToolCtx          tools.ToolContext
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

// BoundPythonInvocation is the catalog-bound form of a `python` or `python3`
// command stage before execution.
type BoundPythonInvocation struct {
	Command string
	Mode    pythonruntime.ExecutionMode
	Code    string
	Script  string
	Module  string
	Args    []string
}

// BindPythonArgv binds a `python` or `python3` argv according to the catalog
// invocation grammar: `-c CODE [ARG...]`, `-m MODULE [ARG...]`, `- [ARG...]`,
// `SCRIPT [ARG...]`, or bare interpreter reading a program from stdin.
// Arguments after the source operand are preserved verbatim in Args.
func BindPythonArgv(argv []string) (BoundPythonInvocation, error) {
	if len(argv) == 0 {
		return BoundPythonInvocation{}, toolrejection.RejectInvalidArguments("COMMAND_OPERAND_INVALID", map[string]any{
			"reason": "python invocation requires a command name",
		})
	}
	cmd := argv[0]
	if cmd != "python" && cmd != "python3" {
		return BoundPythonInvocation{}, toolrejection.RejectInvalidArguments("COMMAND_OPERAND_INVALID", map[string]any{
			"command": cmd,
			"reason":  "unsupported python interpreter spelling",
		})
	}
	out := BoundPythonInvocation{Command: cmd}
	i := 1
	endOfOptions := false
	for i < len(argv) {
		word := argv[i]
		if !endOfOptions && word == "--" {
			endOfOptions = true
			i++
			continue
		}
		if !endOfOptions && word == "-" {
			out.Mode = pythonruntime.ModeStdin
			out.Args = append([]string(nil), argv[i+1:]...)
			return out, nil
		}
		if !endOfOptions && strings.HasPrefix(word, "-") {
			switch {
			case word == "-c":
				if i+1 >= len(argv) {
					return BoundPythonInvocation{}, toolrejection.RejectInvalidArguments("COMMAND_OPERAND_INVALID", map[string]any{
						"command": cmd,
						"option":  "-c",
						"reason":  "-c requires a program string",
					})
				}
				out.Mode = pythonruntime.ModeCode
				out.Code = argv[i+1]
				out.Args = append([]string(nil), argv[i+2:]...)
				return out, nil
			case strings.HasPrefix(word, "-c") && len(word) > 2:
				out.Mode = pythonruntime.ModeCode
				out.Code = word[2:]
				out.Args = append([]string(nil), argv[i+1:]...)
				return out, nil
			case word == "-m":
				if i+1 >= len(argv) || strings.TrimSpace(argv[i+1]) == "" {
					return BoundPythonInvocation{}, toolrejection.RejectInvalidArguments("COMMAND_OPERAND_INVALID", map[string]any{
						"command": cmd,
						"option":  "-m",
						"reason":  "-m requires a module name",
					})
				}
				out.Mode = pythonruntime.ModeModule
				out.Module = argv[i+1]
				out.Args = append([]string(nil), argv[i+2:]...)
				return out, nil
			case strings.HasPrefix(word, "-m") && len(word) > 2:
				out.Mode = pythonruntime.ModeModule
				out.Module = word[2:]
				out.Args = append([]string(nil), argv[i+1:]...)
				return out, nil
			case isSupportedPythonShortFlags(word):
				i++
				continue
			default:
				return BoundPythonInvocation{}, toolrejection.RejectInvalidArguments("COMMAND_OPTION_UNSUPPORTED", map[string]any{
					"command": cmd,
					"word":    word,
					"reason":  "unsupported python interpreter option",
				})
			}
		}
		// Script operand: everything after it is preserved verbatim as sys.argv[1:].
		out.Mode = pythonruntime.ModeScript
		out.Script = word
		out.Args = append([]string(nil), argv[i+1:]...)
		return out, nil
	}
	// Bare `python` or `python3` with no script/module reads program source from stdin.
	out.Mode = pythonruntime.ModeStdin
	return out, nil
}

func isSupportedPythonShortFlags(word string) bool {
	if len(word) < 2 || word[0] != '-' || word[1] == '-' {
		return false
	}
	for _, ch := range word[1:] {
		switch ch {
		case 'u', 'B', 'I', 'E', 's', 'S', 'O', 'q':
		default:
			return false
		}
	}
	return true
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
			review := commandprogram.BoundArgv{Command: cmdName}.Review(cmdName)
			return NativePrepared{
				Mode:   mode,
				Review: review,
				Invoke: func(ctx context.Context, tc tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
					return runManagedPython(ctx, runToolName(run), bound.Command, runner, frame, tc, mode == "read-only", request, streams, func(req *PythonExecutionRequest) error {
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
