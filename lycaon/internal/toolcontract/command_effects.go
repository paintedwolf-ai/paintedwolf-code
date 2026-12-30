package toolcontract

import (
	"fmt"
	"slices"
)

// CommandEffectClass is a compiled operation axis, independent of command names
// and the confinement floor. Permission still requires the executing owner.
type CommandEffectClass string

const (
	CommandReadOnly      CommandEffectClass = "read_only"
	CommandMutation      CommandEffectClass = "mutation"
	CommandExternalExec  CommandEffectClass = "external_exec"
	CommandNetworkEgress CommandEffectClass = "network_egress"
)

// CommandEffects is a set, so a stage requiring both mutation and egress must
// satisfy both restrictions. Zero admits no operation.
type CommandEffects uint8

// commandEffectBits is every effect class with its bit, in the order prompts
// and rejections name them.
var commandEffectBits = []struct {
	class CommandEffectClass
	bit   CommandEffects
}{
	{CommandReadOnly, 1},
	{CommandMutation, 2},
	{CommandExternalExec, 4},
	{CommandNetworkEgress, 8},
}

func commandEffectBit(class CommandEffectClass) CommandEffects {
	for _, effect := range commandEffectBits {
		if effect.class == class {
			return effect.bit
		}
	}
	return 0
}

func NewCommandEffects(classes ...CommandEffectClass) (CommandEffects, error) {
	var effects CommandEffects
	for _, class := range classes {
		bit := commandEffectBit(class)
		if bit == 0 {
			return 0, fmt.Errorf("unknown command effect class %q", class)
		}
		if effects&bit != 0 {
			return 0, fmt.Errorf("duplicate command effect class %q", class)
		}
		effects |= bit
	}
	return effects, nil
}

// AllCommandEffects returns the set of every command effect.
func AllCommandEffects() CommandEffects {
	var all CommandEffects
	for _, effect := range commandEffectBits {
		all |= effect.bit
	}
	return all
}

// Allows requires every selected effect, not any matching class.
func (allowed CommandEffects) Allows(required CommandEffects) bool {
	return required != 0 && required & ^AllCommandEffects() == 0 && required & ^allowed == 0
}

// Classes returns a detached canonical projection for prompts and rejections.
func (effects CommandEffects) Classes() []CommandEffectClass {
	var classes []CommandEffectClass
	for _, effect := range commandEffectBits {
		if effects&effect.bit != 0 {
			classes = append(classes, effect.class)
		}
	}
	return classes
}

// listRequirement declares access to names and attributes, never to content.
const listRequirement = "list"

// NamesOnly reports whether the mode shows names and attributes of files and
// reads no content. What a child it runs reads is not part of the answer.
func (r EffectRequirement) NamesOnly() bool {
	return slices.Contains(r.Requires, listRequirement) && !r.ReadsContent()
}

// ReadsContent reports whether the mode may read what a file holds, apart from
// what a child it runs reads. Only requirements known to need no content say no.
func (r EffectRequirement) ReadsContent() bool {
	return len(r.Requires) == 0 || slices.ContainsFunc(r.Requires, func(requirement string) bool {
		switch requirement {
		case "pure", listRequirement, "write", "recovery", "review", "revision", "platform-metadata-capability", "bound-child-effect-set":
			return false
		}
		return true
	})
}

// CommandEffects compiles the selected catalog mode's requirements. Dynamic
// wrappers require their actual child's bound set; an unresolved child cannot
// be admitted by treating registration or a wrapper's own reads as authority.
func (r EffectRequirement) CommandEffects(child *CommandEffects) (CommandEffects, error) {
	if r.Mode == "" {
		return 0, fmt.Errorf("selected catalog effect mode required")
	}
	// An undeclared mode is unclassified, not read-only.
	if len(r.Requires) == 0 {
		return 0, fmt.Errorf("catalog effect mode %q declares no requirements", r.Mode)
	}
	var effects CommandEffects
	for _, requirement := range r.Requires {
		switch requirement {
		case "pure", "child-dispatch", "read", listRequirement, "read-request-inputs", "platform-metadata-capability", "session-resource-read", "await-owned-job", "confinement", "recovery", "review", "revision", "secret-disclosure":
			// These obligations remain with the existing execution/effect boundary.
		case "write", "managed-jar-write", "session-owned-process-control":
			effects |= commandEffectBit(CommandMutation)
		case "external-exec":
			effects |= commandEffectBit(CommandExternalExec)
		case "egress":
			effects |= commandEffectBit(CommandNetworkEgress)
		case "bound-child-effect-set":
			if child == nil || *child == 0 || *child & ^AllCommandEffects() != 0 {
				return 0, fmt.Errorf("bound child effect set required")
			}
			effects |= *child
		default:
			return 0, fmt.Errorf("unknown catalog effect requirement %q", requirement)
		}
	}
	if effects & ^commandEffectBit(CommandReadOnly) != 0 {
		effects &^= commandEffectBit(CommandReadOnly)
	} else {
		effects = commandEffectBit(CommandReadOnly)
	}
	return effects, nil
}

// CompileEffectModes compiles every effect mode the command declares, with a
// read-only child standing in for a bound child set, so an unclassified mode
// fails where the command is registered rather than when it first runs.
func (spec CommandSpecification) CompileEffectModes() error {
	if len(spec.Effects) == 0 {
		return fmt.Errorf("command %q declares no effect modes", spec.Name)
	}
	child := commandEffectBit(CommandReadOnly)
	for _, effect := range spec.Effects {
		if _, err := effect.CommandEffects(&child); err != nil {
			return fmt.Errorf("command %q: %w", spec.Name, err)
		}
	}
	return nil
}
