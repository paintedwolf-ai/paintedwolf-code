package command

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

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
