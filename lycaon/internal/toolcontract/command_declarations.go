package toolcontract

import (
	"fmt"
	"slices"
	"strings"
)

// The command language catalog (config/packs/painted-wolf/platform/tools/
// command-language-v1/*.json) is the one source for every property declared
// here. Go consumers read these fields; none keeps a list of command names.

// ModeCondition is one conjunction of bound-argv facts. A mode's When holds
// when any of its conditions holds; an empty condition always holds.
type ModeCondition struct {
	AnyOption            []string `json:"any_option,omitempty"`
	NoOption             []string `json:"no_option,omitempty"`
	MinOperands          int      `json:"min_operands,omitempty"`
	MaxOperands          *int     `json:"max_operands,omitempty"`
	FirstOperand         []string `json:"first_operand,omitempty"`
	NonAssignmentOperand bool     `json:"non_assignment_operand,omitempty"`
	// NoOperandWith holds when no operand contains the text.
	NoOperandWith     string `json:"no_operand_with,omitempty"`
	Pathspec          bool   `json:"pathspec,omitempty"`
	ReadOnlyAuthority bool   `json:"read_only_authority,omitempty"`
}

// ModeFacts are the facts a bound invocation offers mode conditions.
// Operands precede any pathspec; Pathspec reports operands after "--".
type ModeFacts struct {
	Option            func(key string) bool
	Operands          []string
	Pathspec          bool
	ReadOnlyAuthority bool
}

// Holds reports whether every fact the condition names is present.
func (c ModeCondition) Holds(f ModeFacts) bool {
	has := func(key string) bool { return f.Option != nil && f.Option(key) }
	if len(c.AnyOption) > 0 && !slices.ContainsFunc(c.AnyOption, has) {
		return false
	}
	if slices.ContainsFunc(c.NoOption, has) {
		return false
	}
	if len(f.Operands) < c.MinOperands || (c.MaxOperands != nil && len(f.Operands) > *c.MaxOperands) {
		return false
	}
	if len(c.FirstOperand) > 0 && (len(f.Operands) == 0 || !slices.Contains(c.FirstOperand, f.Operands[0])) {
		return false
	}
	if c.NonAssignmentOperand && !slices.ContainsFunc(f.Operands, func(op string) bool { return strings.IndexByte(op, '=') <= 0 }) {
		return false
	}
	if c.NoOperandWith != "" && slices.ContainsFunc(f.Operands, func(op string) bool { return strings.Contains(op, c.NoOperandWith) }) {
		return false
	}
	if c.Pathspec && !f.Pathspec {
		return false
	}
	return !c.ReadOnlyAuthority || f.ReadOnlyAuthority
}

func conditionsHold(when []ModeCondition, f ModeFacts) bool {
	return slices.ContainsFunc(when, func(c ModeCondition) bool { return c.Holds(f) })
}

// Host mode selectors are grammars the host parses itself; the catalog
// names which one a command uses.
const (
	ModeSelectorSedScript     = "sed-script"
	ModeSelectorCurlTransfer  = "curl-transfer"
	ModeSelectorFzfInvocation = "fzf-invocation"
	ModeSelectorWait          = "wait-condition"
)

// EffectAlternative declares the read-only form offered when a mutating mode
// cannot run: options dropped from or added to the stage argv, or a
// replacement command over the bound operands or the single target path.
type EffectAlternative struct {
	NextAction          string   `json:"next_action"`
	DropOptions         []string `json:"drop_options,omitempty"`
	AddOption           string   `json:"add_option,omitempty"`
	Command             []string `json:"command,omitempty"`
	Operands            string   `json:"operands,omitempty"`
	RequiresPathTargets bool     `json:"requires_path_targets,omitempty"`
}

// Alternative operand sources for a replacement command.
const (
	AlternativeOperandsBound      = "bound"
	AlternativeOperandsTargetPath = "target_path"
)

// OperationMode is an owner's finer selection within one effect mode, with
// the facts its path review and worktree capture read.
type OperationMode struct {
	Mode           string          `json:"mode"`
	When           []ModeCondition `json:"when,omitempty"`
	ReadOnly       bool            `json:"read_only,omitempty"`
	ReadsWorktree  *bool           `json:"reads_worktree,omitempty"`
	WritesOperand  *int            `json:"writes_operand,omitempty"`
	WritesPathspec bool            `json:"writes_pathspec,omitempty"`
}

