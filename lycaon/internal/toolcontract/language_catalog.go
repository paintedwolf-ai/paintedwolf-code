package toolcontract

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/nativemanifest"
)

// LanguageCatalog is a fresh snapshot of the versioned contract, not execution authority.
type LanguageCatalog struct {
	Version   int                        `json:"version"`
	Language  LanguageSpecification      `json:"language"`
	Commands  []CommandSpecification     `json:"commands"`
	Tools     []ToolDisposition          `json:"tools"`
	Contracts map[string]json.RawMessage `json:"contracts"`
	Fixtures  []FormFixture              `json:"fixtures"`
}

// LanguageSpecification freezes admission, representation and resource contracts.
type LanguageSpecification struct {
	Version           int                        `json:"version"`
	Sources           []string                   `json:"sources"`
	RequiredCommands  []string                   `json:"required_commands"`
	RequiredContracts map[string]string          `json:"required_contracts"`
	Parser            map[string]json.RawMessage `json:"parser"`
	Encoding          map[string]string          `json:"encoding"`
	Syntax            map[string][]string        `json:"syntax"`
	Rules             map[string]string          `json:"rules"`
	Limits            []ResourceLimit            `json:"limits"`
	Diagnostics       []LanguageDiagnostic       `json:"diagnostics"`
	SourceLocations   map[string]string          `json:"source_locations"`
	Compatibility     map[string]string          `json:"compatibility"`
	Platforms         map[string]string          `json:"platforms"`
	OptionGrammar     map[string]string          `json:"option_grammar"`
	Retention         string                     `json:"retention"`
	SettlementReserve map[string]int64           `json:"settlement_reserve"`
	SchemaCopy        string                     `json:"schema_copy"`
	// ValueRoles declares the host treatment of option value roles that have one.
	ValueRoles map[string]ValueRole `json:"value_roles"`
}

// LanguageDiagnostic identifies the typed refusal and its location/help contract.
type LanguageDiagnostic struct {
	ID       string `json:"id"`
	Location string `json:"location"`
	Help     string `json:"help"`
}

// CommandSpecification is the common source for parser admission and option help.
type CommandSpecification struct {
	Name               string `json:"name"`
	OperandsEndOptions bool   `json:"operands_end_options,omitempty"`
	// DefaultFormat is the output format used when no format option is given.
	DefaultFormat        string              `json:"default_format,omitempty"`
	Aliases              []string            `json:"aliases"`
	Family               string              `json:"family"`
	Owner                string              `json:"owner"`
	Argv                 string              `json:"argv"`
	Forms                []OptionForm        `json:"forms"`
	Operands             string              `json:"operands"`
	Encoding             string              `json:"encoding"`
	Statuses             map[string]string   `json:"statuses"`
	Effects              []EffectRequirement `json:"effects"`
	PlatformCapabilities []string            `json:"platform_capabilities"`
	Limits               []string            `json:"limits"`
	Example              json.RawMessage     `json:"example"`
	Notes                string              `json:"notes"`
	Reuse                ReuseReference      `json:"reuse"`
	Unsupported          RejectionFixture    `json:"unsupported"`
	FixtureIDs           []string            `json:"fixture_ids"`
	// ProgramSelector marks the command whose operands name a program the
	// host launches confined. External-exec effects alone do not make one.
	ProgramSelector bool `json:"program_selector,omitempty"`
	// SessionDatabases marks the command that operates on session databases.
	SessionDatabases bool `json:"session_databases,omitempty"`
	// ModeSelector names a host grammar that selects among Effects; absent,
	// each mode's declared When conditions select it.
	ModeSelector string `json:"mode_selector,omitempty"`
	// UnresolvedMode names the declared effect mode an invocation takes while
	// its host selector cannot settle it; absent, such an invocation is refused.
	UnresolvedMode string          `json:"unresolved_mode,omitempty"`
	OperationModes []OperationMode `json:"operation_modes,omitempty"`
	// ReadsWorktree marks a form that reads the disk-backed worktree unless
	// its selected operation mode declares otherwise.
	ReadsWorktree *bool         `json:"reads_worktree,omitempty"`
	Child         *ChildCommand `json:"child,omitempty"`
	// InstalledProgram describes the command line of the installed program of
	// this name; a command family of more than one word declares it.
	InstalledProgram *InstalledProgram `json:"installed_program,omitempty"`
	// PathFrame marks a command that runs on the frame's directory state.
	PathFrame string `json:"path_frame,omitempty"`
	// OptionGrammar names a host option grammar replacing the catalog default.
	OptionGrammar string `json:"option_grammar,omitempty"`
	// ExplicitEnvironment marks an owner that receives only the environment
	// entries a request names beyond the base environment.
	ExplicitEnvironment bool `json:"explicit_environment,omitempty"`
	// Expressions declares the expression language some option values are
	// written in.
	Expressions *ExpressionLanguage `json:"expressions,omitempty"`
	// CapabilityGroups names the capabilities this command is one of the
	// required forms of.
	CapabilityGroups []string `json:"capability_groups,omitempty"`
	// Activity declares how the command's executions present in command
	// activity rows.
	Activity []nativemanifest.ActivityEntry `json:"activity,omitempty"`
}

