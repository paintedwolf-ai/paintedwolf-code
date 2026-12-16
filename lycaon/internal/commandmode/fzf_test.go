package commandmode_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFzfClassifierStaticAndFilterModes(t *testing.T) {
	emptyEnv := map[string]string{}
	for _, argv := range [][]string{
		{"fzf", "-f", "alpha"},
		{"fzf", "--help"},
		{"fzf", "--version"},
		{"fzf", "--man"},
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

// History origin must follow the same parser that wins option precedence.
// Equal values in other argument positions cannot establish file authority.
func TestFzfHistoryOrigin(t *testing.T) {
	for _, tc := range []struct {
		name        string
		defaults    string
		args        []string
		path        string
		index       int
		environment bool
	}{
		{"file", "", []string{"--filter", "same"}, "same", 0, false},
		{"environment", "--history same", []string{"--filter=same"}, "same", 0, true},
		{"separate", "--history same", []string{"--history", "same", "--filter=same"}, "same", 2, false},
		{"attached", "--history same", []string{"--filter", "same", "--history=same"}, "same", 3, false},
		{"disabled", "--history same", []string{"--history=same", "--no-history"}, "", 0, false},
		{"reenabled", "--no-history", []string{"--history", "same", "--no-history", "--history=last"}, "last", 4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{"FZF_DEFAULT_OPTS_FILE": "defaults", "FZF_DEFAULT_OPTS": tc.defaults}
			c, err := commandmode.ClassifyFzfInvocation(append([]string{"fzf"}, tc.args...), env, []byte("--history=same"), true)
			testutil.FailErr(t, "classify", err)
			opts := c.Options
			if opts == nil || opts.HistoryPath != tc.path || opts.HistoryArgument != tc.index || opts.HistoryEnvironment != tc.environment {
				t.Fatalf("unexpected effective history operand: %+v", opts)
			}
		})
	}
}
