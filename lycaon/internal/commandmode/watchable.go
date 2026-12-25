package commandmode

import (
	"context"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// UnwatchableReason is why a command cannot be run again on a change.
type UnwatchableReason string

const (
	// UnwatchableNoDependencyModel is a result that depends on something no
	// notice comes for, such as the time.
	UnwatchableNoDependencyModel UnwatchableReason = "no_dependency_model"
	UnwatchableExternalExecution UnwatchableReason = "external_execution"
	UnwatchableRecordsAccess     UnwatchableReason = "records_access"
	UnwatchableMutation          UnwatchableReason = "mutation"
	UnwatchableNetwork           UnwatchableReason = "network"
)

// Unwatchable is the first operation of a command that keeps it from being
// watched.
type Unwatchable struct {
	Reason UnwatchableReason
	// Command is the operation's name as written.
	Command string
}

// Watchability is what the words of a program show about watching its result.
type Watchability struct {
	// Unwatchable is the first operation that prevents it, or nil.
	Unwatchable *Unwatchable
	// OnlyPaths names an operation that runs a program of the project. The
	// command runs again when a path changes, never because time passed.
	OnlyPaths string
}

// JudgeWatch judges a program by its words. A word known only at run time is
// judged when a run reaches it, by the same declarations.
func JudgeWatch(ctx context.Context, stmts []commandsurface.Statement) Watchability {
	functions := commandsurface.DeclaredFunctions(stmts)
	var judged Watchability
	commandsurface.WalkSimpleCommands(stmts, func(command commandsurface.SimpleCommand) {
		if judged.Unwatchable != nil {
			return
		}
		var words []string
		for _, word := range command.Words {
			text, static := commandsurface.StaticWordText(word)
			if !static {
				break
			}
			words = append(words, text)
		}
		if len(words) > 0 && !functions[words[0]] {
			judged.words(ctx, words, len(words) == len(command.Words))
		}
	})
	return judged
}

// words judges the leading words of one operation; whole reports
// that there are no others.
func (w *Watchability) words(ctx context.Context, words []string, whole bool) {
	argv := make(commandprogram.Fields, len(words))
	for i, word := range words {
		argv[i] = commandprogram.Field{Value: word}
	}
	spec, native, err := commandprogram.ResolveCommand(argv)
	if err != nil {
		return
	}
	if !native || spec.ProgramSelector {
		w.Unwatchable = &Unwatchable{Reason: UnwatchableExternalExecution, Command: words[0]}
		return
	}
	var mode string
	switch {
	case len(spec.Effects) == 1:
		mode = spec.Effects[0].Mode
	case !whole:
		return
	default:
		bound, ok := Resolve(ctx, words)
		if !ok {
			return
		}
		if spec, mode = loadCatalogLookup().specs[bound.Command], bound.Mode; bound.ReadOnlyMode != "" {
			mode = bound.ReadOnlyMode
		}
	}
	effect, _ := spec.Effect(mode)
	child, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	effects, err := effect.CommandEffects(&child)
	if err != nil {
		return
	}
	for _, class := range effects.Classes() {
		switch class {
		case toolcontract.CommandMutation:
			w.Unwatchable = &Unwatchable{Reason: UnwatchableMutation, Command: spec.Name}
			return
		case toolcontract.CommandNetworkEgress:
			w.Unwatchable = &Unwatchable{Reason: UnwatchableNetwork, Command: spec.Name}
			return
		case toolcontract.CommandExternalExec:
			w.Unwatchable = &Unwatchable{Reason: UnwatchableExternalExecution, Command: spec.Name}
			return
		case toolcontract.CommandReadOnly:
		}
	}
	source := effect.ResultFrom
	if whole {
		source = ResultSource(spec, mode, argv)
	}
	switch source {
	case toolcontract.ResultFromHost:
		w.Unwatchable = &Unwatchable{Reason: UnwatchableNoDependencyModel, Command: spec.Name}
		return
	case toolcontract.ResultFromRecords:
		w.Unwatchable = &Unwatchable{Reason: UnwatchableRecordsAccess, Command: spec.Name}
		return
	case toolcontract.ResultFromChild:
		if !whole {
			return
		}
		run, declared := ChildArgv(commandprogram.CatalogBinder{}, spec, argv)
		if !declared {
			if bound, err := BindSearchArgv(spec, argv); err == nil {
				run = PrefixedArgv(spec.Name, bound).Values()
			}
		}
		if len(run) > 0 {
			w.words(ctx, run, true)
		}
	case toolcontract.ResultFromProgram:
		w.OnlyPaths = spec.Name
	case toolcontract.ResultFromFiles, toolcontract.ResultFromRepository:
	}
}
