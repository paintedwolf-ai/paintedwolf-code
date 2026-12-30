package toolcontract

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// Reach marks represent command effect axes and profile operation exclusions in
// a reader's held set. ReachCommandMarks lists the effect-axis marks.
const (
	ReachCommandMutation             = "command_mutation"
	ReachCommandExternalExec         = "command_external_exec"
	ReachCommandExternalExecSelector = "command_external_exec_selector"
	ReachCommandNetworkEgress        = "command_network_egress"
	ReachCommandDeniedPrefix         = "command_denied:"
	ReachCommandTokenPrefix          = "command_token:"
)

// ReachCommandMarks returns every synthetic command effect-axis and token mark.
func ReachCommandMarks() []string {
	marks := []string{ReachCommandMutation, ReachCommandExternalExec, ReachCommandExternalExecSelector, ReachCommandNetworkEgress}
	for _, token := range commandTokens {
		marks = append(marks, ReachCommandTokenPrefix+string(token))
	}
	return marks
}

// IsReachMark reports whether a held name is a synthetic mark, not a tool.
func IsReachMark(name string) bool {
	return strings.HasPrefix(name, ReachCommandDeniedPrefix) || slices.Contains(ReachCommandMarks(), name)
}

// ReachMarks returns the synthetic reach marks for a reader's command effects.
func ReachMarks(holdsCommand bool, effects CommandEffects) map[string]bool {
	out := make(map[string]bool)
	if !holdsCommand {
		return out
	}
	if effects.Allows(commandEffectBit(CommandMutation)) {
		out[ReachCommandMutation] = true
	}
	if effects.Allows(commandEffectBit(CommandExternalExec)) {
		out[ReachCommandExternalExec] = true
		out[ReachCommandExternalExecSelector] = true
	}
	if effects.Allows(commandEffectBit(CommandNetworkEgress)) {
		out[ReachCommandNetworkEgress] = true
	}
	for _, token := range effects.Tokens() {
		out[ReachCommandTokenPrefix+string(token)] = true
	}
	return out
}

// DeniedCommandMarks returns synthetic exclusion marks for native command forms
// that held and effects would otherwise admit when isDenied excludes their policy identity.
func DeniedCommandMarks(held map[string]bool, effects CommandEffects, isDenied func(string) bool) map[string]bool {
	out := make(map[string]bool)
	if !held["command"] || isDenied == nil {
		return out
	}
	lang, err := loadCommandReachTables()
	if err != nil {
		return out
	}
	for name, spec := range lang.specs {
		if tool := lang.formTool[name]; tool != "" && !held[tool] {
			continue
		}
		if !specAllowsEffects(spec, effects) {
			continue
		}
		for _, candidate := range lang.identities[name] {
			if isDenied(candidate) {
				out[ReachCommandDeniedPrefix+candidate] = true
			}
		}
	}
	return out
}

// namedForm matches backticked hyphenated command forms, which plain identifier
// scanners cannot see because their character class omits hyphens.
var namedForm = regexp.MustCompile("`([a-z][a-z0-9_]*-[a-z0-9_-]*)(?:`|[ \t]*\\(|[ \t]+--)")

// CommandReach is the command language reach tables built from one catalog.
type CommandReach struct {
	commands       map[string]bool
	specs          map[string]CommandSpecification
	identities     map[string][]string
	formTool       map[string]string
	forms          map[string]bool
	retired        map[string][]string
	aliasForm      map[string]string
	commandAliases map[string][]string
	externalForm   string
	databaseForm   string
	portablePython []string
}

// CommandReachCatalogError refuses command reach over a catalog that cannot
// be read or gives a sole-command role to more than one command.
type CommandReachCatalogError struct{ Err error }

func (e *CommandReachCatalogError) Error() string { return "command reach catalog: " + e.Err.Error() }

func (e *CommandReachCatalogError) Unwrap() error { return e.Err }

