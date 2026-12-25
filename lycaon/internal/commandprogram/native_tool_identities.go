package commandprogram

import (
	"context"
	"maps"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// SubmittedSourceUnit names the source a program was submitted as. Commands of
// a sourced file or an evaluated string belong to another unit.
const SubmittedSourceUnit = "submitted"

// ResolvedNativeOperation is one cataloged command resolved from a command
// plan using the same parser, ResolveCommand lookup, and CatalogBinder that
// ProgramDispatcher uses at run time.
type ResolvedNativeOperation struct {
	// Tool is the command's catalog stage tool; empty when it has none.
	Tool    string
	Command string
	Spec    toolcontract.CommandSpecification
	// Review is the bound form's review record; its OperationID is the
	// caller's to set to the stage identity, as the dispatcher does.
	Review ArgvReview
	Argv   []string
	// Inputs are the files the command's own "<" redirects name.
	Inputs []string
	// Node is the statement's place in the submitted source.
	Node string
	// Dynamic marks a command with a word known only when it is reached.
	Dynamic bool
}

// NativeResolutionResult is the typed outcome of preflight command resolution.
type NativeResolutionResult struct {
	Operations     []ResolvedNativeOperation
	DynamicCommand bool
}

// createStageTools names the tool of utilities whose catalog entry has no
// structured tool disposition: they create and replace files through the
// write operation.
var createStageTools = map[string]string{"touch": "write", "mktemp": "write", "patch": "write"}

var catalogStageTools = sync.OnceValues(func() (map[string]string, error) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return nil, err
	}
	byForm := make(map[string]string, len(catalog.Commands))
	for _, disposition := range catalog.Tools {
		tool := strings.TrimSpace(disposition.Tool)
		if tool == "" {
			continue
		}
		for _, form := range disposition.CommandForms {
			if form = strings.TrimSpace(form); form != "" {
				byForm[form] = tool
			}
		}
	}
	maps.Copy(byForm, createStageTools)
	return byForm, nil
})

// StageTool is the tool a command program binds a reached stage of command to,
// from the catalog: its tool disposition, or the write operation for a file
// creating utility; empty when the command has neither. The registry's
// ProgramStageTool turns it into the identity the stage runs under.
func StageTool(command string) (string, error) {
	tools, err := catalogStageTools()
	if err != nil {
		return "", err
	}
	return tools[command], nil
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
	stageTools, err := catalogStageTools()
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
	commandsurface.WalkSimpleCommands(snapshot.Plan.Statements, func(stmt commandsurface.Statement, cmd commandsurface.SimpleCommand) {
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
		inputs, dynamicInput := staticInputs(stmt.Redirects)
		dynamicArg = dynamicArg || dynamicInput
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
			Tool:    stageTools[spec.Name],
			Command: spec.Name,
			Spec:    spec,
			Review:  bound.Review(""),
			Argv:    fields.Values(),
			Inputs:  inputs,
			Node:    string(stmt.ID),
			Dynamic: dynamicArg,
		})
	})
	return out, nil
}

func staticInputs(redirects []commandsurface.ProgramRedirect) (inputs []string, dynamic bool) {
	for _, redirect := range redirects {
		if redirect.Operator != "<" {
			continue
		}
		path, ok := commandsurface.StaticWordText(redirect.Target)
		if !ok {
			dynamic = true
			continue
		}
		inputs = append(inputs, path)
	}
	return inputs, dynamic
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
