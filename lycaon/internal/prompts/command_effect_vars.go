package prompts

import (
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// commandFlags is what command may do beyond reading, as prompts describe it.
type commandFlags struct {
	mutation      bool
	externalExec  bool
	networkEgress bool
	stopsJobs     bool
}

// commandEffectFlags projects an effect set. An empty set allows nothing.
func commandEffectFlags(commandEnabled bool, effects toolcontract.CommandEffects) commandFlags {
	allows := func(class toolcontract.CommandEffectClass) bool {
		required, err := toolcontract.NewCommandEffects(class)
		return commandEnabled && err == nil && effects.Allows(required)
	}
	return commandFlags{
		mutation:      allows(toolcontract.CommandMutation),
		externalExec:  allows(toolcontract.CommandExternalExec),
		networkEgress: allows(toolcontract.CommandNetworkEgress),
		stopsJobs:     commandEnabled && slices.Contains(effects.Tokens(), toolcontract.TokenSessionProcessControl),
	}
}

// commandVarEffects is each prompt variable that states one command authority.
var commandVarEffects = sync.OnceValue(func() map[string]toolcontract.CommandEffects {
	stops, _ := toolcontract.NewCommandTokens(toolcontract.TokenSessionProcessControl)
	out := map[string]toolcontract.CommandEffects{"token_session_owned_process_control": stops}
	for name, class := range map[string]toolcontract.CommandEffectClass{
		"profile_command_mutation":       toolcontract.CommandMutation,
		"profile_command_external_exec":  toolcontract.CommandExternalExec,
		"profile_command_network_egress": toolcontract.CommandNetworkEgress,
	} {
		out[name], _ = toolcontract.NewCommandEffects(class)
	}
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