var loadCommandReachTables = sync.OnceValues(func() (*CommandReach, error) {
	language, err := ReadOnlyLanguageV1()
	if err != nil {
		return nil, &CommandReachCatalogError{Err: err}
	}
	return BuildCommandReach(language)
})

// ValidateCommandReach returns the typed refusal of the shipped catalog's
// command reach tables, or nil when they load.
func ValidateCommandReach() error {
	_, err := loadCommandReachTables()
	return err
}

// BuildCommandReach builds reach tables over language with the shipped policy
// identities.
func BuildCommandReach(language LanguageCatalog) (*CommandReach, error) {
	identities, err := policyIdentitiesByCommand()
	if err != nil {
		return nil, &CommandReachCatalogError{Err: err}
	}
	return newCommandReach(language, identities)
}

// ProgramSelector returns the declared program selector command, or "".
func (t *CommandReach) ProgramSelector() string { return t.externalForm }

// SessionDatabaseCommand returns the command declared to operate on session
// databases, or "".
func (t *CommandReach) SessionDatabaseCommand() string { return t.databaseForm }

func newCommandReach(language LanguageCatalog, identities map[string][]string) (*CommandReach, error) {
	selector, _, err := language.ProgramSelector()
	if err != nil {
		return nil, &CommandReachCatalogError{Err: err}
	}
	databases, _, err := language.SessionDatabaseCommand()
	if err != nil {
		return nil, &CommandReachCatalogError{Err: err}
	}
	out := &CommandReach{
		commands:       map[string]bool{},
		specs:          map[string]CommandSpecification{},
		identities:     map[string][]string{},
		formTool:       map[string]string{},
		forms:          map[string]bool{},
		retired:        map[string][]string{},
		aliasForm:      map[string]string{},
		commandAliases: map[string][]string{},
		externalForm:   selector.Name,
		databaseForm:   databases.Name,
	}
	for _, spec := range language.Commands {
		out.commands[spec.Name] = true
		out.specs[spec.Name] = spec
		if spec.Family == PortablePythonFamily {
			out.portablePython = append(out.portablePython, spec.Name)
		}
		if ids, ok := identities[spec.Name]; ok {
			out.identities[spec.Name] = ids
		} else {
			out.identities[spec.Name] = []string{spec.Name}
		}
		if len(spec.Aliases) > 0 {
			out.commandAliases[spec.Name] = spec.Aliases
			for _, alias := range spec.Aliases {
				out.aliasForm[alias] = spec.Name
			}
		}
	}
	for _, disposition := range language.Tools {
		switch disposition.Disposition {
		case DispositionToolAndCommandForm:
			for _, form := range disposition.CommandForms {
				out.formTool[form] = disposition.Tool
				out.admitForm(form)
			}
		case RoutineSchemaRetired:
			out.retired[disposition.Tool] = disposition.CommandForms
			for _, form := range disposition.CommandForms {
				out.admitForm(form)
			}
		}
	}
	return out, nil
}

func (t *CommandReach) admitForm(form string) {
	t.forms[form] = true
	for _, alias := range t.commandAliases[form] {
		t.forms[alias] = true
	}
}

// HeldCommandEffects is the effect set a held set's marks stand for, the
// inverse of ReachMarks.
func HeldCommandEffects(held map[string]bool) CommandEffects {
	if !held["command"] {
		return 0
	}
	effects := commandEffectBit(CommandReadOnly)
	if held[ReachCommandMutation] {
		effects |= commandEffectBit(CommandMutation)
	}
	if held[ReachCommandExternalExec] {
		effects |= commandEffectBit(CommandExternalExec)
	}
	if held[ReachCommandNetworkEgress] {
		effects |= commandEffectBit(CommandNetworkEgress)
	}
	for _, token := range commandTokens {
		if held[ReachCommandTokenPrefix+string(token)] {
			effects |= commandTokenBit(token)
		}
	}
	return effects
}

