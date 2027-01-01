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

// CommandToken is one named authority over the host's own services that a
// profile allows apart from the effect classes: using it changes no project
// file and starts no process.
type CommandToken string

const (
	// TokenSessionProcessControl stops the session's own jobs and their processes.
	TokenSessionProcessControl CommandToken = "session-owned-process-control"
	// TokenAwaitHostCondition waits for a watched query or for what a watch has
	// to tell.
	TokenAwaitHostCondition CommandToken = "await-host-condition"
	// TokenLoopbackProbe lets the host ask an endpoint of this machine whether it
	// is ready.
	TokenLoopbackProbe CommandToken = "loopback-probe"
	// TokenRegisterSubscription starts and changes the session's own watches.
	TokenRegisterSubscription CommandToken = "register-subscription"
)

var commandTokens = []CommandToken{
	TokenSessionProcessControl, TokenAwaitHostCondition, TokenLoopbackProbe, TokenRegisterSubscription,
}

// CommandEffects is the set of effect classes and tokens an operation requires
// or a reader allows, so a stage requiring both mutation and egress must
// satisfy both restrictions. Zero admits no operation.
type CommandEffects uint16

const (
	commandClassBits      CommandEffects = 1<<4 - 1
	firstCommandTokenBit  CommandEffects = 1 << 4
	readOnlyCommandEffect CommandEffects = 1
)

func commandTokenBit(token CommandToken) CommandEffects {
	index := slices.Index(commandTokens, token)
	if index < 0 {
		return 0
	}
	return firstCommandTokenBit << index
}

// AllCommandTokens returns the set holding every declared token.
func AllCommandTokens() CommandEffects {
	return firstCommandTokenBit<<len(commandTokens) - firstCommandTokenBit
}

// NewCommandTokens returns the set holding tokens, refusing an undeclared or
// repeated name.
func NewCommandTokens(tokens ...CommandToken) (CommandEffects, error) {
	var set CommandEffects
	for _, token := range tokens {
		bit := commandTokenBit(token)
		if bit == 0 {
			return 0, fmt.Errorf("unknown command token %q", token)
		}
		if set&bit != 0 {
			return 0, fmt.Errorf("duplicate command token %q", token)
		}
		set |= bit
	}
	return set, nil
}

// valid reports a nonempty set of declared classes and tokens.
func (effects CommandEffects) valid() bool {
	return effects != 0 && effects&^(commandClassBits|AllCommandTokens()) == 0
}

// withoutImpliedRead drops read_only from a set that requires anything more.
func (effects CommandEffects) withoutImpliedRead() CommandEffects {
	if effects&^readOnlyCommandEffect != 0 {
		return effects &^ readOnlyCommandEffect
	}
	return effects
}

// RestrictClasses narrows the effect classes to allowed and keeps the tokens: a
// posture, ask mode or read-only surface limits what a command may change, not
// the reader's authority over its own jobs. Allowing no class allows nothing.
func (effects CommandEffects) RestrictClasses(allowed CommandEffects) CommandEffects {
	if allowed&commandClassBits == 0 {
		return 0
	}
	return effects & (allowed | AllCommandTokens())
}

func commandEffectBit(class CommandEffectClass) CommandEffects {
	switch class {
	case CommandReadOnly:
		return 1
	case CommandMutation:
		return 2
	case CommandExternalExec:
		return 4
	case CommandNetworkEgress:
		return 8
	default:
		return 0
	}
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

// AllCommandEffects returns the full four-axis command effect set. It holds no
// token: each is allowed by name.
func AllCommandEffects() CommandEffects {
	return commandEffectBit(CommandReadOnly) |
		commandEffectBit(CommandMutation) |
		commandEffectBit(CommandExternalExec) |
		commandEffectBit(CommandNetworkEgress)
}

// Allows requires every selected effect, not any matching class.
func (allowed CommandEffects) Allows(required CommandEffects) bool {
	return required.valid() && required&^allowed == 0
}

// Classes returns a detached canonical projection for prompts and rejections.
func (effects CommandEffects) Classes() []CommandEffectClass {
	var classes []CommandEffectClass
	for _, class := range []CommandEffectClass{CommandReadOnly, CommandMutation, CommandExternalExec, CommandNetworkEgress} {
		if effects&commandEffectBit(class) != 0 {
			classes = append(classes, class)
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

// Tokens returns the set's tokens in declaration order.
func (effects CommandEffects) Tokens() []CommandToken {
	var tokens []CommandToken
	for _, token := range commandTokens {
		if effects&commandTokenBit(token) != 0 {
			tokens = append(tokens, token)
		}
	}
	return tokens
}

// Names returns the set's classes, then its tokens, by name.
func (effects CommandEffects) Names() []string {
	names := []string{}
	for _, class := range effects.Classes() {
		names = append(names, string(class))
	}
	for _, token := range effects.Tokens() {
		names = append(names, string(token))
	}
	return names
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
		case "write", "managed-jar-write":
			effects |= commandEffectBit(CommandMutation)
		case "external-exec":
			effects |= commandEffectBit(CommandExternalExec)
		case "egress":
			effects |= commandEffectBit(CommandNetworkEgress)
		case "bound-child-effect-set":
			if child == nil || !child.valid() {
				return 0, fmt.Errorf("bound child effect set required")
			}
			effects |= *child
		default:
			token := commandTokenBit(CommandToken(requirement))
			if token == 0 {
				return 0, fmt.Errorf("unknown catalog effect requirement %q", requirement)
			}
			effects |= token
		}
	}
	return (effects | readOnlyCommandEffect).withoutImpliedRead(), nil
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
