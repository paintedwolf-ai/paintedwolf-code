package search

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// FzfMode classifies the effect tier of an fzf invocation.
type FzfMode = commandmode.FzfMode

const (
	FzfModeReadOnly    = commandmode.FzfModeReadOnly
	FzfModeInteractive = commandmode.FzfModeInteractive
	FzfModeEffect      = commandmode.FzfModeEffect
)

// FzfClassification records the resolved fzf mode, concrete triggers, and
// option-file revision binding for one invocation.
type FzfClassification = commandmode.FzfClassification

// ClassifyFzfInvocation merges defaults, bound option-file snapshot bytes, and
// explicit argv in upstream precedence order without consulting ambient OS state.
func ClassifyFzfInvocation(argv []string, invocationEnv map[string]string, optionFileSnapshot []byte, optionFileKnown bool) (FzfClassification, error) {
	return commandmode.ClassifyFzfInvocation(argv, invocationEnv, optionFileSnapshot, optionFileKnown)
}

// FzfTerminalRequest carries a bound, classified interactive fzf invocation to
// the PTY terminal handler (IS09).
type FzfTerminalRequest struct {
	Options        *fzf.HostOptions
	Classification FzfClassification
	Streams        commandprogram.Streams
	ToolContext    tools.ToolContext
}

// FzfTerminalPort is the typed seam IS09 implements for interactive PTY fzf
// selection. A nil port refuses interactive invocations cleanly before any
// terminal or process side effect.
type FzfTerminalPort interface {
	RunInteractive(ctx context.Context, req FzfTerminalRequest) (toolcontract.ProducerResult, error)
}

// FzfEffectRequest carries a bound, classified effect-capable fzf invocation
// together with its frozen plan and option-file revision binding (IS09).
type FzfEffectRequest struct {
	Options        *fzf.HostOptions
	Classification FzfClassification
	Streams        commandprogram.Streams
	ToolContext    tools.ToolContext
	Paths          *projectpaths.ProgramPaths
	Dispatch       commandprogram.Dispatch
	RunFilter      func(context.Context) error
}

// FzfEffectPort is the typed seam IS09 implements for effect-capable fzf
// invocations (--preview, command-bearing --bind, --history, --listen, --tmux,
// --walker, FZF_DEFAULT_COMMAND, dynamic actions). A nil port refuses before
// any side effect.
type FzfEffectPort interface {
	RunEffect(ctx context.Context, req FzfEffectRequest) (toolcontract.ProducerResult, error)
}

// ErrFzfOptionFileChanged reports that the bound FZF_DEFAULT_OPTS_FILE snapshot
// changed between preparation and dispatch, requiring re-preparation.
var ErrFzfOptionFileChanged = errors.New("fzf option file revision changed before dispatch")

// VerifyOptionFileRevision checks that currentBytes still matches the revision
// digest bound during classification.
func VerifyOptionFileRevision(classified FzfClassification, currentBytes []byte) error {
	if classified.OptionFileRevision == "" {
		return nil
	}
	sum := sha256.Sum256(currentBytes)
	if hex.EncodeToString(sum[:]) != classified.OptionFileRevision {
		return ErrFzfOptionFileChanged
	}
	return nil
}
