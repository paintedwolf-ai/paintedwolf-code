package commandprogram_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func bindWords(spec toolcontract.CommandSpecification, argv []string) (commandprogram.BoundArgv, error) {
	fields := make(commandprogram.Fields, len(argv))
	for i, word := range argv {
		fields[i] = commandprogram.Field{Value: word}
	}
	return commandprogram.CatalogBinder{}.Bind(spec, fields)
}

// invocationsContaining builds argvs of spec that hold edited as an option
// (when bound says so), an operand after "--" and another option's value.
func invocationsContaining(spec toolcontract.CommandSpecification, edited string, bound bool) [][]string {
	name := strings.Fields(spec.Name)
	var option []string
	if bound {
		option = []string{edited}
	}
	out := [][]string{
		slices.Concat(name, option, []string{"first", "second"}),
		slices.Concat(name, option, []string{"--", "first", edited}),
	}
	for _, form := range spec.Forms {
		spelling := form.Spellings[0]
		switch {
		case form.Scope == "global":
			if len(name) > 1 && form.Arity == 1 {
				out = append(out, slices.Concat(name[:1], []string{spelling, edited}, name[1:], option, []string{"first"}))
			}
		case form.Arity > 0:
			out = append(out, slices.Concat(name, []string{spelling}, slices.Repeat([]string{edited}, form.Arity), option, []string{"first"}))
		case form.Consumption == "through-semicolon-or-plus":
			out = append(out, slices.Concat(name, []string{spelling, edited, ";"}, option))
		case form.Arity == 0 && bound && len(spelling) == 2 && len(edited) == 2 && spelling != edited:
			out = append(out, slices.Concat(name, []string{spelling + edited[1:], "first"}))
		case form.Consumption == "optional-attached-or-empty" && spelling == edited:
			out = append(out, slices.Concat(name, []string{spelling + ".bak", "first"}), slices.Concat(name, []string{spelling, "", "first"}))
		}
	}
	return out
}

// Every read-only form the catalog declares by adding or dropping an option
// keeps the operands and the other options of the invocation it came from.
func TestDeclaredOptionEditsKeepTheRestOfTheInvocation(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "load catalog", err)
	checked := 0
	for _, spec := range catalog.Commands {
		for _, effect := range spec.Effects {
			alt := effect.Alternative
			if alt == nil || (alt.AddOption == "" && len(alt.DropOptions) == 0) {
				continue
			}
			checked++
			drop := len(alt.DropOptions) > 0
			spelling := alt.AddOption
			if drop {
				spelling = alt.DropOptions[0]
			}
			keys := editedKeys(spec, spelling)
			accepted := 0
			for i, argv := range invocationsContaining(spec, spelling, drop) {
				before, err := bindWords(spec, argv)
				if err != nil {
					continue // not a form this command's grammar admits
				}
				accepted++
				var edited []string
				var ok bool
				if drop {
					edited, ok = commandprogram.DropOptions(spec, argv, alt.DropOptions)
				} else {
					edited, ok = commandprogram.AddOption(spec, argv, alt.AddOption)
				}
				if !ok {
					t.Errorf("%s: no read-only form of %q", spec.Name, argv)
					continue
				}
				after, err := bindWords(spec, edited)
				testutil.FailErr(t, "bind edited argv", err)
				if got, want := otherItems(after, keys), otherItems(before, keys); !slices.Equal(got, want) {
					t.Errorf("%s: %q became %q: bound %q, want %q", spec.Name, argv, edited, got, want)
				}
				if _, has := after.Last(keys[0]); has == drop {
					t.Errorf("%s: %q became %q: edited option bound = %t", spec.Name, argv, edited, has)
				}
				if i == 0 && spec.ModeSelector == "" {
					mode, known := commandmode.SelectMode(spec, after)
					if requirement, declared := spec.Effect(mode); !known || !declared || !requirement.ReadsOnly() {
						t.Errorf("%s: %q selects %q, which is not read-only", spec.Name, edited, mode)
					}
				}
			}
			if accepted < 2 {
				t.Errorf("%s: only %d generated invocations bind", spec.Name, accepted)
			}
		}
	}
	if checked == 0 {
		t.Fatal("catalog declares no option edit")
	}
}

func editedKeys(spec toolcontract.CommandSpecification, spelling string) []string {
	for _, form := range spec.Forms {
		if slices.Contains(form.Spellings, spelling) {
			return form.Spellings[:1]
		}
	}
	return []string{spelling}
}

