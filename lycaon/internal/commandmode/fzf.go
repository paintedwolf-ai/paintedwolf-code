package commandmode

import (
	"crypto/sha256"
	"encoding/hex"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/fspath"
)

// FzfMode classifies the effect tier of an fzf invocation.
type FzfMode string

const (
	// FzfModeReadOnly covers pure non-interactive filtering and static
	// help/version/shell-integration output with no external side effects.
	FzfModeReadOnly FzfMode = "read-only"
	// FzfModeInteractive covers PTY selection without external command,
	// history, listener, walker, or multiplexer side effects.
	FzfModeInteractive FzfMode = "interactive"
	// FzfModeEffect covers invocations that may launch commands, write history,
	// start a listener, invoke a multiplexer, walk the filesystem, or run
	// dynamic/clipboard actions.
	FzfModeEffect FzfMode = "effect"
)

// FzfClassification records the effective mode, concrete triggers, and
// option-file revision binding for one fzf invocation.
type FzfClassification struct {
	Mode               FzfMode
	Known              bool
	Options            *fzf.HostOptions
	Reasons            []string
	OptionFilePath     string
	OptionFileRevision string
}

// ClassifyFzfInvocation merges defaults, bound option-file snapshot bytes, and
// explicit argv in upstream precedence order (FZF_DEFAULT_OPTS_FILE,
// FZF_DEFAULT_OPTS, argv) without consulting ambient OS state.
//
// When invocationEnv is nil or optionFileKnown is false (for example during
// word-only reach discovery without trustworthy default/option facts), a
// read-only guarantee is conservatively withheld (Known=false) unless explicit
// argv already proves effect-capable mode.
func ClassifyFzfInvocation(argv []string, invocationEnv map[string]string, optionFileSnapshot []byte, optionFileKnown bool) (FzfClassification, error) {
	args := stripCommandName(argv)

	// When default/option facts are unavailable or untrusted, inspect explicit
	// argv alone to see if it already proves effect-capable mode; otherwise
	// conservatively withhold a read-only guarantee.
	if invocationEnv == nil || (invocationEnv["FZF_DEFAULT_OPTS_FILE"] != "" && !optionFileKnown) || !optionFileKnown {
		explicitOpts, err := parseFzf(args, nil, nil)
		if err != nil {
			return FzfClassification{}, err
		}
		if reasons := fzfEffectTriggers(explicitOpts, false); len(reasons) > 0 {
			return FzfClassification{
				Mode:    FzfModeEffect,
				Known:   true,
				Options: explicitOpts,
				Reasons: reasons,
			}, nil
		}
		return FzfClassification{
			Known:   false,
			Options: explicitOpts,
			Reasons: []string{"untrusted-defaults"},
		}, nil
	}

	opts, err := parseFzf(args, invocationEnv, optionFileSnapshot)
	if err != nil {
		return FzfClassification{}, err
	}

	classification := FzfClassification{
		Known:          true,
		Options:        opts,
		OptionFilePath: opts.DefaultOptsFilePath,
	}
	if opts.DefaultOptsFilePath != "" || len(optionFileSnapshot) > 0 {
		sum := sha256.Sum256(optionFileSnapshot)
		classification.OptionFileRevision = hex.EncodeToString(sum[:])
	}

	// Static exiting modes (--help, --version, shell integration) emit
	// static text and exit immediately.
	if opts.Help || opts.Version || opts.Bash || opts.Zsh || opts.Fish || opts.Nushell {
		classification.Mode = FzfModeReadOnly
		return classification, nil
	}

	// Filter mode (-f/--filter) reads stdin and ignores interactive-only UI
	// options (preview, bind, listen, tmux, walker), except --history which
	// upstream opens during option processing.
	if opts.Filter != nil {
		if FzfKeepsHistory(opts) {
			classification.Mode = FzfModeEffect
			classification.Reasons = []string{"--history"}
			return classification, nil
		}
		classification.Mode = FzfModeReadOnly
		return classification, nil
	}

	if reasons := fzfEffectTriggers(opts, true); len(reasons) > 0 {
		classification.Mode = FzfModeEffect
		classification.Reasons = reasons
		return classification, nil
	}

	classification.Mode = FzfModeInteractive
	return classification, nil
}

// parseFzf reads the options with fzf's own parser and refuses by name one
// this host does not carry out, wherever it was given.
func parseFzf(args []string, env map[string]string, optionFile []byte) (*fzf.HostOptions, error) {
	opts, err := fzf.ParseHostOptions(args, env, optionFile, false)
	if err != nil {
		return nil, err
	}
	return opts, commandprogram.RefuseUndeclaredFzf(opts)
}

// FzfKeepsHistory reports whether the invocation writes a history file. The
// null device keeps nothing, as for a redirect to it.
func FzfKeepsHistory(opts *fzf.HostOptions) bool {
	return opts != nil && opts.HistoryPath != "" && !fspath.HostOperandNames().Null(opts.HistoryPath)
}

func stripCommandName(argv []string) []string {
	if len(argv) > 0 && argv[0] == "fzf" {
		return argv[1:]
	}
	return argv
}

func fzfEffectTriggers(opts *fzf.HostOptions, includeDefaultCommand bool) []string {
	if opts == nil {
		return nil
	}
	var reasons []string
	if FzfKeepsHistory(opts) {
		reasons = append(reasons, "--history")
	}
	if opts.Filter == nil {
		if opts.HasPreview {
			reasons = append(reasons, "--preview")
		}
		if opts.HasListen {
			if opts.ListenUnsafe {
				reasons = append(reasons, "--listen-unsafe")
			} else {
				reasons = append(reasons, "--listen")
			}
		}
		if opts.HasTmux {
			reasons = append(reasons, "--tmux")
		}
		if opts.HasWalkerFlag {
			reasons = append(reasons, "--walker")
		}
		if includeDefaultCommand && opts.DefaultCommand != "" {
			reasons = append(reasons, "FZF_DEFAULT_COMMAND")
		}
		for _, act := range opts.BindEffectActions {
			reasons = append(reasons, "--bind:"+act)
		}
	}
	return reasons
}

// FzfModeFromBound resolves the catalog effect mode for a bound fzf invocation
// using explicit argv alone (withholding read-only when default/option facts
// are unavailable, while surfacing explicit effect-capable forms).
func FzfModeFromBound(bound commandprogram.BoundArgv) (string, bool) {
	if bound.Command != "fzf" {
		return "", false
	}
	classified, err := ClassifyFzfInvocation(commandprogram.FzfWords(bound), nil, nil, false)
	if err != nil || !classified.Known || classified.Mode == "" {
		return "", false
	}
	return string(classified.Mode), true
}
