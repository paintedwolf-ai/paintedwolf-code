package commandmode

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// conditionFacts are the fewest facts that satisfy one declared condition.
func conditionFacts(c toolcontract.ModeCondition) toolcontract.ModeFacts {
	operands := make([]string, c.MinOperands)
	for i := range operands {
		operands[i] = "a=1"
	}
	if len(c.FirstOperand) > 0 {
		if len(operands) == 0 {
			operands = append(operands, "")
		}
		operands[0] = c.FirstOperand[0]
	}
	if c.NonAssignmentOperand {
		operands = append(operands, "cmd")
	}
	option := ""
	if len(c.AnyOption) > 0 {
		option = c.AnyOption[0]
	}
	return toolcontract.ModeFacts{
		Option:            func(key string) bool { return key == option },
		Operands:          operands,
		Pathspec:          c.Pathspec,
		ReadOnlyAuthority: c.ReadOnlyAuthority,
	}
}

// Every multi-mode command without a host selector selects its default from
// no facts, and each declared condition selects its mode or a mode declared
// before it.
func TestEveryDeclaredModeConditionSelectsItsMode(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "ReadOnlyLanguageV1", err)
	for _, spec := range catalog.Commands {
		if len(spec.Effects) < 2 || spec.ModeSelector != "" {
			continue
		}
		mode, ok := spec.SelectMode(toolcontract.ModeFacts{})
		if !ok || !KnownMode(spec.Name, mode) {
			t.Errorf("%s selects (%q, %t) from no facts", spec.Name, mode, ok)
		}
		for i, effect := range spec.Effects {
			for _, condition := range effect.When {
				got, ok := spec.SelectMode(conditionFacts(condition))
				earlier := slices.IndexFunc(spec.Effects[:i+1], func(e toolcontract.EffectRequirement) bool { return e.Mode == got })
				if !ok || earlier < 0 || (got != effect.Mode && len(spec.Effects[earlier].When) == 0) {
					t.Errorf("%s condition %+v selected (%q, %t), want %q", spec.Name, condition, got, ok, effect.Mode)
				}
			}
		}
	}
}

// A host selector's command resolves through its selector, never a default.
func TestHostSelectedModesResolve(t *testing.T) {
	for _, tc := range []struct {
		words []string
		mode  string
	}{
		{[]string{"sed", "p", "file.txt"}, "stream-script"},
		{[]string{"sed", "w out", "file.txt"}, "w-command"},
		{[]string{"curl", "https://example.test"}, "request"},
		{[]string{"curl", "-o", "page.html", "https://example.test"}, "-o--D--c-to-file"},
		{[]string{"fzf", "--preview", "cat"}, "effect"},
	} {
		if got, ok := Resolve(t.Context(), tc.words); !ok || got.Mode != tc.mode {
			t.Errorf("Resolve(%v) = (%+v, %t), want mode %q", tc.words, got, ok, tc.mode)
		}
	}
	// Defaults the resolver cannot see could give fzf an effect.
	if got, ok := Resolve(t.Context(), []string{"fzf", "-f", "alpha"}); ok {
		t.Errorf("fzf with unknown defaults resolved to %+v", got)
	}
	if KnownMode("sed", "unknown-mode") || KnownMode("unknown-cmd", "always") {
		t.Fatal("KnownMode admitted undeclared mode")
	}
}

