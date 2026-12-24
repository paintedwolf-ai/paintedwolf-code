package commandmode_test

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestFzfClassifierStaticAndFilterModes(t *testing.T) {
	emptyEnv := map[string]string{}
	for _, argv := range [][]string{
		{"fzf", "-f", "alpha"},
		{"fzf", "--help"},
		{"fzf", "--version"},
		{"fzf", "-f", "alpha", "--history", "/dev/null"},
		{"fzf", "--bash"},
		{"fzf", "--zsh"},
		{"fzf", "--fish"},
		{"fzf", "--nushell"},
	} {
		c, err := commandmode.ClassifyFzfInvocation(argv, emptyEnv, nil, true)
		testutil.FailErr(t, "classify "+argv[1], err)
		if !c.Known || c.Mode != commandmode.FzfModeReadOnly {
			t.Fatalf("%v: got (%v, %q), want (true, read-only)", argv, c.Known, c.Mode)
		}
	}

	inter, err := commandmode.ClassifyFzfInvocation([]string{"fzf"}, emptyEnv, nil, true)
	testutil.FailErr(t, "classify interactive", err)
	if !inter.Known || inter.Mode != commandmode.FzfModeInteractive {
		t.Fatalf("interactive: got (%v, %q), want (true, interactive)", inter.Known, inter.Mode)
	}
}

func TestFzfClassifierUncertaintyPrecedenceAndEffects(t *testing.T) {
	// Word-only or untrusted defaults must withhold read-only.
	u, err := commandmode.ClassifyFzfInvocation([]string{"fzf", "-f", "alpha"}, nil, nil, false)
	testutil.FailErr(t, "classify nil env", err)
	if u.Known {
		t.Fatalf("expected Known=false for nil env, got %+v", u)
	}
	u2, err := commandmode.ClassifyFzfInvocation([]string{"fzf", "-f", "alpha"}, map[string]string{"FZF_DEFAULT_OPTS_FILE": "opts"}, nil, false)
	testutil.FailErr(t, "classify unknown opt file", err)
	if u2.Known {
		t.Fatalf("expected Known=false when optionFileKnown=false, got %+v", u2)
	}

	// commandmode.Resolve withholds read-only for word-only filter and surfaces explicit effect.
	if _, ok := commandmode.Resolve(t.Context(), []string{"fzf", "-f", "alpha"}); ok {
		t.Fatal("commandmode.Resolve must withhold read-only without trustworthy defaults")
	}
	eff, ok := commandmode.Resolve(t.Context(), []string{"fzf", "--preview", "cat {}"})
	if !ok || eff.Command != "fzf" || eff.Mode != string(commandmode.FzfModeEffect) {
		t.Fatalf("Resolve(--preview) = (%+v, %v), want fzf/effect", eff, ok)
	}

	// Precedence: option file < FZF_DEFAULT_OPTS < argv.
	optFile := []byte("--scheme=path --preview='cat {}'\n")
	bound, err := commandmode.ClassifyFzfInvocation(
		[]string{"fzf", "-f", "q", "--scheme=default"},
		map[string]string{"FZF_DEFAULT_OPTS_FILE": "opts.txt", "FZF_DEFAULT_OPTS": "--scheme=history"},
		optFile,
		true,
	)
	testutil.FailErr(t, "classify precedence", err)
	if !bound.Known || bound.Mode != commandmode.FzfModeReadOnly {
		t.Fatalf("precedence mode = (%v, %q), want (true, read-only)", bound.Known, bound.Mode)
	}
	if bound.Options.Scheme != "default" {
		t.Fatalf("explicit argv should win over FZF_DEFAULT_OPTS and file, got scheme=%q", bound.Options.Scheme)
	}
	if bound.OptionFileRevision == "" {
		t.Fatal("expected non-empty OptionFileRevision")
	}

	// Effect-capable options.
	for _, tc := range []struct {
		name string
		argv []string
		env  map[string]string
	}{
		{"preview", []string{"fzf", "--preview", "cat {}"}, map[string]string{}},
		{"listen", []string{"fzf", "--listen", "6266"}, map[string]string{}},
		{"listen-unsafe", []string{"fzf", "--listen-unsafe", "6266"}, map[string]string{}},
		{"history", []string{"fzf", "--history", "hist.txt"}, map[string]string{}},
		{"history-with-filter", []string{"fzf", "-f", "a", "--history", "hist.txt"}, map[string]string{}},
		{"bind-execute", []string{"fzf", "--bind", "enter:execute(rm {})"}, map[string]string{}},
		{"bind-reload", []string{"fzf", "--bind", "ctrl-r:reload(ls)"}, map[string]string{}},
		{"bind-transform", []string{"fzf", "--bind", "focus:transform-header(echo {})"}, map[string]string{}},
		{"tmux", []string{"fzf", "--tmux"}, map[string]string{}},
		{"walker", []string{"fzf", "--walker=file"}, map[string]string{}},
		{"default-cmd", []string{"fzf"}, map[string]string{"FZF_DEFAULT_COMMAND": "rg --files"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := commandmode.ClassifyFzfInvocation(tc.argv, tc.env, nil, true)
			testutil.FailErr(t, "classify "+tc.name, err)
			if !got.Known || got.Mode != commandmode.FzfModeEffect {
				t.Fatalf("%s: got (%v, %q), want (true, effect)", tc.name, got.Known, got.Mode)
			}
		})
	}
}

