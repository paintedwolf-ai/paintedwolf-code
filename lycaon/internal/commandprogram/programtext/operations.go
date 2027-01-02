// Package programtext reads what a program's text, and the words of an
// installed program, will run, before anything runs.
package programtext

import (
	"context"
	"maps"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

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
	Review commandprogram.ArgvReview
	// Argv is the words the stage runs with, as far as the text decides them.
	Argv []string
	// Directory is where the text has the stage run: absolute, or relative to
	// the program's first directory, and empty for that directory itself.
	Directory string
	// Undecided reports that only the reached frame decides the words or the
	// directory, as it does for a variable, a substitution or a pathname
	// pattern.
	Undecided bool
	// Inputs are the files the command's own "<" redirects name.
	Inputs []string
	// Check reports that a verify judges the command.
	Check bool
}

// NativeResolutionResult is the typed outcome of preflight command resolution.
type NativeResolutionResult struct {
	Operations []ResolvedNativeOperation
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
// silently dropped. A command whose name only the run decides has no operation
// here; it is decided when reached.
func ResolveNativeOperations(ctx context.Context, commandLine string) (NativeResolutionResult, error) {
	commandLine = strings.TrimSpace(commandLine)
	if commandLine == "" {
		return NativeResolutionResult{}, nil
	}
	stageTools, err := catalogStageTools()
	if err != nil {
		return NativeResolutionResult{}, err
	}
	snapshot, release, err := writtenPlan(ctx, commandLine)
	if err != nil {
		return NativeResolutionResult{}, err
	}
	defer release()

	// A program whose checks cannot be read is refused when it starts.
	checks, _ := commandprogram.ReadChecks(commandLine, snapshot.Plan.Statements)
	var out NativeResolutionResult
	binder := commandprogram.CatalogBinder{}
	walkWrittenDirectories(snapshot.Plan.Statements, func(stmt commandsurface.Statement, cmd commandsurface.SimpleCommand, directory *writtenDirectory) {
		if len(cmd.Words) == 0 {
			return
		}
		fields, undecided := writtenFields(cmd.Words)
		if len(fields) == 0 {
			return
		}
		spec, ok, resolveErr := commandprogram.ResolveCommand(fields)
		if resolveErr != nil || !ok || spec.Name == "" {
			return
		}
		inputs, undecidedInput := staticInputs(stmt.Redirects)
		undecided = undecided || undecidedInput
		// A form that does not bind is refused when reached; it carries no
		// pre-run decision.
		bound, bindErr := binder.Bind(spec, fields)
		if bindErr != nil {
			return
		}
		out.Operations = append(out.Operations, ResolvedNativeOperation{
			Tool:      stageTools[spec.Name],
			Command:   spec.Name,
			Spec:      spec,
			Review:    bound.Review(""),
			Argv:      launchedWords(fields.Values()),
			Directory: directory.path,
			Undecided: undecided || directory.undecided,
			Inputs:    inputs,
			Check:     checks.Judges(cmd.Span),
		})
		if spec.Name == "cd" {
			directory.change(bound, undecided)
		}
	})
	return out, nil
}

// writtenPlan parses a program as the run does. release frees the plan.
func writtenPlan(ctx context.Context, commandLine string) (snapshot *commandsurface.ProgramSnapshotLease, release func(), err error) {
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	if err != nil {
		return snapshot, nil, err
	}
	memory, err := toolcontract.NewProgramMemory(limits)
	if err != nil {
		return snapshot, nil, err
	}
	parsed, err := commandsurface.ParseAdmitted(ctx, memory, []byte(commandLine), commandsurface.ParseOptions{SourceName: "preflight"})
	if err != nil {
		return snapshot, nil, err
	}
	snapshot, err = parsed.SnapshotWithMemory(ctx, memory)
	if err != nil {
		_ = parsed.Close()
		return snapshot, nil, err
	}
	return snapshot, func() {
		_ = snapshot.Close()
		_ = parsed.Close()
	}, nil
}

// UnknownValue stands in a written command for a value that only the run
// supplies.
const UnknownValue = "\uFFFD"

// WrittenCommands are the words of every command in a program's text, at any
// depth, whose name the text gives.
func WrittenCommands(ctx context.Context, commandLine string) ([][]string, error) {
	commandLine = strings.TrimSpace(commandLine)
	if commandLine == "" {
		return nil, nil
	}
	snapshot, release, err := writtenPlan(ctx, commandLine)
	if err != nil {
		return nil, err
	}
	defer release()
	var out [][]string
	commandsurface.WalkSimpleCommands(snapshot.Plan.Statements, func(cmd commandsurface.SimpleCommand) {
		words := make([]string, len(cmd.Words))
		for i, word := range cmd.Words {
			words[i], _ = commandsurface.WordText(word, UnknownValue)
		}
		if len(words) > 0 && !strings.Contains(words[0], UnknownValue) {
			out = append(out, words)
		}
	})
	return out, nil
}

// staticInputs returns the files the "<" redirects name. undecided reports that
// only the run decides one of them.
func staticInputs(redirects []commandsurface.ProgramRedirect) (inputs []string, undecided bool) {
	for _, redirect := range redirects {
		if redirect.Operator != "<" {
			continue
		}
		path, static, fixed := commandsurface.WrittenWord(redirect.Target)
		undecided = undecided || !fixed
		if static {
			inputs = append(inputs, path)
		}
	}
	return inputs, undecided
}

// launchedWords drops the explicit "external --" selector, which selects the
// program and is not one of its words.
func launchedWords(argv []string) []string {
	if len(argv) >= 2 && toolcontract.IsExternalLaunchForm(argv[0]) && argv[1] == "--" {
		return argv[2:]
	}
	return argv
}

// writtenFields is a command's fields as its text gives them, without the
// words only the run can supply. undecided reports that a word was left out or
// can still change. A command whose name is left out has no fields.
func writtenFields(words []commandsurface.DeferredWord) (fields commandprogram.Fields, undecided bool) {
	out := make(commandprogram.Fields, 0, len(words))
	for i, w := range words {
		text, static, fixed := commandsurface.WrittenWord(w)
		if !static && i == 0 {
			return nil, true
		}
		undecided = undecided || !fixed && i > 0
		if static {
			out = append(out, commandprogram.Field{Value: text})
		}
	}
	return out, undecided
}