func otherItems(bound commandprogram.BoundArgv, keys []string) []string {
	var out []string
	for _, item := range bound.Items {
		switch {
		case item.Operand != nil:
			out = append(out, "="+item.Operand.Value)
		case item.Option.Scope == "global" || !slices.Contains(keys, item.Option.Key):
			out = append(out, item.Option.Key+strings.Join(item.Option.Values.Values(), "\x00")+item.Option.Terminator)
		}
	}
	return out
}

// A command whose first operand ends its options takes an added option before
// that operand and leaves later words alone.
func TestOptionEditStopsAtTheDeclaredEndOfOptions(t *testing.T) {
	spec := toolcontract.CommandSpecification{
		Name:               "fixture",
		OperandsEndOptions: true,
		Forms:              []toolcontract.OptionForm{{Spellings: []string{"-n"}}, {Spellings: []string{"-w"}}},
	}
	added, ok := commandprogram.AddOption(spec, []string{"fixture", "run", "-n"}, "-n")
	if !ok || !slices.Equal(added, []string{"fixture", "-n", "run", "-n"}) {
		t.Fatalf("added = %q %t", added, ok)
	}
	dropped, ok := commandprogram.DropOptions(spec, []string{"fixture", "-nw", "run", "-w"}, []string{"-w"})
	if !ok || !slices.Equal(dropped, []string{"fixture", "-n", "run", "-w"}) {
		t.Fatalf("dropped = %q %t", dropped, ok)
	}
}

func TestDropOptionsConsumesSeparateValueOfClusteredOption(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "load catalog", err)
	var headSpec toolcontract.CommandSpecification
	for _, spec := range catalog.Commands {
		if spec.Name == "head" {
			headSpec = spec
			break
		}
	}
	if headSpec.Name == "" {
		t.Fatal("head not found in catalog")
	}
	// Separate value after clustered -n must be dropped together with -n, matching attached -qn3.
	sep, okSep := commandprogram.DropOptions(headSpec, []string{"head", "-qn", "3", "file"}, []string{"-n"})
	att, okAtt := commandprogram.DropOptions(headSpec, []string{"head", "-qn3", "file"}, []string{"-n"})
	if !okSep || !okAtt {
		t.Fatalf("DropOptions failed: sep=(%q, %t) att=(%q, %t)", sep, okSep, att, okAtt)
	}
	want := []string{"head", "-q", "file"}
	if !slices.Equal(sep, want) || !slices.Equal(att, want) {
		t.Fatalf("DropOptions mismatch: sep=%q att=%q want=%q", sep, att, want)
	}
	// Arguments after -- must remain untouched.
	afterTerm, okTerm := commandprogram.DropOptions(headSpec, []string{"head", "-qn", "3", "--", "-n", "5"}, []string{"-n"})
	wantTerm := []string{"head", "-q", "--", "-n", "5"}
	if !okTerm || !slices.Equal(afterTerm, wantTerm) {
		t.Fatalf("DropOptions with terminator = (%q, %t), want %q", afterTerm, okTerm, wantTerm)
	}
}

func TestOptionEditConsumesExactlyItsBoundArgvSlice(t *testing.T) {
	spec := toolcontract.CommandSpecification{
		Name: "fixture",
		Forms: []toolcontract.OptionForm{
			{Spellings: []string{"-n"}},
			{Spellings: []string{"-o"}, Arity: 1, ValueRole: "path"},
			{Spellings: []string{"-x"}, Arity: -2, Consumption: "through-semicolon-or-plus", ValueRole: "command"},
		},
	}
	for _, tc := range []struct {
		name string
		argv []string
		drop []string
		want []string
	}{
		{
			name: "separate value option",
			argv: []string{"fixture", "-o", "out.txt", "target"},
			drop: []string{"-o"},
			want: []string{"fixture", "target"},
		},
		{
			name: "clustered option with separate value",
			argv: []string{"fixture", "-no", "out.txt", "target"},
			drop: []string{"-o"},
			want: []string{"fixture", "-n", "target"},
		},
		{
			name: "clustered option with attached value",
			argv: []string{"fixture", "-noout.txt", "target"},
			drop: []string{"-o"},
			want: []string{"fixture", "-n", "target"},
		},
		{
			name: "terminated multi-word option",
			argv: []string{"fixture", "-x", "rm", "{}", ";", "target"},
			drop: []string{"-x"},
			want: []string{"fixture", "target"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := commandprogram.DropOptions(spec, tc.argv, tc.drop)
			if !ok || !slices.Equal(got, tc.want) {
				t.Fatalf("DropOptions(%q, %q) = (%q, %t), want (%q, true)", tc.argv, tc.drop, got, ok, tc.want)
			}
		})
	}
}