func TestSedSharedArgumentInterpretationModes(t *testing.T) {
	cases := []struct {
		words []string
		mode  string
		ok    bool
	}{
		{[]string{"sed", "p", "file.txt"}, "stream-script", true},
		{[]string{"sed", "w out", "file.txt"}, "w-command", true},
		{[]string{"sed", "-i", ".bak", "s/a/b/", "file.txt"}, "-i", true},
		{[]string{"sed", "-i", ".bak", "s/a/b/"}, "", false},
		{[]string{"sed", "-f", "rules.sed", "file.txt"}, "", false},
		{[]string{"sed", "-i", "-f", "rules.sed", "file.txt"}, "-i", true},
		{[]string{"sed", "-i", "-f", "rules.sed"}, "", false},
	}
	for _, tc := range cases {
		got, ok := Resolve(t.Context(), tc.words)
		if ok != tc.ok || got.Mode != tc.mode {
			t.Fatalf("%v: got (%+v, %v), want mode=%q ok=%v", tc.words, got, ok, tc.mode, tc.ok)
		}
	}

	setup, err := sharedSedSetup()
	testutil.FailErr(t, "sharedSedSetup", err)
	mem, err := toolcontract.NewProgramMemory(setup.limits)
	testutil.FailErr(t, "NewProgramMemory", err)
	spec := loadCatalogLookup().specs["sed"]
	fields := commandprogram.Fields{
		{Value: "sed"}, {Value: "-i"}, {Value: ".bak"}, {Value: "s/a/b/"}, {Value: "file.txt"},
	}
	bound, err := (commandprogram.CatalogBinder{}).Bind(spec, fields)
	testutil.FailErr(t, "Bind", err)
	prepared, fail := PrepareSedArguments(t.Context(), bound, fields[0], mem, setup.compiler)
	if fail != nil {
		t.Fatalf("PrepareSedArguments failed: %+v", fail)
	}
	if !prepared.Source.InPlace || prepared.Source.Suffix != ".bak" || prepared.Source.Text != "s/a/b/" || len(prepared.Source.Files) != 1 || prepared.Source.Files[0].Value != "file.txt" {
		t.Fatalf("unexpected PreparedSed.Source: %+v", prepared.Source)
	}
	prepared.Program.Close()
	if mem.InUse().Working != 0 {
		t.Fatalf("working memory leaked after Program.Close: %+v", mem.InUse())
	}
}

func TestPythonEffectModeUsesDeclaredAuthority(t *testing.T) {
	for _, tc := range []struct {
		words []string
		want  BoundInvocation
	}{
		{[]string{"pytest", "-q", "tests/test_a.py"}, BoundInvocation{Command: "pytest", Mode: "default", ReadOnlyMode: "read-only"}},
		{[]string{"markdown-it", "README.md"}, BoundInvocation{Command: "markdown-it", Mode: "default"}},
	} {
		if got, ok := Resolve(t.Context(), tc.words); !ok || got != tc.want {
			t.Errorf("Resolve(%v) = (%+v, %t), want %+v", tc.words, got, ok, tc.want)
		}
	}
	for _, command := range []string{"python", "python3"} {
		if got, ok := Resolve(t.Context(), []string{command, "-c", "print(42)"}); ok {
			t.Errorf("bare interpreter %s resolved to %+v", command, got)
		}
	}

	spec := loadCatalogLookup().specs["pytest"]
	if mode, ok := SelectAuthorityMode(spec, false); !ok || mode != "default" {
		t.Errorf("pytest write-capable authority selected (%q, %t), want default", mode, ok)
	}
	if mode, ok := SelectAuthorityMode(spec, true); !ok || mode != "read-only" {
		t.Errorf("pytest read-only authority selected (%q, %t), want read-only", mode, ok)
	}
}

