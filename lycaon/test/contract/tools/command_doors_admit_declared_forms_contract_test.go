package contract

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/search"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// commandDoor is a host gate that admits a command line and charges it an
// effect set. charged is zero when the door refuses.
type commandDoor struct {
	name    string
	applies func(toolcontract.CommandSpecification) bool
	// charged returns the effects the door charges words and the catalog
	// command it bound them to.
	charged func(spec toolcontract.CommandSpecification, words []string) (toolcontract.CommandEffects, toolcontract.CommandSpecification)
	// required is the effect set a door admits only forms declared within;
	// zero for doors that charge the selected mode's own effects.
	required toolcontract.CommandEffects
	// exact doors also admit every form the catalog declares within required.
	exact bool
}

// Every command door admits a command line only when the catalog grammar
// binds it to a declared form, and charges it at least the effects that
// form's selected mode declares. Doors decide per bound form, never by the
// command's identity. Command lines are enumerated from the catalog: each
// command's own forms and mode conditions, and every option spelling its
// family declares on any command, so undeclared options of a known command
// are offered too.
func TestCommandDoorsAdmitOnlyDeclaredForms(t *testing.T) {
	t.Parallel()
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	contractcheck.FailErr(t, "load the command catalog", err)
	readOnly, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	contractcheck.FailErr(t, "compile the read-only effect", err)
	searchOwners, err := search.NewOwners(native.ExecutionRevisions{}, nil, nil)
	contractcheck.FailErr(t, "build the search owners", err)
	searchCommands := searchOwners.Commands()

	modeEffects := func(spec toolcontract.CommandSpecification, mode string) toolcontract.CommandEffects {
		effect, ok := spec.Effect(mode)
		if !ok {
			return 0
		}
		child := readOnly
		effects, err := effect.CommandEffects(&child)
		if err != nil {
			return 0
		}
		return effects
	}
	doors := []commandDoor{
		{
			name:    "git read door",
			applies: func(spec toolcontract.CommandSpecification) bool { return strings.HasPrefix(spec.Name, "git ") },
			charged: func(spec toolcontract.CommandSpecification, words []string) (toolcontract.CommandEffects, toolcontract.CommandSpecification) {
				if git.ReadForm(words[1:]) {
					return readOnly, spec
				}
				return 0, spec
			},
			exact:    true,
			required: readOnly,
		},
		{
			name:    "command reach resolution",
			applies: func(toolcontract.CommandSpecification) bool { return true },
			charged: func(spec toolcontract.CommandSpecification, words []string) (toolcontract.CommandEffects, toolcontract.CommandSpecification) {
				bound, ok := commandmode.Resolve(context.Background(), words)
				if !ok {
					return 0, spec
				}
				for _, resolved := range catalog.Commands {
					if resolved.Name == bound.Command {
						return modeEffects(resolved, bound.Mode), resolved
					}
				}
				t.Errorf("command reach resolution bound %q to %s, which the catalog does not declare", words, bound.Command)
				return 0, spec
			},
		},
		{
			name:    "search owners",
			applies: func(spec toolcontract.CommandSpecification) bool { return slices.Contains(searchCommands, spec.Name) },
			charged: func(spec toolcontract.CommandSpecification, words []string) (toolcontract.CommandEffects, toolcontract.CommandSpecification) {
				mode, ok := searchOwners.SelectMode(fieldsOf(words))
				if !ok {
					return 0, spec
				}
				return modeEffects(spec, mode), spec
			},
		},
	}

	// declared returns the effects the catalog declares for the form words
	// bind to, and whether that form is declared read-only.
	declared := func(spec toolcontract.CommandSpecification, words []string) (effects toolcontract.CommandEffects, readsOnly, bound bool) {
		argv, err := commandmode.BindSearchArgv(spec, fieldsOf(words))
		if err != nil {
			return 0, false, false
		}
		facts := commandmode.Facts(argv)
		facts.Pathspec = argv.EndOfOptions
		selectMode := commandmode.SelectMode
		if spec.ModeSelector == toolcontract.ModeSelectorSedScript {
			selectMode = func(_ toolcontract.CommandSpecification, bound commandprogram.BoundArgv) (string, bool) {
				return commandmode.SelectSedMode(context.Background(), bound)
			}
		}
		if mode, ok := selectMode(spec, argv); ok {
			effects = modeEffects(spec, mode)
		} else {
			for _, effect := range spec.Effects {
				effects |= modeEffects(spec, effect.Mode)
			}
		}
		operation, selected := spec.SelectOperationMode(facts)
		return effects, effects == readOnly || (selected && operation.ReadOnly), true
	}

	spellings := familySpellings(catalog.Commands)
	for _, door := range doors {
		admitted, refused, checked := 0, 0, 0
		for _, spec := range catalog.Commands {
			if !door.applies(spec) || len(spec.Effects) == 0 {
				continue
			}
			checked++
			for _, words := range commandSamples(spec, spellings[spec.Family]) {
				got, resolved := door.charged(spec, words)
				want, readsOnly, bound := declared(resolved, words)
				switch {
				case got != 0 && !bound:
					t.Errorf("%s admits %q, which binds to no declared form of %s", door.name, words, resolved.Name)
				case got != 0 && door.required != 0 && !readsOnly:
					t.Errorf("%s admits %q as %v; its declared form requires %v", door.name, words, door.required.Classes(), want.Classes())
				case got != 0 && door.required == 0 && want&^got != 0:
					t.Errorf("%s charges %q %v; its declared form requires %v", door.name, words, got.Classes(), want.Classes())
				case got == 0 && door.exact && bound && readsOnly:
					t.Errorf("%s refuses %q, a declared %v form", door.name, words, door.required.Classes())
				}
				if got != 0 {
					admitted++
				} else {
					refused++
				}
			}
		}
		if checked == 0 || admitted == 0 {
			t.Errorf("%s: %d catalog commands checked, %d command lines admitted; the door's selection is empty", door.name, checked, admitted)
		}
		if door.exact && refused == 0 {
			t.Errorf("%s refused no command line; the catalog declares forms outside its effect set", door.name)
		}
	}
}

