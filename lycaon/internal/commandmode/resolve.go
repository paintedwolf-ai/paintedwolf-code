package commandmode

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

type catalogLookup struct {
	specs         map[string]toolcontract.CommandSpecification
	declaredModes map[string]map[string]bool
}

var loadCatalogLookup = sync.OnceValue(func() catalogLookup {
	out := catalogLookup{
		specs:         map[string]toolcontract.CommandSpecification{},
		declaredModes: map[string]map[string]bool{},
	}
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return out
	}
	for _, spec := range catalog.Commands {
		out.specs[spec.Name] = spec
		modes := make(map[string]bool, len(spec.Effects))
		for _, eff := range spec.Effects {
			if eff.Mode != "" {
				modes[eff.Mode] = true
			}
		}
		out.declaredModes[spec.Name] = modes
	}
	return out
})

// KnownMode reports whether mode is declared on command in the language catalog.
func KnownMode(command, mode string) bool {
	if command == "" || mode == "" {
		return false
	}
	return loadCatalogLookup().declaredModes[command][mode]
}

// Resolve binds words to the command that the program runner runs for them and
// selects the invocation's effect mode.
func Resolve(ctx context.Context, words []string) (BoundInvocation, bool) {
	fields := make(commandprogram.Fields, len(words))
	for i, w := range words {
		fields[i] = commandprogram.Field{Value: w}
	}
	spec, ok, err := commandprogram.ResolveCommand(fields)
	if err != nil || !ok {
		return BoundInvocation{}, false
	}
	// An umbrella's subcommand words select its mode, never the umbrella.
	if len(words) > 1 && spec.Child != nil && spec.Child.Source == toolcontract.ChildFromSubcommand {
		return BoundInvocation{}, false
	}
	return resolveSpec(ctx, spec, fields)
}

func resolveSpec(ctx context.Context, spec toolcontract.CommandSpecification, fields commandprogram.Fields) (BoundInvocation, bool) {
	if len(spec.Effects) == 0 {
		return BoundInvocation{}, false
	}
	bound, err := BindSearchArgv(spec, fields)
	if err != nil {
		return BoundInvocation{}, false
	}
	if len(spec.Effects) == 1 {
		mode := spec.Effects[0].Mode
		if !KnownMode(spec.Name, mode) {
			return BoundInvocation{}, false
		}
		return BoundInvocation{Command: spec.Name, Mode: mode}, true
	}
	var mode string
	var ok bool
	if spec.ModeSelector == toolcontract.ModeSelectorSedScript {
		mode, ok = SelectSedMode(ctx, bound)
	} else {
		mode, ok = SelectMode(spec, bound)
	}
	if !ok || !KnownMode(spec.Name, mode) {
		return BoundInvocation{}, false
	}
	inv := BoundInvocation{Command: spec.Name, Mode: mode}
	if readOnly, known := SelectModeUnder(spec, bound, true); known && readOnly != mode {
		inv.ReadOnlyMode = readOnly
	}
	return inv, true
}
