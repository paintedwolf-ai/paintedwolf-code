package toolcontract

import "fmt"

// BoundOperation is immutable effect metadata for one reached native child.
// It grants no capability, review, revision base or authority to descendants.
type BoundOperation struct {
	definition  OperationDefinition
	invocation  OperationInvocation
	command     string
	mode        string
	effects     CommandEffects
	publication PublicationKind
	writesFiles bool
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
				return BoundOperation{definition: definition, invocation: invocation, command: command, mode: mode, effects: effects, writesFiles: requirement.writesFiles()}, nil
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
	if *child == 0 || *child & ^CommandEffects(15) != 0 {
		return 0, fmt.Errorf("valid composed effect set required")
	}
	effects |= *child
	if effects & ^commandEffectBit(CommandReadOnly) != 0 {
		effects &^= commandEffectBit(CommandReadOnly)
	}
	return effects, nil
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

// WritesFiles reports whether the operation itself changes files. A mutation of
// a process or of a host store is none, and a stage's children and redirections
// are bound on their own.
func (b BoundOperation) WritesFiles() bool { return b.writesFiles }

// InPlaceOfWriter marks an installed program that runs where a native form
// that changes files would.
func (b BoundOperation) InPlaceOfWriter() BoundOperation {
	b.writesFiles = true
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
	return BoundOperation{definition: definition, invocation: invocation, command: command, mode: PublicationEffectMode, effects: effects, publication: kind, writesFiles: true}, nil
}

// PublicationEffectMode is the effect mode the host records for a bound
// publication; no catalog form declares it.
const PublicationEffectMode = "publication"

func (b BoundOperation) Publication() PublicationKind { return b.publication }

// ReachedEffect is a narrow typed project-rule input for a reached host effect
// (such as a direct or embedded Portable Python workspace write) that preserves
// the actual initiating tool, target path, and mutation semantics without
// inventing a second command contract or implying accepted publication.
type ReachedEffect struct {
	InitiatingTool string
	TargetPath     string
	Effects        CommandEffects
}

// OutputRedirectOperator reports whether operator publishes to a file. A
// redirect binding records the operator as its command.
func OutputRedirectOperator(operator string) bool {
	switch operator {
	case ">", ">>", "&>", "&>>":
		return true
	}
	return false
}