// Every option the reference was recorded with is one the catalog declares, or
// is refused by name from the arguments, FZF_DEFAULT_OPTS and the option file
// alike.
func TestFzfOptionsAreDeclaredOrRefusedByName(t *testing.T) {
	suite, err := programtest.LoadUpstreamOracles()
	testutil.FailErr(t, "load recorded argvs", err)
	spec, err := toolcontract.CatalogCommand("fzf")
	testutil.FailErr(t, "load the fzf declaration", err)
	declared := toolcontract.CommandSpellings(spec)
	refused := map[string]bool{}
	for _, recorded := range suite.Oracles {
		if recorded.Command != "fzf" {
			continue
		}
		parsed, err := fzf.ParseHostOptions(recorded.Argv, nil, nil, false)
		if err != nil {
			continue
		}
		for _, read := range parsed.Words {
			option := read.Name
			if !strings.HasPrefix(option, "--") {
				option = option[:2]
			}
			if option == "--" || refused[option] || slices.Contains(declared, option) {
				continue
			}
			refused[option] = true
			words := []string{"-f", "a", recorded.Argv[read.Index]}
			line := strings.Join(words, " ")
			for source, classify := range map[string]func() (commandmode.FzfClassification, error){
				"arguments": func() (commandmode.FzfClassification, error) {
					return commandmode.ClassifyFzfInvocation(append([]string{"fzf"}, words...), map[string]string{}, nil, true)
				},
				"FZF_DEFAULT_OPTS": func() (commandmode.FzfClassification, error) {
					return commandmode.ClassifyFzfInvocation([]string{"fzf"}, map[string]string{"FZF_DEFAULT_OPTS": line}, nil, true)
				},
				"option file": func() (commandmode.FzfClassification, error) {
					return commandmode.ClassifyFzfInvocation([]string{"fzf"}, map[string]string{"FZF_DEFAULT_OPTS_FILE": "opts"}, []byte(line), true)
				},
			} {
				_, err := classify()
				var argvErr *commandprogram.ArgvError
				if !errors.As(err, &argvErr) || argvErr.Code != policycode.CommandOptionUnsupported || argvErr.Word != option {
					t.Errorf("%s from the %s: %v, want a refusal naming it", option, source, err)
				}
			}
		}
	}
	if !refused["--bench"] || !refused["--profile-cpu"] || !refused["--man"] {
		t.Fatalf("refused %v", refused)
	}
}

// The dispatcher's binder and the classifier read every recorded fzf argv
// alike: what one binds the other classifies, and the bound options spell an
// argv with the same meaning.
func TestFzfRecordedArgvsBindAsTheyClassify(t *testing.T) {
	suite, err := programtest.LoadUpstreamOracles()
	testutil.FailErr(t, "load recorded argvs", err)
	spec, ok, err := commandprogram.ResolveCommand(commandprogram.Fields{{Value: "fzf"}})
	if err != nil || !ok {
		t.Fatalf("fzf is not in the catalog: ok=%v err=%v", ok, err)
	}
	seen := 0
	for _, recorded := range suite.Oracles {
		if recorded.Command != "fzf" {
			continue
		}
		seen++
		argv := append([]string{"fzf"}, recorded.Argv...)
		fields := make(commandprogram.Fields, len(argv))
		for i, word := range argv {
			fields[i].Value = word
		}
		bound, bindErr := commandprogram.CatalogBinder{}.Bind(spec, fields)
		want, classifyErr := commandmode.ClassifyFzfInvocation(argv, map[string]string{}, nil, true)
		if (bindErr == nil) != (classifyErr == nil) {
			t.Errorf("%q: bind %v, classify %v", argv, bindErr, classifyErr)
			continue
		}
		if bindErr != nil {
			continue
		}
		got, err := commandmode.ClassifyFzfInvocation(commandprogram.FzfWords(bound), map[string]string{}, nil, true)
		if err != nil || got.Mode != want.Mode || !reflect.DeepEqual(got.Reasons, want.Reasons) || got.Options.Query != want.Options.Query || !reflect.DeepEqual(got.Options.Filter, want.Options.Filter) {
			t.Errorf("%q bound as %q: got %+v (%v), want %+v", argv, commandprogram.FzfWords(bound), got, err, want)
		}
	}
	if seen == 0 {
		t.Fatal("no recorded fzf argv")
	}
}