// InstalledProgram is the grammar before an installed program's subcommand. It
// covers what the program accepts, beyond the forms the native command binds.
type InstalledProgram struct {
	Options []string `json:"options"`
	// ValueOptions take the next word or an attached =VALUE.
	ValueOptions []string `json:"value_options"`
	// AnsweringOptions make the program answer without running a subcommand.
	AnsweringOptions []string `json:"answering_options"`
	// Subcommands are the program's own; it runs them before any alias a
	// person configured.
	Subcommands []string `json:"subcommands"`
	// Synonyms map a subcommand to the one it runs as.
	Synonyms map[string]string `json:"synonyms"`
}

// RejectionFixture specifies a real refused operand/form, rather than treating all dash words as flags.
type RejectionFixture struct {
	Kind  string   `json:"kind"`
	Words []string `json:"words"`
	Code  string   `json:"code"`
	// Fallback runs the installed program for a form the native command does
	// not support. False refuses it: the host's evidence, records or shell
	// state decide what the command may do, or no such program exists.
	Fallback bool `json:"fallback"`
}

// OptionForm freezes spelling and consumption: -1 optional, -2 a value list
// its consumption terminates.
// Shorthand admits -VALUE for this arity-1 form: "numeric" (decimal digits) or
// "word" (any suffix whose first byte is not a declared short option).
type OptionForm struct {
	Spellings    []string `json:"spellings"`
	Arity        int      `json:"arity"`
	ValueRole    string   `json:"value_role"`
	FixtureID    string   `json:"fixture_id"`
	Scope        string   `json:"scope,omitempty"`
	Consumption  string   `json:"consumption"`
	Shorthand    string   `json:"shorthand,omitempty"`
	SampleValues []string `json:"sample_values"`
	// Writes marks a value that names a file the command writes.
	Writes bool `json:"writes,omitempty"`
	// SignedCountOperand marks a primary whose next word may be a negative
	// count operand rather than an option.
	SignedCountOperand bool `json:"signed_count_operand,omitempty"`
	// TerminatesOptions marks an interpreter option after which every word
	// is an operand.
	TerminatesOptions bool `json:"terminates_options,omitempty"`
}

// EffectRequirement names a binder-selected mode, never a prose predicate.
type EffectRequirement struct {
	Mode     string   `json:"mode"`
	Requires []string `json:"requires"`
	// When selects this mode; the one mode without conditions is the default.
	When        []ModeCondition    `json:"when,omitempty"`
	Alternative *EffectAlternative `json:"alternative,omitempty"`
	// ReviewsEachFile marks a mode that works out which files it changes and
	// asks about each of them before it changes the first.
	ReviewsEachFile bool `json:"reviews_each_file,omitempty"`
}

