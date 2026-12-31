package commandprogram

import (
	"context"
	"maps"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/pattern"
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

	// A program whose checks cannot be read is refused when it starts.
	checks, _ := ReadChecks(commandLine, snapshot.Plan.Statements)
	var out NativeResolutionResult
	binder := CatalogBinder{}
	walkWrittenDirectories(snapshot.Plan.Statements, func(stmt commandsurface.Statement, cmd commandsurface.SimpleCommand, directory *writtenDirectory) {
		if len(cmd.Words) == 0 {
			return
		}
		fields, undecided := writtenFields(cmd.Words)
		if len(fields) == 0 {
			return
		}
		spec, ok, resolveErr := ResolveCommand(fields)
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
			Check:     checks.judges(cmd.Span),
		})
		if spec.Name == "cd" {
			directory.change(bound, undecided)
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
		path, static, fixed := writtenWord(redirect.Target)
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
func writtenFields(words []commandsurface.DeferredWord) (fields Fields, undecided bool) {
	out := make(Fields, 0, len(words))
	for i, w := range words {
		text, static, fixed := writtenWord(w)
		if !static && i == 0 {
			return nil, true
		}
		undecided = undecided || !fixed && i > 0
		if static {
			out = append(out, Field{Value: text})
		}
	}
	return out, undecided
}

// writtenWord is a word's text after quote removal, as expansion removes
// quotes. static is false for a word that expands a value. fixed is false when
// the word can still become other text: it names the home directory or is a
// pathname pattern.
func writtenWord(word commandsurface.DeferredWord) (text string, static, fixed bool) {
	if _, ok := commandsurface.StaticWordText(word); !ok {
		return "", false, false
	}
	var b strings.Builder
	fixed = true
	literal := func(value string, quote expand.QuoteContext) {
		expand.RemoveQuotes(value, quote, func(piece string, escaped bool) {
			b.WriteString(piece)
			if quote == expand.UnquotedText && !escaped && pattern.HasMeta(piece, 0) {
				fixed = false
			}
		})
	}
	for i, part := range word.Parts {
		switch part := part.(type) {
		case commandsurface.LiteralPart:
			fixed = fixed && (i > 0 || !strings.HasPrefix(part.Value, "~"))
			literal(part.Value, expand.UnquotedText)
		case commandsurface.SingleQuotedPart:
			b.WriteString(part.Value)
		case commandsurface.DoubleQuotedPart:
			for _, inner := range part.Parts {
				if text, ok := inner.(commandsurface.LiteralPart); ok {
					literal(text.Value, expand.DoubleQuotedText)
				}
			}
		}
	}
	return b.String(), true, fixed
}