// ChildCommand declares where a dispatching utility's child command line is.
type ChildCommand struct {
	Source string `json:"source"`
	Option string `json:"option,omitempty"`
}

// Child command sources.
const (
	ChildFromOperands           = "operands"
	ChildAfterAssignments       = "after_assignments"
	ChildFromSubcommand         = "subcommand"
	ChildFromOptionValues       = "option_values"
	PathFrameReviewed           = "reviewed"
	PathFrameDirect             = "direct"
	OptionGrammarLeadingFlags   = "leading-flags"
	OptionGrammarOperandsOnly   = "operands-only"
	OptionGrammarFlagClusters   = "flag-clusters"
	OptionGrammarInterpreter    = "interpreter"
	OptionGrammarDashTerminated = "dash-terminated"
	OptionGrammarFzf            = "fzf"
)

// ValueRole declares how the host treats an option value of a role.
type ValueRole struct {
	Credential bool `json:"credential,omitempty"`
	SecretSink bool `json:"secret_sink,omitempty"`
	Subject    bool `json:"subject,omitempty"`
	// InPlaceBackup marks an option that edits its files in place and names
	// the suffix of their backups.
	InPlaceBackup bool `json:"in_place_backup,omitempty"`
}

// SelectMode returns the effect mode declared conditions select. A command
// with one mode selects it; a command with a host selector selects nothing
// here, and its owner applies that selector.
func (c CommandSpecification) SelectMode(f ModeFacts) (string, bool) {
	switch {
	case len(c.Effects) == 1:
		return c.Effects[0].Mode, true
	case len(c.Effects) == 0 || c.ModeSelector != "":
		return "", false
	}
	fallback := ""
	for _, effect := range c.Effects {
		if len(effect.When) == 0 {
			fallback = effect.Mode
			continue
		}
		if conditionsHold(effect.When, f) {
			return effect.Mode, true
		}
	}
	return fallback, fallback != ""
}

// SelectOperationMode returns the declared operation mode the facts select.
func (c CommandSpecification) SelectOperationMode(f ModeFacts) (OperationMode, bool) {
	var fallback *OperationMode
	for i, mode := range c.OperationModes {
		if len(mode.When) == 0 {
			fallback = &c.OperationModes[i]
			continue
		}
		if conditionsHold(mode.When, f) {
			return mode, true
		}
	}
	if fallback == nil {
		return OperationMode{}, false
	}
	return *fallback, true
}

// Effect returns the declared effect mode named mode.
func (c CommandSpecification) Effect(mode string) (EffectRequirement, bool) {
	for _, effect := range c.Effects {
		if effect.Mode == mode && mode != "" {
			return effect, true
		}
	}
	return EffectRequirement{}, false
}

// Mutates reports whether the mode's compiled requirements include mutation.
// A mode whose effects depend on a bound child mutates only through it.
func (r EffectRequirement) Mutates() bool {
	readOnly := commandEffectBit(CommandReadOnly)
	effects, err := r.CommandEffects(&readOnly)
	return err == nil && effects&commandEffectBit(CommandMutation) != 0
}

// Egress reports whether the mode's compiled requirements include network
// egress.
func (r EffectRequirement) Egress() bool {
	readOnly := commandEffectBit(CommandReadOnly)
	effects, err := r.CommandEffects(&readOnly)
	return err == nil && effects&commandEffectBit(CommandNetworkEgress) != 0
}

// ReadsOnly reports whether the mode's compiled requirements are read alone:
// no mutation, process or egress.
func (r EffectRequirement) ReadsOnly() bool {
	effects, err := r.CommandEffects(nil)
	return err == nil && effects == commandEffectBit(CommandReadOnly)
}

// ReadsOnly reports whether every declared effect mode of the command only
// reads, so each of its forms does.
func (c CommandSpecification) ReadsOnly() bool {
	return len(c.Effects) > 0 && !slices.ContainsFunc(c.Effects, func(e EffectRequirement) bool { return !e.ReadsOnly() })
}

// SelectsReadOnlyForm reports whether the facts select a form that only
// reads: an effect mode that reads alone or an operation mode declared
// read-only.
func (c CommandSpecification) SelectsReadOnlyForm(f ModeFacts) bool {
	if mode, ok := c.SelectMode(f); ok {
		if effect, declared := c.Effect(mode); declared && effect.ReadsOnly() {
			return true
		}
	}
	operation, ok := c.SelectOperationMode(f)
	return ok && operation.ReadOnly
}