// ReuseReference separates existing operation evidence from new CLI qualification.
type ReuseReference struct {
	Implementation string   `json:"implementation"`
	Tests          []string `json:"tests"`
	Extension      string   `json:"extension"`
	EvidenceKind   string   `json:"evidence_kind"`
}

// ToolDisposition closes the cutover inventory over the stock manifest.
type ToolDisposition struct {
	RetiredJobNames            []string `json:"retired_job_names,omitempty"`
	CommandForms               []string `json:"command_forms"`
	Tool                       string   `json:"tool"`
	Owner                      string   `json:"owner"`
	Disposition                string   `json:"disposition"`
	Command                    string   `json:"command"`
	Lifecycle                  string   `json:"lifecycle"`
	Reuse                      string   `json:"reuse"`
	Source                     string   `json:"source"`
	Test                       string   `json:"test"`
	Cleanup                    string   `json:"cleanup"`
	SelectedDisposition        string   `json:"selected_disposition"`
	BehaviorChangeOrRetention  string   `json:"behavior_change_or_retention"`
	ExistingSemanticDifference string   `json:"existing_semantic_difference"`
	ImplementingIssues         []string `json:"implementing_issues"`
	ExistingRejectionCode      string   `json:"existing_rejection_code"`
}

// FormFixture is a golden admission fragment, independent from native runtime proof.
// Complete program and effect cases reside in Contracts.
type FormFixture struct {
	Definition   json.RawMessage `json:"definition,omitempty"`
	ID           string          `json:"id"`
	Kind         string          `json:"kind"`
	Command      string          `json:"command,omitempty"`
	Words        []string        `json:"words,omitempty"`
	ExpectedForm string          `json:"expected_form,omitempty"`
	Arity        int             `json:"arity,omitempty"`
	Diagnostic   string          `json:"diagnostic,omitempty"`
	Limit        string          `json:"limit,omitempty"`
	Value        int64           `json:"value,omitempty"`
}

// DecodeLanguageCatalog returns detached facts so callers cannot mutate a shared catalog.
func DecodeLanguageCatalog(data []byte) (LanguageCatalog, error) {
	var result LanguageCatalog
	if err := DecodeLanguageJSON(data, &result); err != nil {
		return result, fmt.Errorf("decode command language: %w", err)
	}
	if result.Version != LanguageVersion || result.Language.Version != LanguageVersion {
		return result, fmt.Errorf("unsupported command language version %d", result.Version)
	}
	if err := result.ValidateDeclarations(); err != nil {
		return result, fmt.Errorf("command language declarations: %w", err)
	}
	return result, nil
}

// Help renders focused catalog help for one command specification.
func (c CommandSpecification) Help() string {
	var out strings.Builder
	out.WriteString(c.Name + "\n" + c.Argv + "\n")
	for _, form := range c.Forms {
		out.WriteString(strings.Join(form.Spellings, " | "))
		switch {
		case form.Arity > 0:
			out.WriteString(" " + form.ValueRole)
		case form.Arity == -1:
			out.WriteString(" [" + form.ValueRole + "]")
		case form.Arity == -2:
			out.WriteString(" " + form.ValueRole + "...")
		}
		out.WriteByte('\n')
	}
	out.WriteString(c.Notes + "\n" + c.Encoding)
	return out.String()
}

// CommandHelp derives focused help from the same facts consumed by admission.
func (c LanguageCatalog) CommandHelp(name string) (string, bool) {
	for _, command := range c.Commands {
		found := command.Name == name
		for _, alias := range command.Aliases {
			found = found || alias == name
		}
		if !found {
			continue
		}
		return command.Help(), true
	}
	return "", false
}

// DispositionReplaceRoutineSchema marks a tool whose routine use is a command form.
const DispositionReplaceRoutineSchema = "replace-routine-schema"

