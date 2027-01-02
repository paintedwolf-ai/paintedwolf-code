package prompts

import (
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// commandFlags is what command may do beyond reading, as prompts describe it.
type commandFlags struct {
	mutation            bool
	externalExec        bool
	networkEgress       bool
	stopsJobs           bool
	awaitsHostCondition bool
}

// commandEffectFlags projects an effect set. An empty set allows nothing.
func commandEffectFlags(commandEnabled bool, effects toolcontract.CommandEffects) commandFlags {
	allows := func(class toolcontract.CommandEffectClass) bool {
		required, err := toolcontract.NewCommandEffects(class)
		return commandEnabled && err == nil && effects.Allows(required)
	}
	tokens := effects.Tokens()
	return commandFlags{
		mutation:            allows(toolcontract.CommandMutation),
		externalExec:        allows(toolcontract.CommandExternalExec),
		networkEgress:       allows(toolcontract.CommandNetworkEgress),
		stopsJobs:           commandEnabled && slices.Contains(tokens, toolcontract.TokenSessionProcessControl),
		awaitsHostCondition: commandEnabled && slices.Contains(tokens, toolcontract.TokenAwaitHostCondition),
	}
}

// commandVarEffects is each prompt variable that states one command authority.
var commandVarEffects = sync.OnceValue(func() map[string]toolcontract.CommandEffects {
	stops, _ := toolcontract.NewCommandTokens(toolcontract.TokenSessionProcessControl)
	awaits, _ := toolcontract.NewCommandTokens(toolcontract.TokenAwaitHostCondition)
	out := map[string]toolcontract.CommandEffects{}
	out[ReaderFactTokenSessionOwnedProcessControl.Name] = stops
	out[ReaderFactTokenAwaitHostCondition.Name] = awaits
	out[ReaderFactProfileCommandMutation.Name], _ = toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	out[ReaderFactProfileCommandExternalExec.Name], _ = toolcontract.NewCommandEffects(toolcontract.CommandExternalExec)
	out[ReaderFactProfileCommandNetworkEgress.Name], _ = toolcontract.NewCommandEffects(toolcontract.CommandNetworkEgress)
	return out
})

// commandEffectsFromVars is the effect set the variables state, the inverse of
// commandEffectFlags, and whether they state any command authority at all.
func commandEffectsFromVars(vars map[string]any) (effects toolcontract.CommandEffects, stated bool) {
	for name, effect := range commandVarEffects() {
		value, present := vars[name]
		stated = stated || present
		if value == true {
			effects |= effect
		}
	}
	return effects, stated
}
