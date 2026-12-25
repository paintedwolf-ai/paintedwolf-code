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

// FindUnwatchable returns the first operation that the words of a program show
// to be unwatchable, or nil. A word known only at run time is judged when a run
// reaches it, by the same declarations.
func FindUnwatchable(ctx context.Context, stmts []commandsurface.Statement) *Unwatchable {
	functions := commandsurface.DeclaredFunctions(stmts)
	var found *Unwatchable
	commandsurface.WalkSimpleCommands(stmts, func(command commandsurface.SimpleCommand) {
		if found != nil {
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
			found = unwatchableWords(ctx, words, len(words) == len(command.Words))
		}
	})
	return found
}

// unwatchableWords judges the leading words of one operation; whole reports
// that there are no others.
func unwatchableWords(ctx context.Context, words []string, whole bool) *Unwatchable {
	argv := make(commandprogram.Fields, len(words))
	for i, word := range words {
		argv[i] = commandprogram.Field{Value: word}
	}
	spec, native, err := commandprogram.ResolveCommand(argv)
	if err != nil {
		return nil
	}
	if !native || spec.ProgramSelector {
		return &Unwatchable{Reason: UnwatchableExternalExecution, Command: words[0]}
	}
	var mode string
	switch {
	case len(spec.Effects) == 1:
		mode = spec.Effects[0].Mode
	case !whole:
		return nil
	default:
		bound, ok := Resolve(ctx, words)
		if !ok {
			return nil
		}
		if spec, mode = loadCatalogLookup().specs[bound.Command], bound.Mode; bound.ReadOnlyMode != "" {
			mode = bound.ReadOnlyMode
		}
	}
	effect, _ := spec.Effect(mode)
	child, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	effects, err := effect.CommandEffects(&child)
	if err != nil {
		return nil
	}
	for _, class := range effects.Classes() {
		switch class {
		case toolcontract.CommandMutation:
			return &Unwatchable{Reason: UnwatchableMutation, Command: spec.Name}
		case toolcontract.CommandNetworkEgress:
			return &Unwatchable{Reason: UnwatchableNetwork, Command: spec.Name}
		case toolcontract.CommandExternalExec:
			return &Unwatchable{Reason: UnwatchableExternalExecution, Command: spec.Name}
		case toolcontract.CommandReadOnly:
		}
	}
	source := effect.ResultFrom
	if whole {
		source = ResultSource(spec, mode, argv)
	}
	switch source {
	case toolcontract.ResultFromHost:
		return &Unwatchable{Reason: UnwatchableNoDependencyModel, Command: spec.Name}
	case toolcontract.ResultFromRecords:
		return &Unwatchable{Reason: UnwatchableRecordsAccess, Command: spec.Name}
	case toolcontract.ResultFromChild:
		if run, ok := ChildArgv(commandprogram.CatalogBinder{}, spec, argv); ok && whole && len(run) > 0 {
			return unwatchableWords(ctx, run, true)
		}
	case toolcontract.ResultFromFiles, toolcontract.ResultFromRepository:
	}
	return nil
}