// DispatchesChild reports whether the mode's effects are its child's.
func (r EffectRequirement) DispatchesChild() bool {
	return slices.Contains(r.Requires, "bound-child-effect-set")
}

// ProgramSelector returns the declared program selector command, if any, and
// refuses a catalog that declares more than one.
func (c LanguageCatalog) ProgramSelector() (CommandSpecification, bool, error) {
	return c.soleCommand("program_selector", func(spec CommandSpecification) bool { return spec.ProgramSelector })
}

// SessionDatabaseCommand returns the command declared to operate on session
// databases, if any, and refuses a catalog that declares more than one.
func (c LanguageCatalog) SessionDatabaseCommand() (CommandSpecification, bool, error) {
	return c.soleCommand("session_databases", func(spec CommandSpecification) bool { return spec.SessionDatabases })
}

func (c LanguageCatalog) soleCommand(property string, declares func(CommandSpecification) bool) (CommandSpecification, bool, error) {
	var sole CommandSpecification
	found := false
	for _, spec := range c.Commands {
		if !declares(spec) {
			continue
		}
		if found {
			return CommandSpecification{}, false, fmt.Errorf("commands %q and %q both declare %s; want at most one", sole.Name, spec.Name, property)
		}
		sole, found = spec, true
	}
	return sole, found, nil
}

// WritingOption reports whether the bound option key's value is a write target.
func (c CommandSpecification) WritingOption(key string) bool {
	return slices.ContainsFunc(c.Forms, func(f OptionForm) bool { return f.Writes && slices.Contains(f.Spellings, key) })
}

// GlobalOptionWords counts the leading argv words the form's global options
// take: a spelling and its value, or a value attached to a short spelling.
func (c CommandSpecification) GlobalOptionWords(argv []string) int {
	globals := c.GlobalOptionForms()
	n := 0
	for n < len(argv) {
		consumed := 0
		for _, form := range globals {
			for _, spelling := range form.Spellings {
				switch {
				case argv[n] == spelling && form.Arity > 0:
					consumed = 2
				case argv[n] == spelling || (form.Arity > 0 && len(spelling) == 2 && strings.HasPrefix(argv[n], spelling)):
					consumed = 1
				}
			}
		}
		if consumed == 0 {
			return n
		}
		n += consumed
	}
	return n
}

// GlobalOptionForms returns the forms that precede a subcommand.
func (c CommandSpecification) GlobalOptionForms() []OptionForm {
	var out []OptionForm
	for _, form := range c.Forms {
		if form.Scope == "global" {
			out = append(out, form)
		}
	}
	return out
}

