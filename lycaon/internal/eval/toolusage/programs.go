package toolusage

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

type stageKind uint8

const (
	stageOther stageKind = iota
	stageRead
	stageSearch
	stageFind
)

// programStage is one catalog command written in a command program.
type programStage struct {
	command string
	kind    stageKind
	// paths are the files a read names; a read of a pipe has none.
	paths []string
	whole bool
}

// programStages lists the catalog commands of one recorded command call. A
// program that does not parse ran nothing.
func programStages(ctx context.Context, rawArgs json.RawMessage) []programStage {
	var args struct {
		Command string `json:"command"`
	}
	if json.Unmarshal(rawArgs, &args) != nil || strings.TrimSpace(args.Command) == "" {
		return nil
	}
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	if err != nil {
		return nil
	}
	memory, err := toolcontract.NewProgramMemory(limits)
	if err != nil {
		return nil
	}
	parsed, err := commandsurface.ParseAdmitted(ctx, memory, []byte(args.Command), commandsurface.ParseOptions{SourceName: "capture"})
	if err != nil {
		return nil
	}
	defer func() { _ = parsed.Close() }()
	snapshot, err := parsed.SnapshotWithMemory(ctx, memory)
	if err != nil {
		return nil
	}
	defer func() { _ = snapshot.Close() }()
	var out []programStage
	commandsurface.WalkPlan(snapshot.Plan.Statements, commandsurface.PlanVisitor{Command: func(node commandsurface.CommandNode) {
		command, ok := node.(commandsurface.SimpleCommand)
		if !ok {
			return
		}
		fields := make(commandprogram.Fields, len(command.Words))
		for i, word := range command.Words {
			fields[i].Value = writtenWord(args.Command, word)
		}
		if stage, ok := bindStage(ctx, fields); ok {
			out = append(out, stage)
		}
	}})
	return out
}

// writtenWord is a word's literal text, or its source when a variable or
// substitution decides the value.
func writtenWord(source string, word commandsurface.DeferredWord) string {
	if text, ok := commandsurface.StaticWordText(word); ok {
		return text
	}
	return strings.Trim(source[word.Span.StartByte:word.Span.EndByte], `"`)
}

func bindStage(ctx context.Context, fields commandprogram.Fields) (programStage, bool) {
	if len(fields) == 0 {
		return programStage{}, false
	}
	spec, known, err := commandprogram.ResolveCommand(fields)
	if err != nil || !known {
		return programStage{}, false
	}
	stage := programStage{command: spec.Name}
	switch spec.Name {
	case "grep", "rg":
		stage.kind = stageSearch
	case "find":
		stage.kind = stageFind
	case "cat", "nl", "head", "tail", "sed":
		bound, bindErr := (commandprogram.CatalogBinder{}).Bind(spec, fields)
		if bindErr != nil || !deliversContent(ctx, spec, fields) {
			return stage, true
		}
		stage.paths = readPaths(spec, bound)
		if len(stage.paths) > 0 {
			stage.kind = stageRead
			stage.whole = spec.Name == "cat" || spec.Name == "nl"
		}
	}
	return stage, true
}

// deliversContent excludes a form that writes instead of printing, such as sed -i.
func deliversContent(ctx context.Context, spec toolcontract.CommandSpecification, fields commandprogram.Fields) bool {
	resolved, ok := commandmode.Resolve(ctx, fields.Values())
	if !ok {
		return false
	}
	for _, effect := range spec.Effects {
		if effect.Mode == resolved.Mode {
			return slices.Contains(effect.Requires, "read") && !slices.Contains(effect.Requires, "write")
		}
	}
	return false
}

func readPaths(spec toolcontract.CommandSpecification, bound commandprogram.BoundArgv) []string {
	operands := bound.Operands().Values()
	if spec.Name == "sed" && len(bound.Options("-e")) == 0 && len(bound.Options("-f")) == 0 {
		operands = operands[min(1, len(operands)):]
	}
	var paths []string
	for _, operand := range operands {
		if operand != "-" {
			paths = append(paths, operand)
		}
	}
	return paths
}