// A backticked invocation is flagged exactly when the words select a mutating
// mode: each option a mode condition names, beside the bare form.
func TestMutatingMixedModeInvocationsFollowDeclaredModes(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "ReadOnlyLanguageV1", err)
	checked := 0
	for _, spec := range catalog.Commands {
		if len(spec.Effects) < 2 || spec.ModeSelector != "" || strings.Contains(spec.Name, " ") {
			continue
		}
		for _, effect := range spec.Effects {
			for _, condition := range effect.When {
				for _, option := range condition.AnyOption {
					words := []string{spec.Name, option, "file.txt"}
					inv, ok := Resolve(t.Context(), words)
					if !ok {
						continue
					}
					selected, _ := spec.Effect(inv.Mode)
					flagged := len(MutatingMixedModeInvocationsIn("`"+strings.Join(words, " ")+"`")) > 0
					if selected.Mutates() != flagged {
						t.Errorf("%v selects %q (mutates %t) but flagged %t", words, inv.Mode, selected.Mutates(), flagged)
					}
					checked++
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no declared mode option resolved")
	}
}

func TestBindSearchArgvPreservesSignedCountOperandPositions(t *testing.T) {
	spec := loadCatalogLookup().specs["find"]
	cases := []struct {
		name string
		argv []string
		want []string
	}{
		{
			name: "positive_then_negative_same_magnitude",
			argv: []string{"find", "tree", "-depth", "+1", "-depth", "-1"},
			want: []string{"tree", "+1", "-1"},
		},
		{
			name: "negative_then_positive_same_magnitude",
			argv: []string{"find", "tree", "-depth", "-1", "-depth", "+1"},
			want: []string{"tree", "-1", "+1"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fields := make(commandprogram.Fields, len(tc.argv))
			for i, w := range tc.argv {
				fields[i] = commandprogram.Field{Value: w}
			}
			bound, err := BindSearchArgv(spec, fields)
			testutil.FailErr(t, "BindSearchArgv", err)
			if got := bound.Operands().Values(); !slices.Equal(got, tc.want) {
				t.Fatalf("BindSearchArgv(%q) operands = %q, want %q", tc.argv, got, tc.want)
			}
		})
	}
}

func TestSelectSedModeManagedSecretReferences(t *testing.T) {
	completeRef := secretmatch.ReferenceToken("11111111-1111-1111-1111-111111111111")
	malformedRef := completeRef[:len(completeRef)-4] + "ZZZZ"
	if !secretmatch.ContainsReferenceToken(completeRef) {
		t.Fatalf("completeRef precondition failed")
	}
	if secretmatch.ContainsReferenceToken(malformedRef) || !secretmatch.ContainsMalformedReferenceToken(malformedRef) {
		t.Fatalf("malformedRef precondition failed")
	}

	spec := loadCatalogLookup().specs["sed"]
	binder := commandprogram.CatalogBinder{}

	cases := []struct {
		name     string
		words    []string
		wantMode string
		wantOK   bool
	}{
		{
			name:     "positional_complete_ref_in_place",
			words:    []string{"sed", "-i", "s|^KEY=old$|KEY=" + completeRef + "|", "app.env"},
			wantMode: "-i",
			wantOK:   true,
		},
		{
			name:     "positional_complete_ref_without_in_place",
			words:    []string{"sed", "s|^KEY=old$|KEY=" + completeRef + "|", "app.env"},
			wantMode: "",
			wantOK:   false,
		},
		{
			name:     "positional_malformed_ref_in_place",
			words:    []string{"sed", "-i", "s|^KEY=old$|KEY=" + malformedRef + "|", "app.env"},
			wantMode: "-i",
			wantOK:   true,
		},
		{
			name:     "positional_malformed_ref_without_in_place",
			words:    []string{"sed", "s|^KEY=old$|KEY=" + malformedRef + "|", "app.env"},
			wantMode: "",
			wantOK:   false,
		},
		{
			name:     "option_e_complete_ref_in_place",
			words:    []string{"sed", "-i", "-e", "s|^KEY=old$|KEY=" + completeRef + "|", "app.env"},
			wantMode: "-i",
			wantOK:   true,
		},
		{
			name:     "option_e_complete_ref_without_in_place",
			words:    []string{"sed", "-e", "s|^KEY=old$|KEY=" + completeRef + "|", "app.env"},
			wantMode: "",
			wantOK:   false,
		},
		{
			name:     "option_e_malformed_ref_in_place",
			words:    []string{"sed", "-i", "-e", "s|^KEY=old$|KEY=" + malformedRef + "|", "app.env"},
			wantMode: "-i",
			wantOK:   true,
		},
		{
			name:     "option_e_malformed_ref_without_in_place",
			words:    []string{"sed", "-e", "s|^KEY=old$|KEY=" + malformedRef + "|", "app.env"},
			wantMode: "",
			wantOK:   false,
		},
		{
			name:     "nonsecret_positional_in_place_control",
			words:    []string{"sed", "-i", "s/old/new/", "app.env"},
			wantMode: "-i",
			wantOK:   true,
		},
		{
			name:     "nonsecret_positional_stream_control",
			words:    []string{"sed", "s/old/new/", "app.env"},
			wantMode: "stream-script",
			wantOK:   true,
		},
		{
			name:     "nonsecret_option_e_stream_control",
			words:    []string{"sed", "-e", "s/old/new/", "app.env"},
			wantMode: "stream-script",
			wantOK:   true,
		},
		{
			name:     "nonsecret_option_e_in_place_control",
			words:    []string{"sed", "-i", "-e", "s/old/new/", "app.env"},
			wantMode: "-i",
			wantOK:   true,
		},
		{
			name:     "nonsecret_option_e_w_command_control",
			words:    []string{"sed", "-e", "w out.txt", "app.env"},
			wantMode: "w-command",
			wantOK:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fields := make(commandprogram.Fields, len(tc.words))
			for i, w := range tc.words {
				fields[i] = commandprogram.Field{Value: w}
			}
			bound, err := binder.Bind(spec, fields)
			testutil.FailErr(t, "Bind", err)
			mode, ok := SelectSedMode(t.Context(), bound)
			if mode != tc.wantMode || ok != tc.wantOK {
				t.Fatalf("SelectSedMode(%q) = (%q, %v), want (%q, %v)", tc.name, mode, ok, tc.wantMode, tc.wantOK)
			}
		})
	}
}