// validateDeclarations refuses a catalog whose declared properties cannot be
// applied: a multi-mode command needs either a host selector or exactly one
// unconditional mode, and every enumerated property takes a declared value.
func (c CommandSpecification) validateDeclarations() error {
	keys := map[string]bool{}
	for _, form := range c.Forms {
		keys[form.Spellings[0]] = true
	}
	if len(c.Effects) > 1 {
		switch c.ModeSelector {
		case "":
			defaults := 0
			for _, effect := range c.Effects {
				if len(effect.When) == 0 {
					defaults++
				}
			}
			if defaults != 1 {
				return fmt.Errorf("command %q declares %d unconditional modes among %d; want exactly one", c.Name, defaults, len(c.Effects))
			}
		case ModeSelectorSedScript, ModeSelectorCurlTransfer, ModeSelectorFzfInvocation, ModeSelectorWait:
		default:
			return fmt.Errorf("command %q declares unknown mode selector %q", c.Name, c.ModeSelector)
		}
	} else if c.ModeSelector != "" || (len(c.Effects) == 1 && len(c.Effects[0].When) > 0) {
		return fmt.Errorf("command %q declares mode selection with a single mode", c.Name)
	}
	if c.UnresolvedMode != "" {
		if _, ok := c.Effect(c.UnresolvedMode); !ok || c.ModeSelector == "" {
			return fmt.Errorf("command %q unresolved mode %q is not an effect mode its host selector may leave open", c.Name, c.UnresolvedMode)
		}
	}
	var whens [][]ModeCondition
	for _, effect := range c.Effects {
		whens = append(whens, effect.When)
	}
	for _, mode := range c.OperationModes {
		whens = append(whens, mode.When)
	}
	for _, when := range whens {
		for _, condition := range when {
			for _, key := range slices.Concat(condition.AnyOption, condition.NoOption) {
				if !keys[key] {
					return fmt.Errorf("command %q mode condition names %q, which is no form's key", c.Name, key)
				}
			}
		}
	}
	if len(c.OperationModes) > 0 {
		defaults := 0
		for _, mode := range c.OperationModes {
			if len(mode.When) == 0 {
				defaults++
			}
			if mode.WritesOperand != nil && *mode.WritesOperand < 0 {
				return fmt.Errorf("command %q operation mode %q declares negative writes_operand %d", c.Name, mode.Mode, *mode.WritesOperand)
			}
		}
		if defaults != 1 {
			return fmt.Errorf("command %q declares %d unconditional operation modes; want exactly one", c.Name, defaults)
		}
	}
	for _, effect := range c.Effects {
		if alt := effect.Alternative; alt != nil {
			if alt.NextAction == "" || !effect.Mutates() {
				return fmt.Errorf("command %q mode %q declares an alternative without a next action or a mutation to avoid", c.Name, effect.Mode)
			}
			if (len(alt.Command) > 0) != (alt.Operands == AlternativeOperandsBound || alt.Operands == AlternativeOperandsTargetPath) {
				return fmt.Errorf("command %q mode %q declares a replacement command without its operands", c.Name, effect.Mode)
			}
			for _, key := range alt.DropOptions {
				if !keys[key] {
					return fmt.Errorf("command %q alternative drops %q, which is no form's key", c.Name, key)
				}
			}
			if alt.AddOption != "" && !slices.ContainsFunc(c.Forms, func(f OptionForm) bool { return slices.Contains(f.Spellings, alt.AddOption) }) {
				return fmt.Errorf("command %q alternative adds undeclared option %q", c.Name, alt.AddOption)
			}
		}
	}
	if child := c.Child; child != nil {
		switch child.Source {
		case ChildFromOperands, ChildAfterAssignments, ChildFromSubcommand:
		case ChildFromOptionValues:
			if !keys[child.Option] {
				return fmt.Errorf("command %q child option %q is no form's key", c.Name, child.Option)
			}
		default:
			return fmt.Errorf("command %q declares unknown child source %q", c.Name, child.Source)
		}
	}
	if c.ProgramSelector {
		for _, effect := range c.Effects {
			effects, err := effect.CommandEffects(nil)
			if err != nil || effects&commandEffectBit(CommandExternalExec) == 0 {
				return fmt.Errorf("program selector %q mode %q does not require external-exec", c.Name, effect.Mode)
			}
		}
	}
	if !slices.Contains([]string{"", PathFrameReviewed, PathFrameDirect}, c.PathFrame) ||
		!slices.Contains([]string{"", OptionGrammarLeadingFlags, OptionGrammarOperandsOnly, OptionGrammarFlagClusters, OptionGrammarInterpreter, OptionGrammarDashTerminated, OptionGrammarFzf}, c.OptionGrammar) {
		return fmt.Errorf("command %q declares an unknown path frame or option grammar", c.Name)
	}
	if err := c.Expressions.validate(keys); err != nil {
		return fmt.Errorf("command %q: %w", c.Name, err)
	}
	for _, group := range c.CapabilityGroups {
		if !slices.Contains([]string{CapabilityGitRead, CapabilityGitCommit, CapabilityGitBisect, CapabilityFileSearch, CapabilityProjectTags}, group) {
			return fmt.Errorf("command %q declares unknown capability group %q", c.Name, group)
		}
	}
	return nil
}

// Capability groups whose every command form must be reachable for the
// capability to be offered.
const (
	CapabilityGitRead     = "git-read"
	CapabilityGitCommit   = "git-commit"
	CapabilityGitBisect   = "git-bisect"
	CapabilityFileSearch  = "file-search"
	CapabilityProjectTags = "project-tags"
)

// CapabilityGroupCommands returns the commands the catalog declares in group,
// in catalog order.
func CapabilityGroupCommands(group string) []string {
	catalog, err := operationLanguage()
	if err != nil {
		return nil
	}
	var names []string
	for _, spec := range catalog.Commands {
		if slices.Contains(spec.CapabilityGroups, group) {
			names = append(names, spec.Name)
		}
	}
	return names
}