func specAllowsEffects(spec CommandSpecification, allowed CommandEffects) bool {
	if allowed == 0 {
		return false
	}
	for _, requirement := range spec.Effects {
		required, err := requirement.CommandEffects(&allowed)
		if err == nil && allowed.Allows(required) {
			return true
		}
	}
	return false
}

// CommandLanguageReachable reports whether a reader with held can run name as a
// command program: under command, through an admitted form whose effect modes,
// dual-state form tool gate, external selector visibility, and profile operation
// exclusions are all satisfied.
func CommandLanguageReachable(name string, held map[string]bool) bool {
	lang, err := loadCommandReachTables()
	return err == nil && lang.Reachable(name, held)
}

// Reachable reports CommandLanguageReachable over these tables.
func (t *CommandReach) Reachable(name string, held map[string]bool) bool {
	if !held["command"] {
		return false
	}
	forms, ok := t.retired[name]
	if !ok {
		switch {
		case t.commands[name]:
			forms = []string{name}
		case t.formTool[name] != "":
			forms = []string{name}
		case t.aliasForm[name] != "":
			forms = []string{t.aliasForm[name]}
		default:
			return false
		}
	}
	allowed := HeldCommandEffects(held)
	for _, form := range forms {
		if tool := t.formTool[form]; tool != "" && !held[tool] {
			continue
		}
		if form == t.ProgramSelector() && !held[ReachCommandExternalExecSelector] {
			continue
		}
		if t.formDenied(form, held) {
			continue
		}
		if spec, found := t.specs[form]; found && specAllowsEffects(spec, allowed) {
			return true
		}
	}
	return false
}

// PortablePythonFamily is the catalog family whose commands run in the
// Portable Python guest. A read-only run gets a private temporary folder in
// place of the session's program temporary folder.
const PortablePythonFamily = "python"

// PortablePythonPrograms lists, in catalog order, the Portable Python commands
// a reader with held can run.
func PortablePythonPrograms(held map[string]bool) []string {
	lang, err := loadCommandReachTables()
	if err != nil {
		return nil
	}
	var out []string
	for _, name := range lang.portablePython {
		if CommandLanguageReachable(name, held) {
			out = append(out, name)
		}
	}
	return out
}

func (t *CommandReach) formDenied(form string, held map[string]bool) bool {
	for _, candidate := range t.identities[form] {
		if held[ReachCommandDeniedPrefix+candidate] {
			return true
		}
	}
	return false
}

// DeclaredCommandPrograms returns the command language's declared program
// names, sorted.
func DeclaredCommandPrograms() []string {
	lang, err := loadCommandReachTables()
	if err != nil {
		return nil
	}
	return slices.Sorted(maps.Keys(lang.commands))
}

// IsDeclaredCommandProgram reports whether name is a declared program of the
// command language.
func IsDeclaredCommandProgram(name string) bool {
	lang, err := loadCommandReachTables()
	return err == nil && lang.commands[name]
}

// CommandFormToolOf returns the dual-state tool that gates a command form, or
// empty when no dual-state tool gates it. A declared command alias reports the
// gate of its canonical form.
func CommandFormToolOf(name string) string {
	lang, err := loadCommandReachTables()
	if err != nil {
		return ""
	}
	if tool := lang.formTool[name]; tool != "" {
		return tool
	}
	return lang.formTool[lang.aliasForm[name]]
}

// HyphenatedCommandFormsIn returns the declared hyphenated command forms,
// including declared aliases of those forms, named as backticked invocations in
// corpus.
func HyphenatedCommandFormsIn(corpus string) []string {
	lang, err := loadCommandReachTables()
	if err != nil {
		return nil
	}
	var out []string
	for _, m := range namedForm.FindAllStringSubmatch(corpus, -1) {
		name := m[1]
		if lang.forms[name] {
			out = append(out, name)
		}
	}
	return out
}
