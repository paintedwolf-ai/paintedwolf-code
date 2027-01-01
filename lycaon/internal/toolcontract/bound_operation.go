package toolcontract

import (
	"fmt"
	"slices"
)

// BoundOperation is immutable effect metadata for one reached native child.
// It grants no capability, review, revision base or authority to descendants.
type BoundOperation struct {
	definition  OperationDefinition
	invocation  OperationInvocation
	command     string
	mode        string
	effects     CommandEffects
	publication PublicationKind
	namesOnly   bool
}

func BindOperation(definition OperationDefinition, invocation OperationInvocation, command, mode string, child *CommandEffects) (BoundOperation, error) {
	facts, err := programChildFacts(definition, invocation)
	if err != nil {
		return BoundOperation{}, err
	}
	for _, spec := range facts.Commands {
		if spec.Name != command {
			continue
		}
		for _, requirement := range spec.Effects {
			if requirement.Mode == mode {
				effects, err := requirement.CommandEffects(child)
				if err != nil {
					return BoundOperation{}, err
				}
				effects, err = composeChildEffects(effects, child)
				if err != nil {
					return BoundOperation{}, err
				}
				return BoundOperation{definition: definition, invocation: invocation, command: command, mode: mode, effects: effects, namesOnly: requirement.NamesOnly() && !requirement.DispatchesChild()}, nil
			}
		}
	}
	return BoundOperation{}, fmt.Errorf("native binding requires exact declared command and effect mode")
}

// HelpEffectMode is the effect mode the host records for a command's catalog
// help. No command declares it.
const HelpEffectMode = "help"

// BindHelp binds a request for command's catalog help. Printing help reaches
// none of the command's declared modes, so it is read-only for every command;
// child carries the effects of the stage's own redirections.
func BindHelp(definition OperationDefinition, invocation OperationInvocation, command string, child *CommandEffects) (BoundOperation, error) {
	bound, err := BindRefusedStage(definition, invocation, command)
	if err != nil {
		return BoundOperation{}, err
	}
	bound.mode = HelpEffectMode
	bound.effects, err = composeChildEffects(commandEffectBit(CommandReadOnly), child)
	if err != nil {
		return BoundOperation{}, err
	}
	return bound, nil
}

// composeChildEffects adds a child's effects to its stage's own. Read-only
// holds only while neither has another effect.
func composeChildEffects(effects CommandEffects, child *CommandEffects) (CommandEffects, error) {
	if child == nil {
		return effects, nil
	}
	if !child.valid() {
		return 0, fmt.Errorf("valid composed effect set required")
	}
	return (effects | *child).withoutImpliedRead(), nil
}

// BindRefusedStage attributes a reached stage the host refused before its
// owner selected one of the command's effect modes. It names no mode and
// carries no effects, so the refusal is located without classing the stage.
func BindRefusedStage(definition OperationDefinition, invocation OperationInvocation, command string) (BoundOperation, error) {
	facts, err := programChildFacts(definition, invocation)
	if err != nil {
		return BoundOperation{}, err
	}
	for _, spec := range facts.Commands {
		if spec.Name == command {
			return BoundOperation{definition: definition, invocation: invocation, command: command}, nil
		}
	}
	return BoundOperation{}, fmt.Errorf("native binding requires exact declared command")
}

func programChildFacts(definition OperationDefinition, invocation OperationInvocation) (OperationFacts, error) {
	if err := definition.ValidateNativeCommands(); err != nil {
		return OperationFacts{}, err
	}
	if err := invocation.Validate(); err != nil {
		return OperationFacts{}, err
	}
	facts := definition.ReadOnlyFacts()
	if invocation.Kind != ProgramChildInvocation || invocation.CatalogDigest != facts.CatalogDigest {
		return OperationFacts{}, fmt.Errorf("native binding requires matching program child catalog")
	}
	return facts, nil
}

func (b BoundOperation) Definition() OperationDefinition { return b.definition }
func (b BoundOperation) Invocation() OperationInvocation { return b.invocation }
func (b BoundOperation) Command() string                 { return b.command }
func (b BoundOperation) Mode() string                    { return b.mode }
func (b BoundOperation) Effects() CommandEffects         { return b.effects }

