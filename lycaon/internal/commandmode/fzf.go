package commandmode

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// FzfMode classifies the effect tier of an fzf invocation.
type FzfMode string

const (
	// FzfModeReadOnly covers pure non-interactive filtering and static
	// help/version/man/shell-integration output with no external side effects.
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
	RequiredEffects    []string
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
		explicitOpts, err := fzf.ParseHostOptions(args, nil, nil, false)
		if err != nil {
			return FzfClassification{}, err
		}
		if reasons, reqs := fzfEffectTriggers(explicitOpts, false); len(reasons) > 0 {
			return FzfClassification{
				Mode:            FzfModeEffect,
				Known:           true,
				Options:         explicitOpts,
				Reasons:         reasons,
				RequiredEffects: reqs,
			}, nil
		}
		return FzfClassification{
			Known:   false,
			Options: explicitOpts,
			Reasons: []string{"untrusted-defaults"},
		}, nil
	}

	opts, err := fzf.ParseHostOptions(args, invocationEnv, optionFileSnapshot, false)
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

	// Static exiting modes (--help, --version, --man, shell integration) emit
	// static text and exit immediately.
	if opts.Help || opts.Version || opts.Man || opts.Bash || opts.Zsh || opts.Fish || opts.Nushell {
		classification.Mode = FzfModeReadOnly
		classification.RequiredEffects = []string{"pure"}
		return classification, nil
	}

	// Filter mode (-f/--filter) reads stdin and ignores interactive-only UI
	// options (preview, bind, listen, tmux, walker), except --history which
	// upstream opens during option processing.
	if opts.Filter != nil {
		if opts.HistoryPath != "" {
			classification.Mode = FzfModeEffect
			classification.Reasons = []string{"--history"}
			classification.RequiredEffects = []string{"read", "write"}
			return classification, nil
		}
		classification.Mode = FzfModeReadOnly
		classification.RequiredEffects = []string{"pure"}
		return classification, nil
	}

	if reasons, reqs := fzfEffectTriggers(opts, true); len(reasons) > 0 {
		classification.Mode = FzfModeEffect
		classification.Reasons = reasons
		classification.RequiredEffects = reqs
		return classification, nil
	}

	classification.Mode = FzfModeInteractive
	classification.RequiredEffects = []string{"session-owned-process-control"}
	return classification, nil
}

func stripCommandName(argv []string) []string {
	if len(argv) > 0 && argv[0] == "fzf" {
		return argv[1:]
	}
	return argv
}

func fzfEffectTriggers(opts *fzf.HostOptions, includeDefaultCommand bool) ([]string, []string) {
	if opts == nil {
		return nil, nil
	}
	var reasons []string
	reqs := map[string]struct{}{}
	addReq := func(r ...string) {
		for _, item := range r {
			reqs[item] = struct{}{}
		}
	}

	if opts.HistoryPath != "" {
		reasons = append(reasons, "--history")
		addReq("read", "write")
	}
	if opts.Filter == nil {
		if opts.HasPreview {
			reasons = append(reasons, "--preview")
			addReq("read", "external-exec")
		}
		if opts.HasListen {
			if opts.ListenUnsafe {
				reasons = append(reasons, "--listen-unsafe")
				addReq("read", "write", "external-exec", "egress")
			} else {
				reasons = append(reasons, "--listen")
				addReq("read", "egress")
			}
		}
		if opts.HasTmux {
			reasons = append(reasons, "--tmux")
			addReq("external-exec")
		}
		if opts.HasWalkerFlag {
			reasons = append(reasons, "--walker")
			addReq("read")
		}
		if includeDefaultCommand && opts.DefaultCommand != "" {
			reasons = append(reasons, "FZF_DEFAULT_COMMAND")
			addReq("read", "external-exec")
		}
		for _, act := range opts.BindEffectActions {
			reasons = append(reasons, "--bind:"+act)
			addReq("read", "write", "external-exec")
		}
	}
	if len(reasons) == 0 {
		return nil, nil
	}
	outReqs := make([]string, 0, len(reqs))
	for r := range reqs {
		outReqs = append(outReqs, r)
	}
	slices.Sort(outReqs)
	return reasons, outReqs
}

// FzfModeFromBound resolves the catalog effect mode for a bound fzf invocation
// using explicit argv alone (withholding read-only when default/option facts
// are unavailable, while surfacing explicit effect-capable forms).
func FzfModeFromBound(bound commandprogram.BoundArgv) (string, bool) {
	if bound.Command != "fzf" {
		return "", false
	}
	words := make([]string, 0, len(bound.Items)+1)
	words = append(words, "fzf")
	for _, item := range bound.Items {
		if item.Operand != nil {
			words = append(words, item.Operand.Value)
		} else if item.Option != nil {
			words = append(words, item.Option.Key)
			for _, v := range item.Option.Values {
				words = append(words, v.Value)
			}
		}
	}
	classified, err := ClassifyFzfInvocation(words, nil, nil, false)
	if err != nil || !classified.Known || classified.Mode == "" {
		return "", false
	}
	return string(classified.Mode), true
}

func bindFzfArgv(argv commandprogram.Fields) (commandprogram.BoundArgv, error) {
	raw := make([]string, 0, max(0, len(argv)-1))
	for i := 1; i < len(argv); i++ {
		raw = append(raw, argv[i].Value)
	}
	opts, err := fzf.ParseHostOptions(raw, nil, nil, false)
	if err != nil {
		word := ""
		var span toolcontract.SourceSpan
		if len(argv) > 1 {
			word = argv[1].Value
			span = argv[1].Span
		}
		return commandprogram.BoundArgv{Command: "fzf"}, &commandprogram.ArgvError{
			Code:     policycode.CommandOperandInvalid,
			Word:     word,
			Expected: err.Error(),
			Span:     span,
		}
	}
	items := make([]commandprogram.BoundItem, 0, len(raw))
	for i := 1; i < len(argv); i++ {
		field := argv[i]
		items = append(items, commandprogram.BoundItem{Operand: &field})
	}
	return commandprogram.BoundArgv{
		Command: "fzf",
		Items:   items,
		Help:    opts.Help,
	}, nil
}