// DispositionToolAndCommandForm marks a callable tool that also has a command form.
const DispositionToolAndCommandForm = "tool-and-command-form"

// ReplacedRoutineSchemas maps each tool whose routine schema the language
// replaces to the command form that replaces it.
func (c LanguageCatalog) ReplacedRoutineSchemas() map[string]string {
	out := map[string]string{}
	for _, tool := range c.Tools {
		if tool.Disposition == DispositionReplaceRoutineSchema {
			out[tool.Tool] = tool.Command
		}
	}
	return out
}

// DecodeLanguageJSON refuses unknown fields and trailing payloads in typed contracts.
func DecodeLanguageJSON(data []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	switch err := decoder.Decode(new(any)); {
	case err == nil:
		return errors.New("trailing language JSON payload")
	case !errors.Is(err, io.EOF):
		return fmt.Errorf("trailing language JSON: %w", err)
	}
	return nil
}

func cloneStringSlice(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func cloneRawBytes(in json.RawMessage) json.RawMessage {
	if in == nil {
		return nil
	}
	out := make(json.RawMessage, len(in))
	copy(out, in)
	return out
}

func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneRawMap(in map[string]json.RawMessage) map[string]json.RawMessage {
	if in == nil {
		return nil
	}
	out := make(map[string]json.RawMessage, len(in))
	for k, v := range in {
		out[k] = cloneRawBytes(v)
	}
	return out
}

func cloneCommandSpecification(c CommandSpecification) CommandSpecification {
	c.Aliases = cloneStringSlice(c.Aliases)
	if c.Forms != nil {
		forms := make([]OptionForm, len(c.Forms))
		for i, f := range c.Forms {
			f.Spellings = cloneStringSlice(f.Spellings)
			f.SampleValues = cloneStringSlice(f.SampleValues)
			forms[i] = f
		}
		c.Forms = forms
	}
	c.Statuses = cloneStringMap(c.Statuses)
	if c.Effects != nil {
		effects := make([]EffectRequirement, len(c.Effects))
		for i, e := range c.Effects {
			e.Requires = cloneStringSlice(e.Requires)
			e.When = cloneModeConditions(e.When)
			if e.Alternative != nil {
				alt := *e.Alternative
				alt.DropOptions = cloneStringSlice(alt.DropOptions)
				alt.Command = cloneStringSlice(alt.Command)
				e.Alternative = &alt
			}
			effects[i] = e
		}
		c.Effects = effects
	}
	if c.OperationModes != nil {
		modes := make([]OperationMode, len(c.OperationModes))
		for i, m := range c.OperationModes {
			m.When = cloneModeConditions(m.When)
			m.ReadsWorktree = clonePointer(m.ReadsWorktree)
			m.WritesOperand = clonePointer(m.WritesOperand)
			modes[i] = m
		}
		c.OperationModes = modes
	}
	c.Child = clonePointer(c.Child)
	if c.InstalledProgram != nil {
		program := *c.InstalledProgram
		program.Options = cloneStringSlice(program.Options)
		program.ValueOptions = cloneStringSlice(program.ValueOptions)
		program.AnsweringOptions = cloneStringSlice(program.AnsweringOptions)
		program.Subcommands = cloneStringSlice(program.Subcommands)
		program.Synonyms = cloneStringMap(program.Synonyms)
		c.InstalledProgram = &program
	}
	c.ReadsWorktree = clonePointer(c.ReadsWorktree)
	c.PlatformCapabilities = cloneStringSlice(c.PlatformCapabilities)
	c.CapabilityGroups = cloneStringSlice(c.CapabilityGroups)
	c.Expressions = c.Expressions.clone()
	if c.Activity != nil {
		c.Activity = append([]nativemanifest.ActivityEntry(nil), c.Activity...)
	}
	c.Limits = cloneStringSlice(c.Limits)
	c.Example = cloneRawBytes(c.Example)
	c.Reuse.Tests = cloneStringSlice(c.Reuse.Tests)
	c.Unsupported.Words = cloneStringSlice(c.Unsupported.Words)
	c.FixtureIDs = cloneStringSlice(c.FixtureIDs)
	return c
}

func cloneModeConditions(in []ModeCondition) []ModeCondition {
	if in == nil {
		return nil
	}
	out := make([]ModeCondition, len(in))
	for i, c := range in {
		c.AnyOption = cloneStringSlice(c.AnyOption)
		c.NoOption = cloneStringSlice(c.NoOption)
		c.FirstOperand = cloneStringSlice(c.FirstOperand)
		c.MaxOperands = clonePointer(c.MaxOperands)
		out[i] = c
	}
	return out
}

func clonePointer[T any](in *T) *T {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func cloneResourceLimits(in []ResourceLimit) []ResourceLimit {
	if in == nil {
		return nil
	}
	out := make([]ResourceLimit, len(in))
	for i, l := range in {
		l.BoundaryFixtures = cloneStringSlice(l.BoundaryFixtures)
		out[i] = l
	}
	return out
}

func cloneLanguageCatalog(c LanguageCatalog) LanguageCatalog {
	c.Language.Sources = cloneStringSlice(c.Language.Sources)
	c.Language.RequiredCommands = cloneStringSlice(c.Language.RequiredCommands)
	c.Language.RequiredContracts = cloneStringMap(c.Language.RequiredContracts)
	c.Language.Parser = cloneRawMap(c.Language.Parser)
	c.Language.Encoding = cloneStringMap(c.Language.Encoding)
	if c.Language.Syntax != nil {
		syntax := make(map[string][]string, len(c.Language.Syntax))
		for k, v := range c.Language.Syntax {
			syntax[k] = cloneStringSlice(v)
		}
		c.Language.Syntax = syntax
	}
	c.Language.Rules = cloneStringMap(c.Language.Rules)
	c.Language.Limits = cloneResourceLimits(c.Language.Limits)
	if c.Language.Diagnostics != nil {
		diagnostics := make([]LanguageDiagnostic, len(c.Language.Diagnostics))
		copy(diagnostics, c.Language.Diagnostics)
		c.Language.Diagnostics = diagnostics
	}
	c.Language.SourceLocations = cloneStringMap(c.Language.SourceLocations)
	c.Language.Compatibility = cloneStringMap(c.Language.Compatibility)
	c.Language.Platforms = cloneStringMap(c.Language.Platforms)
	c.Language.OptionGrammar = cloneStringMap(c.Language.OptionGrammar)
	c.Language.ValueRoles = maps.Clone(c.Language.ValueRoles)
	if c.Language.SettlementReserve != nil {
		reserve := make(map[string]int64, len(c.Language.SettlementReserve))
		for k, v := range c.Language.SettlementReserve {
			reserve[k] = v
		}
		c.Language.SettlementReserve = reserve
	}
	if c.Commands != nil {
		commands := make([]CommandSpecification, len(c.Commands))
		for i, cmd := range c.Commands {
			commands[i] = cloneCommandSpecification(cmd)
		}
		c.Commands = commands
	}
	if c.Tools != nil {
		tools := make([]ToolDisposition, len(c.Tools))
		for i, t := range c.Tools {
			t.CommandForms = cloneStringSlice(t.CommandForms)
			t.RetiredJobNames = cloneStringSlice(t.RetiredJobNames)
			t.ImplementingIssues = cloneStringSlice(t.ImplementingIssues)
			tools[i] = t
		}
		c.Tools = tools
	}
	c.Contracts = cloneRawMap(c.Contracts)
	if c.Fixtures != nil {
		fixtures := make([]FormFixture, len(c.Fixtures))
		for i, f := range c.Fixtures {
			f.Definition = cloneRawBytes(f.Definition)
			f.Words = cloneStringSlice(f.Words)
			fixtures[i] = f
		}
		c.Fixtures = fixtures
	}
	return c
}