// ValidateDeclarations checks every command's declared properties, that at
// most one command is the program selector and at most one operates on session
// databases, that every
// subcommand is one of its installed program, and that each declared value role
// is one some option form takes.
func (c LanguageCatalog) ValidateDeclarations() error {
	used := map[string]bool{}
	names := map[string]bool{}
	programs := map[string]*InstalledProgram{}
	for _, spec := range c.Commands {
		names[spec.Name] = true
		programs[spec.Name] = spec.InstalledProgram
	}
	for name := range names {
		words := strings.Fields(name)
		if len(words) < 2 {
			continue
		}
		if program := programs[words[0]]; program == nil || !slices.Contains(program.Subcommands, words[1]) {
			return fmt.Errorf("command %q is no declared subcommand of the installed %s", name, words[0])
		}
	}
	if _, _, err := c.ProgramSelector(); err != nil {
		return err
	}
	if _, _, err := c.SessionDatabaseCommand(); err != nil {
		return err
	}
	for _, spec := range c.Commands {
		for _, effect := range spec.Effects {
			if alt := effect.Alternative; alt != nil && len(alt.Command) > 0 && !names[alt.Command[0]] {
				return fmt.Errorf("command %q alternative runs uncatalogued %q", spec.Name, alt.Command[0])
			}
		}
		if err := spec.validateDeclarations(); err != nil {
			return err
		}
		for i, entry := range spec.Activity {
			if err := entry.Validate(); err != nil {
				return fmt.Errorf("command %q activity[%d]: %w", spec.Name, i, err)
			}
		}
		for _, form := range spec.Forms {
			used[form.ValueRole] = true
		}
	}
	accounts := map[string]bool{}
	for _, limit := range c.Language.Limits {
		switch limit.MemoryAccount {
		case "":
			continue
		case MemoryAccountWorking, MemoryAccountState, MemoryAccountSessionState, MemoryAccountSessionSpill:
		default:
			return fmt.Errorf("limit %q declares unknown memory account %q", limit.ID, limit.MemoryAccount)
		}
		if accounts[limit.MemoryAccount] {
			return fmt.Errorf("memory account %q is declared by more than one limit", limit.MemoryAccount)
		}
		accounts[limit.MemoryAccount] = true
	}
	for role := range c.Language.ValueRoles {
		if !used[role] {
			return fmt.Errorf("value role %q is declared but no option form takes it", role)
		}
	}
	return nil
}

// ExternalLaunchForm returns the declared program selector command, or ""
// when the catalog declares none or cannot be read.
func ExternalLaunchForm() string {
	lang, err := loadCommandReachTables()
	if err != nil {
		return ""
	}
	return lang.ProgramSelector()
}

// ExternalLaunchEffects are the effects of starting an installed program, as
// the catalog declares them for the external launch form.
func ExternalLaunchEffects() (CommandEffects, error) {
	catalog, err := ReadOnlyLanguageV1()
	if err != nil {
		return 0, err
	}
	spec, found, err := catalog.ProgramSelector()
	if err != nil {
		return 0, err
	}
	if !found || len(spec.Effects) == 0 {
		return 0, fmt.Errorf("the command catalog declares no form that starts installed programs")
	}
	return spec.Effects[0].CommandEffects(nil)
}

// IsExternalLaunchForm reports whether name is the external launch form.
func IsExternalLaunchForm(name string) bool {
	form := ExternalLaunchForm()
	return form != "" && name == form
}

// SessionDatabaseCommand returns the command declared to operate on session
// databases, or "" when the catalog declares none or cannot be read.
func SessionDatabaseCommand() string {
	lang, err := loadCommandReachTables()
	if err != nil {
		return ""
	}
	return lang.SessionDatabaseCommand()
}

// IsSessionDatabaseCommand reports whether name is that command.
func IsSessionDatabaseCommand(name string) bool {
	command := SessionDatabaseCommand()
	return command != "" && name == command
}

// CommandValueRole returns the declared treatment of an option value role.
func CommandValueRole(role string) ValueRole {
	language, err := ReadOnlyLanguageV1()
	if err != nil {
		return ValueRole{}
	}
	return language.Language.ValueRoles[role]
}

// Evaluator constructs the program records as executions of their own. A
// construct's execution runs as the operation ProgramConstructOperation names.
const (
	ConstructPipeline   = "|"
	ConstructBackground = "&"
)

const programConstructPrefix = "program "

// ProgramConstructOperation is the operation identity of a construct's execution.
func ProgramConstructOperation(construct string) string {
	return programConstructPrefix + construct
}

// IsProgramConstructOperation reports whether operation is a construct's execution.
func IsProgramConstructOperation(operation string) bool {
	return strings.HasPrefix(operation, programConstructPrefix)
}
