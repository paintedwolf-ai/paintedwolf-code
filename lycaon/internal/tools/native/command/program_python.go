package command

import (
	"context"
	"fmt"
	"io"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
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
	Mode     pythonruntime.ExecutionMode
	Code     string
	Script   string
	Module   string
	CLI      string
	CWD      string
	Args     []string
	Env      map[string]string
	Stdin    io.Reader
	ReadOnly bool
	RootPath string
	RootID   string
	ToolCtx  tools.ToolContext
	// ExecutionID is the dispatched command's own.
	ExecutionID string
}

// PythonExecutionResponse carries the outcome of a managed Portable Python run.
type PythonExecutionResponse struct {
	HTTPRequest        bool
	Port               uint16
	InvalidPreparedURL bool
	ControlledHeader   string
	Redirects          httpevidence.RedirectHops
	ExitCode           int
	Stdout             string
	Stderr             string
	StopCode           policycode.Code
	StopMsg            string
	ReadRefused        *toolrejection.ToolReject
	// FileRefusal is why none of the program's changes were saved.
	FileRefusal              *toolrejection.ToolReject
	Untrusted                bool
	CopyRelations            []string
	CopyTarget               string
	RedirectSecretReferences []string
	SecretRequestPosition    string
	CompletedEffects         int
	UncertainEffects         int
}

// certainty reports what the run is known to have changed, also when it stopped.
func (r PythonExecutionResponse) certainty() toolcontract.EffectCertainty {
	switch {
	case r.UncertainEffects > 0:
		return toolcontract.EffectUnknown
	case r.CompletedEffects > 0:
		return toolcontract.EffectCompleted
	}
	return toolcontract.EffectNone
}

// PythonRunner executes managed pytest and markdown-it forms in the curated WASI image.
type PythonRunner interface {
	ExecuteCommand(ctx context.Context, req PythonExecutionRequest) (PythonExecutionResponse, error)
}

func pytestNativeOperation(spec toolcontract.CommandSpecification, runner PythonRunner, run *programRun) NativeOperation {
	return NativeOperation{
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
					return runManagedPython(ctx, spec.Name, runner, frame, tc, mode == "read-only", request, streams, func(req *PythonExecutionRequest) error {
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

func markdownItNativeOperation(spec toolcontract.CommandSpecification, runner PythonRunner) NativeOperation {
	return NativeOperation{
		Prepare: func(_ context.Context, frame *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (NativePrepared, error) {
			argv := request.Argv.Values()
			args := append([]string(nil), argv[1:]...)
			review := commandprogram.BoundArgv{Command: spec.Name}.Review(spec.Name)
			return NativePrepared{
				Mode:   "default",
				Review: review,
				Invoke: func(ctx context.Context, tc tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
					return runManagedPython(ctx, spec.Name, runner, frame, tc, true, request, streams, func(req *PythonExecutionRequest) error {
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

func selectPythonEffectMode(spec toolcontract.CommandSpecification, run *programRun) (string, error) {
	mutation, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	readOnly := run != nil && (run.tc.Source.ReadOnly || run.tc.Source.AskMode || !run.surface.AllowsEffects(mutation))
	mode, ok := commandmode.SelectAuthorityMode(spec, readOnly)
	if !ok {
		return "", fmt.Errorf("native %s contract has no mode for the selected authority", spec.Name)
	}
	return mode, nil
}

func runManagedPython(
	ctx context.Context,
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
		return refusedResult(policycode.CommandPlatformUnavailable), toolrejection.RejectInvalidArguments(policycode.CommandPlatformUnavailable, map[string]any{
			"command": cmdName,
			"reason":  "portable python runtime is not configured",
		})
	}
	cwd := frame.Cwd()
	rootID := cwd.Root.ID
	if root, _, ok := tc.SourceLocation(cwd.Abs); ok {
		rootID = root.ID
	}
	env := make(map[string]string, len(request.Environment))
	for _, entry := range request.Environment {
		if k, v, ok := strings.Cut(entry, "="); ok {
			env[k] = v
		}
	}
	req := PythonExecutionRequest{
		ExecutionID: request.Invocation.Identity.ExecutionID,
		ReadOnly:    readOnly || tc.Source.ReadOnly || tc.Source.AskMode,
		RootPath:    cwd.Root.Path,
		RootID:      rootID,
		CWD:         cwd.Abs,
		Env:         env,
		Stdin:       streams.Input,
		ToolCtx:     tc,
	}
	if err := configure(&req); err != nil {
		return refusedResult(policycode.CommandOperandInvalid), err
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
	if resp.Untrusted {
		MarkUntrustedOutput(ctx)
	}
	if resp.Stdout != "" && streams.Output != nil {
		if _, werr := io.WriteString(streams.Output, resp.Stdout); werr != nil {
			return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectUnknown}, werr
		}
	}
	if resp.Stderr != "" && streams.Error != nil {
		if _, werr := io.WriteString(streams.Error, resp.Stderr); werr != nil {
			return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectUnknown}, werr
		}
	}
	if !resp.StopCode.IsZero() {
		facts := map[string]any{
			"python_guest":        true,
			"python_http_request": resp.HTTPRequest,
			"command":             cmdName,
			"reason":              resp.StopMsg,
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
		if len(resp.CopyRelations) > 0 {
			facts["database_copy_relations"] = resp.CopyRelations
		}
		if resp.CopyTarget != "" {
			facts["database_copy_target"] = resp.CopyTarget
		}
		if resp.ReadRefused != nil {
			maps.Copy(facts, resp.ReadRefused.Data)
		}
		refused := refusedResult(resp.StopCode)
		refused.EffectCertainty = resp.certainty()
		reject := toolrejection.RejectInvalidArguments(resp.StopCode, facts)
		if resp.ReadRefused != nil {
			reject.ArgumentValidation = false
			reject.FailureClass, reject.OwnerRef = resp.ReadRefused.FailureClass, resp.ReadRefused.OwnerRef
		}
		reject.BeforeEffect = refused.EffectCertainty == toolcontract.EffectNone
		return refused, reject
	}
	if resp.FileRefusal != nil {
		refused := refusedResult(resp.FileRefusal.Code)
		refused.EffectCertainty = resp.certainty()
		reject := resp.FileRefusal.Clone()
		reject.BeforeEffect = refused.EffectCertainty == toolcontract.EffectNone
		return refused, reject
	}
	return toolcontract.ProducerResult{
		Status:              resp.ExitCode,
		Terminal:            toolcontract.ProducerCompleted,
		Complete:            true,
		PublicationEligible: resp.ExitCode == 0,
		EffectCertainty:     resp.certainty(),
	}, nil
}
