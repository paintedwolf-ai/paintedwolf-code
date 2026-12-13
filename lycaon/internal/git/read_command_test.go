package git

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// For every catalog Git command and every form it declares, the read door
// admits the argv exactly when the command resolver binds it to a declared
// read-only effect mode or operation mode.
func TestReadDoorAdmitsExactlyDeclaredReadOnlyForms(t *testing.T) {
	t.Parallel()
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "toolcontract.ReadOnlyLanguageV1 failed", err)
	admitted, refused := 0, 0
	for _, spec := range catalog.Commands {
		words := strings.Fields(spec.Name)
		if len(words) < 2 || words[0] != "git" {
			continue
		}
		for _, args := range readDoorSamples(spec, words[1:]) {
			got := readForm(args)
			if want := declaredReadOnly(spec, args); got != want {
				t.Errorf("read door admits git %q = %t, want %t from the declared modes", args, got, want)
			}
			if got {
				admitted++
			} else {
				refused++
			}
		}
	}
	if admitted == 0 || refused == 0 {
		t.Fatalf("samples admitted %d and refused %d; the catalog declares both read and write Git forms", admitted, refused)
	}
}

// declaredReadOnly binds args through the command's catalog grammar and
// reports whether the command declares only reads, or the bound argv selects
// a read-only effect mode or operation mode of it.
func declaredReadOnly(spec toolcontract.CommandSpecification, args []string) bool {
	if spec.ReadsOnly() {
		return true
	}
	bound, err := commandmode.BindSearchArgv(spec, fieldsOf(append([]string{"git"}, args...)))
	if err != nil {
		return false
	}
	if mode, ok := commandmode.SelectMode(spec, bound); ok {
		if effect, declared := spec.Effect(mode); declared && effect.ReadsOnly() {
			return true
		}
	}
	facts := commandmode.Facts(bound)
	facts.Pathspec = bound.EndOfOptions
	operation, selected := spec.SelectOperationMode(facts)
	return selected && operation.ReadOnly
}

// readDoorSamples spells the bare subcommand, each subcommand option alone,
// and the words of each declared mode condition.
func readDoorSamples(spec toolcontract.CommandSpecification, sub []string) [][]string {
	samples := [][]string{slices.Clone(sub)}
	add := func(extra []string) {
		if extra != nil {
			samples = append(samples, append(slices.Clone(sub), extra...))
		}
	}
	for _, form := range spec.Forms {
		if form.Scope != "global" {
			add(optionWords(spec, form.Spellings[0]))
		}
	}
	conditions := []toolcontract.ModeCondition{}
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