// familySpellings collects every option spelling each command family
// declares, with a sample value when the option takes one.
func familySpellings(specs []toolcontract.CommandSpecification) map[string][][]string {
	out := map[string][][]string{}
	seen := map[string]bool{}
	for _, spec := range specs {
		for _, form := range spec.Forms {
			if form.Scope == "global" {
				continue
			}
			for _, spelling := range form.Spellings {
				key := spec.Family + "\x00" + spelling
				if seen[key] || !strings.HasPrefix(spelling, "-") {
					continue
				}
				seen[key] = true
				words := []string{spelling}
				if form.Arity != 0 {
					if len(form.SampleValues) == 0 {
						continue
					}
					words = append(words, form.SampleValues[0])
				}
				out[spec.Family] = append(out[spec.Family], words)
			}
		}
	}
	return out
}

// commandSamples spells the bare command, each of its own options, the words
// of each declared mode condition, and each option its family declares.
func commandSamples(spec toolcontract.CommandSpecification, family [][]string) [][]string {
	base := strings.Fields(spec.Name)
	samples := [][]string{slices.Clone(base)}
	add := func(extra []string) {
		if extra != nil {
			samples = append(samples, append(slices.Clone(base), extra...))
		}
	}
	for _, form := range spec.Forms {
		if form.Scope != "global" && len(form.Spellings) > 0 {
			add(optionWords(spec, form.Spellings[0]))
		}
	}
	var conditions []toolcontract.ModeCondition
	for _, effect := range spec.Effects {
		conditions = append(conditions, effect.When...)
	}
	for _, operation := range spec.OperationModes {
		conditions = append(conditions, operation.When...)
	}
	for _, condition := range conditions {
		words := make([]string, 0, condition.MinOperands+len(condition.AnyOption))
		for _, option := range condition.AnyOption {
			words = append(words, optionWords(spec, option)...)
		}
		if len(condition.FirstOperand) > 0 {
			words = append(words, condition.FirstOperand[0])
		}
		for i := min(1, len(condition.FirstOperand)); i < condition.MinOperands; i++ {
			words = append(words, "ref")
		}
		add(words)
	}
	for _, words := range family {
		add(words)
	}
	return samples
}

// optionWords spells option with its first sample value when it takes one.
func optionWords(spec toolcontract.CommandSpecification, option string) []string {
	for _, form := range spec.Forms {
		if !slices.Contains(form.Spellings, option) {
			continue
		}
		if form.Arity == 0 {
			return []string{option}
		}
		if len(form.SampleValues) > 0 {
			return []string{option, form.SampleValues[0]}
		}
		return nil
	}
	return []string{option}
}

func fieldsOf(words []string) commandprogram.Fields {
	fields := make(commandprogram.Fields, len(words))
	for i, word := range words {
		fields[i] = commandprogram.Field{Value: word}
	}
	return fields
}
