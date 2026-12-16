package commandmode

import (
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestEveryMultiModeCatalogCommandHasExplicitModeAndUnrecognizedFailsClosed(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "ReadOnlyLanguageV1", err)
	for _, spec := range catalog.Commands {
		if len(spec.Effects) < 2 {
			continue
		}
		if spec.Name == "sqlite3" {
			for _, sample := range []struct {
				words []string
				mode  string
			}{
				{[]string{"sqlite3", "root.db"}, "session"},
				{[]string{"sqlite3", "-readonly", "root.db"}, "query"},
			} {
				got, ok := Resolve(t.Context(), sample.words)
				if !ok || got.Mode != sample.mode || got.ReadOnlyMode != "query" {
					t.Fatalf("%v = %+v, %v", sample.words, got, ok)
				}
			}
			if _, ok := Resolve(t.Context(), []string{"sqlite3"}); ok {
				t.Fatal("missing database selected a mode")
			}
			continue
		}
		if spec.Name == "sed" {
			got, ok := Resolve(t.Context(), []string{"sed", "p", "file.txt"})
			if !ok || got.Mode != "stream-script" {
				t.Fatalf("sed p = %+v, %v", got, ok)
			}
			gotW, okW := Resolve(t.Context(), []string{"sed", "w out", "file.txt"})
			if !okW || gotW.Mode != "w-command" {
				t.Fatalf("sed 'w out' = %+v, %v", gotW, okW)
			}
			continue
		}
		if spec.Name == "fzf" {
			// Unknown defaults withhold read-only reach (never advertising empty mode as selected).
			if got, ok := Resolve(t.Context(), []string{"fzf", "-f", "alpha"}); ok || got.Mode != "" {
				t.Fatalf("fzf -f alpha with unknown defaults = %+v, %v; want unresolved", got, ok)
			}
			// Explicit effect argv resolves to "effect".
			if gotE, okE := Resolve(t.Context(), []string{"fzf", "--preview", "cat"}); !okE || gotE.Mode != "effect" {
				t.Fatalf("fzf --preview cat = %+v, %v; want effect", gotE, okE)
			}
			// Trusted invocation env resolves read-only, interactive, and effect modes cleanly.
			if c, err := ClassifyFzfInvocation([]string{"fzf", "-f", "alpha"}, map[string]string{}, nil, true); err != nil || !c.Known || c.Mode != FzfModeReadOnly {
				t.Fatalf("trusted filter = %+v, %v", c, err)
			}
			if c, err := ClassifyFzfInvocation([]string{"fzf"}, map[string]string{}, nil, true); err != nil || !c.Known || c.Mode != FzfModeInteractive {
				t.Fatalf("trusted interactive = %+v, %v", c, err)
			}
			if c, err := ClassifyFzfInvocation([]string{"fzf", "--history", "h"}, map[string]string{}, nil, true); err != nil || !c.Known || c.Mode != FzfModeEffect {
				t.Fatalf("trusted effect = %+v, %v", c, err)
			}
			continue
		}
		bound := commandprogram.BoundArgv{Command: spec.Name}
		mode, ok := SelectMultiMode(spec, bound)
		if !ok || !KnownMode(spec.Name, mode) {
			t.Fatalf("multi-mode command %q lacked explicit mode selector (%q, %v)", spec.Name, mode, ok)
		}
	}

	unrecognized := toolcontract.CommandSpecification{
		Name: "unrecognized-multi-mode",
		Effects: []toolcontract.EffectRequirement{
			{Mode: "read-mode", Requires: []string{"read"}},
			{Mode: "write-mode", Requires: []string{"read", "write"}},
		},
	}
	if mode, ok := SelectMultiMode(unrecognized, commandprogram.BoundArgv{Command: unrecognized.Name}); ok || mode != "" {
		t.Fatalf("unrecognized multi-mode command fell back to (%q, %v); must fail closed", mode, ok)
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
	if mode, ok := SelectPythonMode(spec, false); !ok || mode != "default" {
		t.Errorf("pytest write-capable authority selected (%q, %t), want default", mode, ok)
	}
	if mode, ok := SelectPythonMode(spec, true); !ok || mode != "read-only" {
		t.Errorf("pytest read-only authority selected (%q, %t), want read-only", mode, ok)
	}
	spec.Effects = []toolcontract.EffectRequirement{{Mode: "unexpected"}}
	for _, readOnly := range []bool{false, true} {
		if mode, ok := SelectPythonMode(spec, readOnly); ok || mode != "" {
			t.Errorf("pytest readOnly=%t accepted undeclared mode (%q, %t)", readOnly, mode, ok)
		}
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
