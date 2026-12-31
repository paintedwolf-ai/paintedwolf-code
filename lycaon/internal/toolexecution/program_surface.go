package toolexecution

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// NativeOperationSelection freezes host-selected typed definitions independently
// of retained JSON handlers. Definitions carry no execution grants.
type NativeOperationSelection struct {
	offered        commandprogram.OfferedOperations
	known          commandprogram.OfferedOperations
	definitions    []toolcontract.OperationDefinition
	denied         map[string]map[string]bool
	identityDenied map[string]bool
}

// Definitions returns detached immutable declarations for catalog presentation.
func (s NativeOperationSelection) Definitions() []toolcontract.OperationDefinition {
	return append([]toolcontract.OperationDefinition(nil), s.definitions...)
}

// SelectNativeOperations admits only explicit public native bindings. Registering
// an unrelated hidden JSON handler cannot add it to this catalog.
func (e *Metadata) SelectNativeOperations(ctx context.Context, filter platform.ToolFilter, active []toolcontract.OperationDefinition) (NativeOperationSelection, error) {
	if e == nil || filter.ProfileID == "" {
		return NativeOperationSelection{}, fmt.Errorf("native operation surface requires explicit profile")
	}
	policy, ok := e.policy.(interface {
		CommandOperationAllowed(context.Context, string, string, string) (bool, error)
	})
	if !ok {
		return NativeOperationSelection{}, fmt.Errorf("native operation profile policy required")
	}
	selected := NativeOperationSelection{definitions: make([]toolcontract.OperationDefinition, 0, len(active))}
	seen := make(map[string]bool, len(active))
	surfaceTools, err := surfaceCommandFormTools(filter.SurfaceID)
	if err != nil {
		return NativeOperationSelection{}, err
	}
	for _, definition := range active {
		if err := definition.ValidateNativeCommands(); err != nil {
			return NativeOperationSelection{}, err
		}
		facts := definition.ReadOnlyFacts()
		if seen[facts.Identity] {
			return NativeOperationSelection{}, fmt.Errorf("duplicate native operation %q", facts.Identity)
		}
		seen[facts.Identity] = true
		identityAllowed, err := policy.CommandOperationAllowed(ctx, filter.ProfileID, facts.Identity, "")
		if err != nil {
			return NativeOperationSelection{}, err
		}
		if surfaceTools != nil && toolcontract.CommandFormTool(facts.Identity) && !surfaceTools[facts.Identity] {
			identityAllowed = false
		}
		if !identityAllowed {
			if selected.identityDenied == nil {
				selected.identityDenied = map[string]bool{}
			}
			selected.identityDenied[facts.Identity] = true
		}
		var denied map[string]bool
		anyAllowed := false
		for _, command := range facts.Commands {
			allowed, err := policy.CommandOperationAllowed(ctx, filter.ProfileID, facts.Identity, command.Name)
			if err != nil {
				return NativeOperationSelection{}, err
			}
			if !identityAllowed || !surfaceAllowsCommandForm(surfaceTools, command.Name) {
				allowed = false
			}
			if !allowed {
				if denied == nil {
					denied = map[string]bool{}
				}
				denied[command.Name] = true
			} else {
				anyAllowed = true
			}
		}
		if denied != nil {
			if selected.denied == nil {
				selected.denied = map[string]map[string]bool{}
			}
			selected.denied[facts.Identity] = denied
		}
		if anyAllowed {
			selected.definitions = append(selected.definitions, definition)
		}
	}
	selected.known = commandprogram.Offer(active...)
	selected.offered = commandprogram.Offer(selected.definitions...)
	return selected, nil
}
