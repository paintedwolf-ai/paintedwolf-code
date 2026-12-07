package commandprogram

import (
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// CatalogNativeProgram pairs one cataloged command form with the tool identity
// it runs as when executed natively.
type CatalogNativeProgram struct {
	Command string
	Tool    string
}

// ResolvedNativeOperation is one cataloged native operation resolved from a
// command plan using the same parser, ResolveCommand lookup, and CatalogBinder
// that ProgramDispatcher uses at run time.
type ResolvedNativeOperation struct {
	Tool    string
	Command string
	Args    map[string]any
	Argv    []string
}

// NativeResolutionResult is the typed outcome of preflight command resolution.
type NativeResolutionResult struct {
	Operations     []ResolvedNativeOperation
	DynamicCommand bool
}

type catalogFormIndex struct {
	byForm map[string]string
	list   []CatalogNativeProgram
}

var catalogFormTools = sync.OnceValues(func() (catalogFormIndex, error) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return catalogFormIndex{}, err
	}
	byForm := make(map[string]string, len(catalog.Commands))
	var list []CatalogNativeProgram
	for _, disposition := range catalog.Tools {
		tool := strings.TrimSpace(disposition.Tool)
		if tool == "" {
			continue
		}
		for _, form := range disposition.CommandForms {
			form = strings.TrimSpace(form)
			if form == "" {
				continue
			}
			byForm[form] = tool
			list = append(list, CatalogNativeProgram{Command: form, Tool: tool})
		}
	}
	return catalogFormIndex{byForm: byForm, list: list}, nil
})

// CatalogNativePrograms returns every (command form, tool identity) pair
// declared in the product's command language catalog.
func CatalogNativePrograms() ([]CatalogNativeProgram, error) {
	idx, err := catalogFormTools()
	if err != nil {
		return nil, err
	}
	return slices.Clone(idx.list), nil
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
	if ctx == nil {
		ctx = context.Background()
	}
	idx, err := catalogFormTools()
	if err != nil {
		return NativeResolutionResult{}, err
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
		if resolveErr != nil || !ok || spec.Name == "" || spec.Name == "external" {
			return
		}
		tool := idx.byForm[spec.Name]
		if tool == "" {
			return
		}
		if dynamicArg {
			out.DynamicCommand = true
		}
		var args map[string]any
		if bound, bindErr := binder.Bind(spec, fields); bindErr == nil {
			args = bound.Review(tool).Arguments()
		} else {
			args = map[string]any{
				"command":  spec.Name,
				"operands": fieldsOperands(fields),
			}
		}
		out.Operations = append(out.Operations, ResolvedNativeOperation{
			Tool:    tool,
			Command: spec.Name,
			Args:    args,
			Argv:    fields.Values(),
		})
	})
	return out, nil
}

func fieldsOperands(fields Fields) []any {
	if len(fields) <= 1 {
		return nil
	}
	out := make([]any, 0, len(fields)-1)
	for _, f := range fields[1:] {
		out = append(out, f.Value)
	}
	return out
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
