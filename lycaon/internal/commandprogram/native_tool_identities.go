package commandprogram

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ResolvedNativeOperation is one cataloged command resolved from a command
// plan using the same parser, ResolveCommand lookup, and CatalogBinder that
// ProgramDispatcher uses at run time. The identity it runs under is the
// registry's ProgramStage for Command.
type ResolvedNativeOperation struct {
	Command string
	Spec    toolcontract.CommandSpecification
	// Review is the bound form's review record; its OperationID is the
	// caller's to set to the stage identity, as the dispatcher does.
	Review ArgvReview
	Argv   []string
}

// NativeResolutionResult is the typed outcome of preflight command resolution.
type NativeResolutionResult struct {
	Operations     []ResolvedNativeOperation
	DynamicCommand bool
}

// ResolveNativeOperations resolves every cataloged native operation in
// commandLine using the same AST traversal, ResolveCommand lookup, and
// CatalogBinder argument binding that ProgramDispatcher uses at run time.
// Any catalog, memory-limit, parse, or snapshot error is returned rather than
// silently dropped. Dynamic command names that cannot be statically resolved
// are reported via NativeResolutionResult.DynamicCommand.
func ResolveNativeOperations(ctx context.Context, commandLine string) (NativeResolutionResult, error) {
	commandLine = strings.TrimSpace(commandLine)
	if commandLine == "" {
		return NativeResolutionResult{}, nil
	}
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	if err != nil {
		return NativeResolutionResult{}, err
	}
	memory, err := toolcontract.NewProgramMemory(limits)
	if err != nil {
		return NativeResolutionResult{}, err
	}
	parsed, err := commandsurface.ParseAdmitted(ctx, memory, []byte(commandLine), commandsurface.ParseOptions{SourceName: "preflight"})
	if err != nil {
		return NativeResolutionResult{}, err
	}
	defer func() { _ = parsed.Close() }()
	snapshot, err := parsed.SnapshotWithMemory(ctx, memory)
	if err != nil {
		return NativeResolutionResult{}, err
	}
	defer func() { _ = snapshot.Close() }()

	var out NativeResolutionResult
	binder := CatalogBinder{}
	commandsurface.WalkSimpleCommands(snapshot.Plan.Statements, func(cmd commandsurface.SimpleCommand) {
		if len(cmd.Words) == 0 {
			return
		}
		fields, dynamicHead, dynamicArg := staticCommandFields(cmd.Words)
		if dynamicHead {
			out.DynamicCommand = true
			return
		}
		if len(fields) == 0 {
			return
		}
		spec, ok, resolveErr := ResolveCommand(fields)
		if resolveErr != nil || !ok || spec.Name == "" {
			return
		}
		if dynamicArg {
			out.DynamicCommand = true
		}
		// A form that does not bind is refused when reached; it carries no
		// pre-run decision.
		bound, bindErr := binder.Bind(spec, fields)
		if bindErr != nil {
			return
		}
		out.Operations = append(out.Operations, ResolvedNativeOperation{
			Command: spec.Name,
			Spec:    spec,
			Review:  bound.Review(""),
			Argv:    fields.Values(),
		})
	})
	return out, nil
}

func staticCommandFields(words []commandsurface.DeferredWord) (fields Fields, dynamicHead bool, dynamicArg bool) {
	if len(words) == 0 {
		return nil, false, false
	}
	out := make(Fields, 0, len(words))
	for i, w := range words {
		text, ok := commandsurface.StaticWordText(w)
		if !ok {
			if i == 0 {
				return nil, true, false
			}
			dynamicArg = true
			continue
		}
		out = append(out, Field{Value: text})
	}
	return out, false, dynamicArg
}