// ReviewsEachFile reports an operation that asks about each file it changes
// before it changes the first.
func (b BoundOperation) ReviewsEachFile() bool {
	for _, spec := range b.definition.ReadOnlyFacts().Commands {
		if spec.Name == b.command {
			return slices.ContainsFunc(spec.Effects, func(effect EffectRequirement) bool { return effect.Mode == b.mode && effect.ReviewsEachFile })
		}
	}
	return false
}

// OnlyReads reports an operation that changes nothing, starts no program outside
// the host and sends nothing.
func (b BoundOperation) OnlyReads() bool { return b.ReadUse().OnlyReads }

// ReadUse is what the operation does with a file it reads.
func (b BoundOperation) ReadUse() ReadUse { return ReadUseOf(b.effects) }

// ReadUse is what the reader of a file declares about itself. The zero value
// keeps the content in the program and may change files.
type ReadUse struct {
	OnlyReads bool
	MaySend   bool
}

// ReadUseOf derives a command's use from its declared effects.
func ReadUseOf(effects CommandEffects) ReadUse {
	return ReadUse{
		OnlyReads: effects == commandEffectBit(CommandReadOnly),
		MaySend:   effects&commandEffectBit(CommandNetworkEgress) != 0,
	}
}

// NamesOnly reports whether the operation shows files without their content.
func (b BoundOperation) NamesOnly() bool { return b.namesOnly }

// WithChildren is the operation once it is known whether a child it runs may
// read what a file holds.
func (b BoundOperation) WithChildren(readContent bool) BoundOperation {
	b.namesOnly = false
	for _, spec := range b.definition.ReadOnlyFacts().Commands {
		if spec.Name == b.command && !readContent {
			requirement, _ := spec.Effect(b.mode)
			b.namesOnly = requirement.NamesOnly()
		}
	}
	return b
}

// PublicationKind identifies host preparation and syntax redirects independently
// of lexical utility commands. These are reached write-owner bindings.
type PublicationKind uint8

const (
	NoPublication PublicationKind = iota
	RedirectPublication
	AcceptedDocumentPublication
)

func BindPublication(definition OperationDefinition, invocation OperationInvocation, kind PublicationKind, operator string) (BoundOperation, error) {
	if err := definition.ValidateNativeCommands(); err != nil {
		return BoundOperation{}, err
	}
	if err := invocation.Validate(); err != nil {
		return BoundOperation{}, err
	}
	if invocation.Kind != ProgramChildInvocation || invocation.CatalogDigest != definition.Facts().CatalogDigest {
		return BoundOperation{}, fmt.Errorf("publication requires a matching write owner")
	}
	mutation, _ := NewCommandEffects(CommandMutation)
	writes := false
	for _, command := range definition.Facts().Commands {
		for _, requirement := range command.Effects {
			effects, err := requirement.CommandEffects(nil)
			writes = writes || err == nil && effects.Allows(mutation)
		}
	}
	if !writes {
		return BoundOperation{}, fmt.Errorf("publication requires a declared mutation owner")
	}
	command := definition.Facts().Identity
	switch kind {
	case RedirectPublication:
		if !OutputRedirectOperator(operator) {
			return BoundOperation{}, fmt.Errorf("output redirect operator required")
		}
		command = operator
	case AcceptedDocumentPublication:
		if operator != "" {
			return BoundOperation{}, fmt.Errorf("document publication has no redirect operator")
		}
	default:
		return BoundOperation{}, fmt.Errorf("publication kind required")
	}
	effects, _ := NewCommandEffects(CommandMutation)
	return BoundOperation{definition: definition, invocation: invocation, command: command, mode: PublicationEffectMode, effects: effects, publication: kind}, nil
}

// PublicationEffectMode is the effect mode the host records for a bound
// publication; no catalog form declares it.
const PublicationEffectMode = "publication"

func (b BoundOperation) Publication() PublicationKind { return b.publication }

// OutputRedirectOperator reports whether operator publishes to a file. A
// redirect binding records the operator as its command.
func OutputRedirectOperator(operator string) bool {
	switch operator {
	case ">", ">>", "&>", "&>>":
		return true
	}
	return false
}
